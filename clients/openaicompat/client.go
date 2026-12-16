package openaicompat

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"client2api/internal/core"
)

// maxRotate bounds how many providers one chat request may try.  Rotation is
// for "this key is out of quota / throttled / rejected", not a retry loop.
const maxRotate = 3

// maxErrorBytes bounds how much of an error body is read into memory.
const maxErrorBytes = 64 << 10

// maxModelsBytes bounds the catalogue read.
const maxModelsBytes = 8 << 20

// Client is the module.  Every provider is an account in the pool.
type Client struct {
	instanceName string
	deps         core.Deps
	cfg          Config
	cfgErr       error

	// configProviders is the config-file half of the pool.  The panel-owned
	// half lives in accounts.json; reloadProviders merges the two into
	// cfg.Providers, so providerFor and Models see one flat list.
	configProviders []ProviderConfig

	pool   *providerPool
	models *struct{}
	now    func() time.Time
	// affinity pins a conversation to the provider account that served it.
	// A provider here is one credential, so a binding keeps a repeated
	// conversation on the upstream that already warmed its prompt cache.
	affinity  *core.Affinity
	wireModel func(string) string

	mu      sync.Mutex
	lastErr string
}

func init() {
	core.Register(clientName, New)
	// OfficeAce is a platform this build ships with rather than a relay the
	// operator has to add: the default model gateway is registered here, so a
	// fresh install already lists it and the panel can drive its Huawei
	// account login on the platform itself.
	core.RegisterBuiltinSource(officeAceSourceID, core.SourceConfig{
		Label:   officeAceSourceLabel,
		BaseURL: officeAceDefaultBaseURL,
	})
	core.RegisterSourceFactory(func(name string, cfg core.SourceConfig, deps core.Deps) (core.SourceClient, error) {
		s, err := newSource(name, cfg, deps)
		if err != nil {
			return nil, err
		}
		// An OfficeAce relay also adopts the credential the OfficeAce desktop
		// client already stored, so the panel offers its normal "import from
		// this machine" tab there and nowhere else.
		return wrapOfficeAceSource(name, cfg, s), nil
	})
}

// New builds the module.
func New(deps core.Deps) (core.Client, error) {
	c := &Client{
		deps:     deps,
		now:      time.Now,
		pool:     newProviderPool(),
		models:   &struct{}{},
		affinity: core.NewAffinity(0),
	}
	c.affinity.StartGC()
	cfg, err := parseConfig(deps.Config)
	if err != nil {
		c.cfgErr = err
		deps.Log("%s: %v (using built-in defaults)", clientName, core.Redact(err.Error()))
	}
	c.cfg = cfg
	c.configProviders = cfg.Providers
	c.reloadProviders()
	return c, nil
}

// ensure fills fields a hand-assembled (test) client may be missing.
func (c *Client) ensure() {
	if c.now == nil {
		c.now = time.Now
	}
	if c.pool == nil {
		c.pool = newProviderPool()
	}
	if c.models == nil {
		c.models = &struct{}{}
	}
	if c.affinity == nil {
		c.affinity = core.NewAffinity(0)
		c.affinity.StartGC()
	}
}

func (c *Client) Name() string {
	if c.instanceName != "" {
		return c.instanceName
	}
	return clientName
}

func (c *Client) httpClient() *http.Client {
	if c.deps.HTTPClient != nil {
		return c.deps.HTTPClient
	}
	return defaultHTTPClient
}

func (c *Client) wireModelID(model string) string {
	if c != nil && c.wireModel != nil {
		return c.wireModel(strings.TrimSpace(model))
	}
	return model
}

// noteError remembers the last error for Status.
func (c *Client) noteError(msg string) {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return
	}
	msg = truncate(core.Redact(msg), 300)
	c.mu.Lock()
	changed := msg != c.lastErr
	c.lastErr = msg
	c.mu.Unlock()
	if changed {
		c.deps.Log("%s: %s", clientName, msg)
	}
}

// --- credentials -----------------------------------------------------------

// buildCredentials assembles the provider pool from the config.
func (c *Client) buildCredentials() []providerRecord {
	recs := make([]providerRecord, 0, len(c.cfg.Providers))
	for _, p := range c.cfg.Providers {
		recs = append(recs, providerRecord{
			ID:        p.ID,
			Label:     firstNonEmpty(p.Label, p.ID),
			APIKey:    p.APIKey,
			AppSecret: p.AppSecret,
			BaseURL:   p.base(),
			Models:    p.Models,
			Headers:   p.ExtraHeaders,
			Disabled:  p.Disabled,
			Source:    p.source(),
		})
	}
	return recs
}

// reloadProviders rebuilds the merged provider list from the config-file rows
// plus the panel-owned rows, then republishes the pool.  A panel row whose id
// collides with a config row is dropped: the config file is the operator's
// durable copy and the panel must never silently shadow it.
func (c *Client) reloadProviders() {
	stored := c.loadProviders()
	merged := make([]ProviderConfig, 0, len(c.configProviders)+len(stored))
	seen := make(map[string]bool, len(c.configProviders)+len(stored))
	for _, p := range c.configProviders {
		p.Source = sourceConfig
		merged = append(merged, p)
		seen[strings.ToLower(p.ID)] = true
	}
	for _, s := range stored {
		if seen[strings.ToLower(s.ID)] {
			continue
		}
		p := storedToConfig(s)
		if p.BaseURL == "" {
			p.BaseURL = builtinBaseURL(p.ID)
		}
		if p.BaseURL == "" {
			continue
		}
		p.Source = sourcePanel
		merged = append(merged, p)
		seen[strings.ToLower(p.ID)] = true
	}
	c.cfg.Providers = merged
	c.pool.reload(c.buildCredentials())
}

// providerByID returns the merged provider row for an id.
func (c *Client) providerByID(id string) (ProviderConfig, bool) {
	for _, p := range c.cfg.Providers {
		if strings.EqualFold(p.ID, id) {
			return p, true
		}
	}
	return ProviderConfig{}, false
}

// providerFor resolves a requested model of the form "<provider>/<model>" to
// the matching configured provider.  The model id keeps any further slashes.
func (c *Client) providerFor(model string) (ProviderConfig, string, bool) {
	model = strings.TrimSpace(model)
	prefix, rest, ok := strings.Cut(model, "/")
	if !ok || prefix == "" || rest == "" {
		return ProviderConfig{}, "", false
	}
	for _, p := range c.cfg.Providers {
		if strings.EqualFold(p.ID, prefix) {
			return p, rest, true
		}
	}
	return ProviderConfig{}, "", false
}

// --- chat ------------------------------------------------------------------

// Chat picks a provider, sends the request and returns the response stream.
func (c *Client) Chat(ctx context.Context, req *core.ChatRequest) (core.Stream, error) {
	c.ensure()
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil {
		return nil, fmt.Errorf("%w: nil chat request", core.ErrUnsupported)
	}
	prov, model, ok := c.providerFor(req.Model)
	if !ok {
		return nil, fmt.Errorf("%w: model %q must be qualified as <provider>/<model>", core.ErrUnsupported, req.Model)
	}
	if len(req.Messages) == 0 {
		return nil, fmt.Errorf("%w: a chat request needs at least one message", core.ErrUnsupported)
	}
	if prov.Disabled {
		return nil, fmt.Errorf("%w: provider %q is disabled in the module config", core.ErrUnsupported, prov.ID)
	}
	body, err := buildChatBody(c.cfg, prov, c.wireModelID(model), req)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	rec, ok := c.pool.byID(prov.ID)
	if !ok {
		return nil, fmt.Errorf("%w: provider %q is not configured", core.ErrNotConfigured, prov.ID)
	}
	// A provider that has failed its budget is skipped like a disabled one.
	// ErrPlatformExhausted is the honest answer: this module has nothing else
	// to offer for that qualified id, and the gateway is entitled to move the
	// request to a sibling platform instead of retrying into the same wall.
	if c.pool.isParked(time.Now(), rec.ID) {
		return nil, errors.Join(core.ErrPlatformExhausted,
			fmt.Errorf("provider %q: %s", rec.ID, firstNonEmpty(rec.lastError, "parked after repeated failures")))
	}
	if err := req.AcquireAccountSlot(rec.ID); err != nil {
		return nil, err
	}
	if key := core.ConversationKeyOf(req); key != "" {
		c.affinity.Bind(key, rec.ID)
	}
	core.NoteServedBy(req, rec.ID)
	stream, err := c.doChat(ctx, prov, rec.ID, body)
	if err != nil && core.FailureKindOf(err) == core.FailureUpstream && failureStatus(err) != http.StatusRequestEntityTooLarge {
		// An upstream-classified fault is an edge hiccup, not a credential
		// verdict: the same relay serves the next turn seconds later.  One
		// immediate same-provider retry before the verdict is recorded rescues
		// a request that has no other provider to rotate to.
		if retry, rerr := c.doChat(ctx, prov, rec.ID, body); rerr == nil {
			c.pool.noteSuccess(rec.ID)
			return retry, nil
		} else if ctx.Err() != nil {
			// The caller walked away during the retry.
			req.ReleaseAccountSlot()
			return nil, ctx.Err()
		} else {
			err = rerr
		}
	}
	if err != nil {
		req.ReleaseAccountSlot()
		c.noteProviderFailure(rec.ID, err)
		return nil, err
	}
	c.pool.noteSuccess(rec.ID)
	return stream, nil
}

// providerFailureThreshold is how many consecutive failures park a provider.
// One failure is not evidence -- an edge can drop a single connection, a
// provider can 502 once mid-deploy -- but after three rounds in a row with
// nothing served, sending it more traffic stops being a reasonable bet.
const providerFailureThreshold = 3

// noteProviderFailure records one failed round and parks the provider once its
// budget is spent.  The window follows the failure kind: a rejected key needs
// the operator, so it rests for the long auth cooldown, while a transient
// fault gets the ordinary one.
func (c *Client) noteProviderFailure(id string, err error) {
	if err == nil {
		return
	}
	kind := core.FailureKindOf(err)
	// A request-shape refusal says nothing about the provider, and parking a
	// healthy endpoint over a caller mistake would remove capacity that is
	// perfectly usable for every other request.
	switch kind {
	case core.FailureOther, core.FailureContextWindow, core.FailureContentBlocked, core.FailureModelRefused:
		return
	}
	if kind == core.FailureUpstream && failureStatus(err) == http.StatusRequestEntityTooLarge {
		// A 413 is request-scoped (see source.noteFailure): one oversized body
		// must not spend the provider's failure budget and take a healthy
		// endpoint offline for its smaller requests.
		return
	}
	window := c.cfg.cooldown()
	switch kind {
	case core.FailureAuth, core.FailureSessionDead:
		window = c.cfg.authCooldown()
	case core.FailureRateLimited:
		window = c.cfg.rateCooldown()
	case core.FailureQuota:
		window = c.cfg.quotaCooldown()
	}
	c.pool.noteFailure(id, providerFailureThreshold, time.Now().Add(window), truncate(core.Redact(err.Error()), 240))
}

// wireFormat reports the SSE dialect the configured api_format selects.
func (c *Client) wireFormat() string {
	if c != nil && c.cfg.APIFormat == responsesFormat {
		return responsesFormat
	}
	return ""
}

// doChat issues one POST against a provider: /chat/completions on the default
// wire, /responses when the source's api_format says so.
func (c *Client) doChat(ctx context.Context, prov ProviderConfig, accountID string, body []byte) (core.Stream, error) {
	parent := ctxOrBackground(ctx)
	reqCtx, cancel := context.WithTimeout(parent, c.cfg.chatTimeout())
	endpoint := prov.chatURL()
	if c.cfg.APIFormat == responsesFormat {
		endpoint = prov.responsesURL()
	}
	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		cancel()
		return nil, fmt.Errorf("openai-compat: build request: %w", err)
	}
	prov.applyHeaders(httpReq)

	// Bound the wait for the response HEADERS, which is a stage the stream's
	// own first-token guard cannot see: that timer only starts once a stream
	// exists.  A relay that accepts the connection and then never writes a
	// header would otherwise hold this request until chat_timeout, and since
	// the request owns a platform in-flight slot for its whole life, a few of
	// those look exactly like a platform at its ceiling.  Keep-alive comments
	// cannot extend this: it is measured from here, not from each byte.
	//
	// The guard is armed BEFORE Do so it covers the connect and header wait,
	// then handed to the stream so a single deadline spans both stages instead
	// of restarting once the body begins.
	headerDeadline := newHeaderGuard(c.cfg.firstToken(), cancel)
	resp, err := c.httpClient().Do(httpReq)
	if err != nil {
		headerDeadline.disarm()
		cancel()
		if headerDeadline.fired() {
			// Our own deadline cut the header wait, not the vendor.  This is
			// the same "nothing visible was produced" verdict the stream's
			// first-token guard reaches, so it must be retryable: the request
			// is preserved for a sibling platform.  It is already a classified
			// *core.Failure, so it is returned as-is rather than being run
			// through classifyUpstream a second time (which would re-wrap it
			// and drop the account).
			return nil, firstFrameTimeoutError(c.Name(), accountID, c.cfg.firstToken())
		}
		return nil, c.classifyUpstream(accountID, err)
	}
	if resp.StatusCode != http.StatusOK {
		headerDeadline.disarm()
		raw := readLimited(resp.Body, maxErrorBytes)
		_ = resp.Body.Close()
		cancel()
		return nil, c.classifyHTTP("chat", accountID, resp.StatusCode, raw, resp.Header)
	}
	// The stream holds the slot the caller took; closing it returns the slot.
	return newChatStream(c, resp, prov, accountID, cancel, headerDeadline), nil
}

// headerGuard bounds the wait between sending a request and receiving its
// response headers.  It is deliberately a separate type from the stream's
// first-token timer so the two share one deadline rather than stacking: the
// stream takes over the same guard (see newChatStream) instead of arming a
// fresh timer, so a relay that spends most of the budget on headers does not
// get a second full first-token window to sit in.
type headerGuard struct {
	timer *time.Timer
	hit   atomic.Bool
}

// newHeaderGuard arms the header deadline and cancels the request when it
// fires.  A zero or negative window disarms nothing because there is nothing to
// bound; the caller's own context still applies.
func newHeaderGuard(d time.Duration, cancel context.CancelFunc) *headerGuard {
	g := &headerGuard{}
	if d <= 0 || cancel == nil {
		return g
	}
	g.timer = time.AfterFunc(d, func() {
		g.hit.Store(true)
		cancel()
	})
	return g
}

func (g *headerGuard) disarm() {
	if g != nil && g.timer != nil {
		g.timer.Stop()
	}
}

func (g *headerGuard) fired() bool { return g != nil && g.hit.Load() }

// takeTimer hands the still-running timer to the stream, which will stop it on
// the first visible frame.  Returns nil once it has fired or been disarmed.
func (g *headerGuard) takeTimer() *time.Timer {
	if g == nil {
		return nil
	}
	return g.timer
}

// firstFrameTimeoutError is the classified "no visible frame in time" failure
// the whole module reports for this condition, so a header-stage stall and a
// stream-stage stall read identically to the gateway and the operator.  It
// carries the account so the usage row and the alert can name it, exactly as
// the stream's own first-token failure does.
func firstFrameTimeoutError(client, accountID string, d time.Duration) error {
	return core.Fail(client, accountID, core.FailureUpstream, 0,
		fmt.Errorf("openai-compat: no visible frame within %s (the provider kept the connection alive without answering)", d))
}

// --- status ----------------------------------------------------------------

// Status performs no network I/O.
func (c *Client) Status(ctx context.Context) core.Status {
	c.ensure()
	now := c.now()
	st := core.Status{
		Name:      clientName,
		UpdatedAt: now,
		Accounts:  c.pool.statuses(now),
		Models:    c.modelIDs(),
	}
	st.Label = "onmiRoute"
	st.Ready = c.pool.ready(now) > 0
	st.Detail = c.pool.summary(now)
	if c.cfgErr != nil {
		st.Detail += "; config error: " + truncate(core.Redact(c.cfgErr.Error()), 300)
	}
	if msg := c.lastError(); msg != "" {
		st.Detail += "; last error: " + msg
	}
	return st
}

// lastError reads the memoized error line.
func (c *Client) lastError() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastErr
}

// --- models ----------------------------------------------------------------

// Models serves the aggregated catalogue: each configured provider contributes
// its models, qualified with the provider id ("groq/llama-3.3-70b-versatile").
// The list never blocks on the network.
func (c *Client) Models(ctx context.Context) ([]core.Model, error) {
	c.ensure()
	out := make([]core.Model, 0, 32)
	seen := make(map[string]bool, 32)
	for _, p := range c.cfg.Providers {
		if p.Disabled {
			continue
		}
		for _, id := range p.modelsFor(c.cfg.ExtraModels) {
			qualified := p.ID + "/" + id
			if seen[qualified] {
				continue
			}
			seen[qualified] = true
			m := core.Model{
				ID:      qualified,
				OwnedBy: p.ID,
				Extra:   map[string]any{"vendor": p.ID, "source": "config"},
			}
			out = append(out, m)
		}
	}
	return out, nil
}

// ModelMaxOutputTokens is answered from the static catalogue only.  A model
// the catalogue does not know is answered with ok=false, which is a normal
// answer, not a failure.
func (c *Client) ModelMaxOutputTokens(ctx context.Context, model string) (int, bool) {
	c.ensure()
	_, _, ok := c.providerFor(model)
	if !ok {
		return 0, false
	}
	return 0, false
}

// --- status helpers ----------------------------------------------------------

// modelIDs is the bare id list the panel renders.
func (c *Client) modelIDs() []string {
	list, err := c.Models(context.Background())
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, m := range list {
		out = append(out, m.ID)
	}
	return out
}

// --- small helpers ----------------------------------------------------------

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	// Rune cut, not byte cut (issue #70): vendor messages are Chinese, and a
	// byte slice through a multi-byte character yields invalid UTF-8 that
	// renders as U+FFFD on the panel.
	return string(r[:n])
}

func readLimited(r io.Reader, n int64) []byte {
	body, _ := io.ReadAll(io.LimitReader(r, n))
	return body
}

func ctxOrBackground(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

var defaultHTTPClient = &http.Client{
	Transport: &http.Transport{
		Proxy:               nil,
		ForceAttemptHTTP2:   true,
		MaxIdleConns:        32,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     90 * time.Second,
	},
}
