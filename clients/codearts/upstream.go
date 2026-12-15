package codearts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"client2api/internal/core"
)

// upstream.go is the HTTP half of the module: how a request is signed, sent,
// classified when it fails, and retried.
//
// It deliberately contains no protocol constants — those live next to the
// feature that uses them (sign.go, oauth.go, models.go, credits.go) — and no
// SSE parsing, which is in sse.go.

// ---------------------------------------------------------------------------
// error classification
// ---------------------------------------------------------------------------

// errKind is this module's own view of an upstream failure, before it is
// translated into a core.FailureKind.
type errKind int

const (
	kindNone errKind = iota
	kindNetwork
	kindAuth
	kindQuota
	kindQueue
	// kindRateLimit is the vendor's own per-minute token ceiling
	// (`InferHub.ModelArts.8111x.429`).  It is deliberately separate from
	// kindQueue: a queue refusal names a wait the queue-status endpoint can
	// follow, while a TPM ceiling names nothing to poll for.  Treating the two
	// as one kind would park the request on a queue that is not the reason it
	// was refused.
	kindRateLimit
	kindTransient
	kindClient
	// kindContextWindow is the over-window refusal: the vendor's 81001 body
	// names the input token limit ("input token limit is 1048576").  It must
	// NOT fold into the rate-limit bucket (issue #255): the chat layer would
	// silently rotate onto another account of the same platform, the gateway
	// would only ever see a 200, and the window-learning / trim-retry
	// machinery would never see the failure.
	kindContextWindow
)

func (k errKind) String() string {
	switch k {
	case kindNone:
		return "none"
	case kindNetwork:
		return "network"
	case kindAuth:
		return "auth"
	case kindQuota:
		return "quota"
	case kindQueue:
		return "queue"
	case kindRateLimit:
		return "rate_limit"
	case kindTransient:
		return "transient"
	case kindClient:
		return "client"
	default:
		return "unknown"
	}
}

// failureKind maps this module's classification onto the gateway's.
//
// kindQueue and kindRateLimit are both reported as FailureRateLimited rather
// than FailureUpstream: the gateway's rotation policy treats a rate-limited
// failure as retryable, which is exactly what a concurrency-queue rejection
// and a per-minute token ceiling both are.
func failureKind(k errKind) core.FailureKind {
	switch k {
	case kindQuota:
		return core.FailureQuota
	case kindAuth:
		return core.FailureAuth
	case kindQueue, kindRateLimit, kindTransient, kindNetwork:
		return core.FailureRateLimited
	case kindContextWindow:
		// 超窗语义（issue #255）：不 rotate、不上抛成 FailureOther——
		// FailureContextWindow 的决策表行为=不 rotate，请求按原样 400 交给
		// gateway，学窗/trim-retry/normalizeContextRefusal 链路才看得到它。
		return core.FailureContextWindow
	case kindClient:
		return core.FailureOther
	default:
		return core.FailureUpstream
	}
}

// failureKindForErr is the error-aware wrapper: a cancellation is nobody's
// failure and must not reach the rate-limit fold that parks a healthy
// credential for the operator's own Stop (issue #250).  DeadlineExceeded
// stays on the cooldown list -- a chat_timeout we imposed IS worth cooling
// down (the reverse nail).
func failureKindForErr(err error) core.FailureKind {
	if errors.Is(err, context.Canceled) {
		return core.FailureCallerCanceled
	}
	var budget *errOutputBudget
	if errors.As(err, &budget) {
		// The vendor refused the output budget THIS platform will serve, and
		// said so with a 400 that names no parameter.  The account is
		// healthy and every account here shares the ceiling, so nothing is
		// parked and nothing rotates -- the request belongs on a platform
		// whose ceiling accepts it.
		return core.FailureModelRefused
	}
	k, _ := classifyErr(err)
	return failureKind(k)
}

// maxTokensCeiling is the vendor's hard cap on one chat call's output budget.
// Measured live (2026-12-15): max_tokens 131072 answers 200; 131073 answers
// 400 `InferHub.001001005.400: The request param is invalid, Please check it`.
// The message names no parameter, so the only way to tell this refusal from a
// genuinely malformed request is the budget we just sent.
const maxTokensCeiling = 131072

// errOutputBudget marks a 001001005 refusal that exists only because the
// caller's max_tokens exceeded the ceiling.  It has to leave this platform
// without being read as a client bug: a sibling platform with a larger
// ceiling can serve the same request (the 2026-12-15 report: MiniMax Code's
// calls died on codearts while the rest of the chain sat healthy).
type errOutputBudget struct{ err error }

func (e *errOutputBudget) Error() string {
	if e == nil || e.err == nil {
		return ""
	}
	return e.err.Error()
}

func (e *errOutputBudget) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

// outputBudgetRefusal wraps a refusal when — and only when — it is the
// output-budget ceiling answering the value we ourselves put on the wire.
// Everything else keeps its original classification, so a malformed request
// still ends the chain and a low ceiling is never guessed.
func outputBudgetRefusal(err error, sentMaxTokens int) error {
	if err == nil || sentMaxTokens <= maxTokensCeiling {
		return err
	}
	msg := strings.ToLower(err.Error())
	if !strings.Contains(msg, "001001005") || !strings.Contains(msg, "request param is invalid") {
		return err
	}
	return &errOutputBudget{err: err}
}

// Regexes the reference implementation uses to recognise failures that arrive
// with a status code that does not describe them.  CodeArts reports a
// concurrency-queue rejection as a 400 whose body names TM.00001041, and a
// per-minute token limit as an HTTP 200 with an SSE-embedded error_code, so
// the status alone is never enough.  A wallet the credits have run out on is
// a 400 whose Chinese copy says 积分已耗尽 and names TM.00001050 (issue #176):
// the English quota wording below never matched it, so the refusal fell
// through to kindClient and the first drained account ended the whole chain.
var (
	reQueueBody = regexp.MustCompile(`(?i)peak\s+usage|try\s+again\s+after|peak\s+hours|high\s+demand|too\s+many\s+requests`)
	reAuthBody  = regexp.MustCompile(`(?i)invalid\s+token|token\s+expired|token\s+is\s+invalid`)
	reQueueCode = regexp.MustCompile(`(?i)81111|TPM|429|rate.?limit|too many requests|排队|限流`)
	// reRateLimitCode is the per-minute token ceiling the vendor folds into a
	// 200 body (`InferHub.ModelArts.81114.429`, "the rate limit is 50000000
	// tokens per minute").  It is a subset of reQueueCode on purpose: the
	// concurrency-queue code names a queue the queue-status endpoint can poll,
	// while a token ceiling names nothing to wait on -- another credential has
	// its own budget.
	reRateLimitCode = regexp.MustCompile(`(?i)8111\d\.429|TPM|tokens?\s+per\s+minute|rate.?limit|too many requests|429`)
	reQuotaBody     = regexp.MustCompile(`(?i)insufficient\s+(balance|quota|credit)|quota\s+(exceeded|exhausted)|out\s+of\s+(credit|quota)|not\s+enough\s+credit|积分(已)?耗尽|积分不足|余额不足|升级套餐|TM\.00001050`)
	reCtxBody       = regexp.MustCompile(`(?i)context\s+length|maximum\s+context|too\s+long|exceeds?\s+the\s+maximum`)
	// reContextWindow（issue #255）：81001 主对话路径的超窗语义——「input
	// token limit is N」。fold 路径的「messages 参数非法」不含这些词，不受影响。
	reContextWindow = regexp.MustCompile(`(?i)input\s+token\s+limit|token\s+limit\s+is|context\s+length`)
)

// isQueueBody reports whether a 400 body describes the concurrency queue.
func isQueueBody(status int, body string) bool {
	if status != http.StatusBadRequest {
		return false
	}
	return strings.Contains(body, "TM.00001041") || reQueueBody.MatchString(body)
}

// isAuthBody reports whether a response means the credential is no longer
// accepted.  The reference notes that APIG.0602 ("Invalid token") arrives as
// 401 and sometimes as 403, and that the security token can be revoked before
// its stated expiry, so the body is checked as well as the status.
func isAuthBody(status int, body string) bool {
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return true
	}
	return strings.Contains(body, "APIG.0602") || reAuthBody.MatchString(body)
}

// isQueueErrorCode reports whether an SSE-embedded error_code is the retryable
// queue/rate-limit family.
func isQueueErrorCode(code string) bool {
	if strings.TrimSpace(code) == "" {
		return false
	}
	return code == "TM.00001041" || reQueueCode.MatchString(code)
}

// isRateLimitErrorCode reports whether an SSE-embedded code or message names
// the per-minute token ceiling.  Unlike a concurrency-queue rejection this is
// answered by whichever credential still has budget left, so the caller may
// rotate for it.
func isRateLimitErrorCode(text string) bool {
	if strings.TrimSpace(text) == "" {
		return false
	}
	return reRateLimitCode.MatchString(text)
}

// classifyStatus turns a status code plus body into an errKind.
func classifyStatus(status int, body string) errKind {
	switch {
	case isAuthBody(status, body):
		return kindAuth
	case status == http.StatusPaymentRequired:
		return kindQuota
	case isQueueBody(status, body):
		return kindQueue
	case status == http.StatusTooManyRequests:
		return kindQuota
	case reQuotaBody.MatchString(body):
		return kindQuota
	// 超窗分支（issue #255）：81001 双义——fold 路径是「messages 参数非法」
	// （#240 实验语义，不含超窗词），主对话路径是「input token limit is N」。
	// 只按文本语义识别，不按错误码。
	case reContextWindow.MatchString(body):
		return kindContextWindow
	case status >= 500:
		return kindTransient
	case status >= 400:
		return kindClient
	default:
		return kindNone
	}
}

// upstreamError is a classified upstream failure.
type upstreamError struct {
	Status     int
	Kind       errKind
	Message    string
	RetryAfter time.Duration
}

func (e *upstreamError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("codearts: upstream answered HTTP %d", e.Status)
}

// newUpstreamError builds one from a status and a body.
func newUpstreamError(status int, body string, header http.Header) *upstreamError {
	return &upstreamError{
		Status:     status,
		Kind:       classifyStatus(status, body),
		Message:    cleanErrorText(body),
		RetryAfter: parseRetryAfter(header),
	}
}

// asUpstreamError unwraps an *upstreamError out of an error chain.
func asUpstreamError(err error) (*upstreamError, bool) {
	var ue *upstreamError
	if errors.As(err, &ue) {
		return ue, true
	}
	return nil, false
}

// classifyErr reports an errKind for any error, so the pool can be told why a
// credential failed.
func classifyErr(err error) (errKind, string) {
	if err == nil {
		return kindNone, ""
	}
	if ue, ok := asUpstreamError(err); ok {
		return ue.Kind, ue.Message
	}
	if se, ok := asStreamError(err); ok {
		return se.kind(), se.message
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return kindTransient, err.Error()
	}
	return kindNetwork, err.Error()
}

// ---------------------------------------------------------------------------
// error text
// ---------------------------------------------------------------------------

const maxErrorText = 200

var (
	reTag     = regexp.MustCompile(`(?s)<[^>]*>`)
	reWS      = regexp.MustCompile(`\s+`)
	reCredIn1 = regexp.MustCompile(`(?i)(secret_access_key|access_key_id|security_token|refresh_token)["'\s:=]+[A-Za-z0-9._~+/=-]{6,}`)
)

// cleanErrorText turns an upstream body into one short line fit for a log or a
// panel note: tags stripped, whitespace collapsed, credentials scrubbed, and
// the whole thing capped.
func cleanErrorText(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s = reTag.ReplaceAllString(s, " ")
	s = reWS.ReplaceAllString(s, " ")
	s = reCredIn1.ReplaceAllString(s, "$1=***")
	s = strings.TrimSpace(s)
	if len(s) > maxErrorText {
		s = strings.TrimSpace(s[:maxErrorText]) + "…"
	}
	return core.Redact(s)
}

// parseRetryAfter reads the several spellings of "wait this long" a gateway
// may send.  The result is capped so a hostile or buggy header cannot park an
// account for a week.
func parseRetryAfter(h http.Header) time.Duration {
	if h == nil {
		return 0
	}
	for _, name := range []string{"Retry-After", "X-RateLimit-Reset", "X-Ratelimit-Reset", "Retry-After-Ms"} {
		v := strings.TrimSpace(h.Get(name))
		if v == "" {
			continue
		}
		var d time.Duration
		if n, err := parseFloat(v); err == nil {
			if strings.HasSuffix(strings.ToLower(name), "-ms") {
				d = time.Duration(n) * time.Millisecond
			} else if n > 1e6 {
				// A unix timestamp rather than a delta.
				d = time.Until(time.Unix(int64(n), 0))
			} else {
				d = time.Duration(n * float64(time.Second))
			}
		} else if t, err := http.ParseTime(v); err == nil {
			d = time.Until(t)
		}
		if d > 0 {
			if d > 2*time.Hour {
				d = 2 * time.Hour
			}
			return d
		}
	}
	return 0
}

func parseFloat(s string) (float64, error) {
	var f float64
	err := json.Unmarshal([]byte(strings.TrimSpace(s)), &f)
	return f, err
}

// ---------------------------------------------------------------------------
// HTTP plumbing
// ---------------------------------------------------------------------------

// httpClient prefers the injected client, which is what every unit test uses
// and what the host wires a proxy or a TLS fingerprint onto.
func (c *Client) httpClient() *http.Client {
	if c.deps.HTTPClient != nil {
		return c.deps.HTTPClient
	}
	c.httpOnce.Do(func() {
		if c.httpLazy == nil {
			c.httpLazy = &http.Client{Timeout: 0}
		}
	})
	return c.httpLazy
}

// doSigned sends one request signed with `acct`, adding the unsigned headers
// the endpoint wants.
//
// `signedExtra` participates in the signature (the `maas_type` trap);
// `unsigned` is appended afterwards and must never be signed (`Agent-Type`,
// `X-Language`).
func (c *Client) doSigned(ctx context.Context, acct account, method, rawURL string, body []byte, signedExtra, unsigned map[string]string) (*http.Response, error) {
	signed, err := signRequest(acct.AccessKeyID, acct.SecretAccessKey, acct.SecurityToken, method, rawURL, body, signedExtra, time.Now())
	if err != nil {
		return nil, err
	}
	var rdr io.Reader
	if body != nil {
		rdr = strings.NewReader(string(body))
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, rdr)
	if err != nil {
		return nil, fmt.Errorf("codearts: building the request: %w", err)
	}
	for k, v := range signedRequestHeaders(signed) {
		req.Header.Set(k, v)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range unsigned {
		req.Header.Set(k, v)
	}
	req.Header.Set("User-Agent", c.cfg.userAgent())
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("codearts: calling %s: %w", rawURL, err)
	}
	return resp, nil
}

// readErrorBody drains a bounded amount of a failing response and turns it
// into a classified error.
func readErrorBody(resp *http.Response) *upstreamError {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return newUpstreamError(resp.StatusCode, string(raw), resp.Header)
}

// doJSON sends a signed request, requires a 2xx, and decodes the body.
func (c *Client) doJSON(ctx context.Context, acct account, method, rawURL string, body []byte, signedExtra, unsigned map[string]string, out any) error {
	resp, err := c.doSigned(ctx, acct, method, rawURL, body, signedExtra, unsigned)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return readErrorBody(resp)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("codearts: reading the response: %w", err)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("codearts: the response is not the JSON it should be: %s", cleanErrorText(string(raw)))
	}
	return nil
}

// ---------------------------------------------------------------------------
// the chat request body
// ---------------------------------------------------------------------------

// roleAssistant is the one role whose history the vendor requires to carry a
// `reasoning_content` field; see wireMessage.
const roleAssistant = "assistant"

// wireMessage is one message as the chat endpoint expects it.
//
// The `reasoning_content` field is not optional in practice: deepseek-v4
// rejects an assistant history message that omits it with a 400 "Missing
// `reasoning_content` field".
//
// It is therefore a pointer that is always set on an assistant message — an
// empty string is a valid and required value — and left nil on every other
// role.  A plain string with `omitempty` would silently drop the empty case,
// which is exactly the shape the vendor refuses; a plain string without it
// would put a meaningless field on user and system messages.  Only assistant
// history is the vendor's complaint, so only assistant history is covered.
type wireMessage struct {
	Role             string         `json:"role"`
	Content          string         `json:"content"`
	ReasoningContent *string        `json:"reasoning_content,omitempty"`
	ToolCalls        []wireToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string         `json:"tool_call_id,omitempty"`
	// name is only meaningful on a tool result, and the vendor ignores it
	// elsewhere, so it is omitted rather than always present.
	Name string `json:"name,omitempty"`
}

type wireToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function wireToolFunction `json:"function"`
}

type wireToolFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// wireTool is one tool definition, passed through unchanged from the gateway.
type wireTool struct {
	Type     string          `json:"type"`
	Function wireToolFuncDef `json:"function"`
}

type wireToolFuncDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

// wireThinking pins the reasoning channel.
type wireThinking struct {
	Type string `json:"type"`
}

// chatBody is the exact JSON the chat endpoint receives.
//
// Field order matters only for readability here — encoding/json emits struct
// fields in declaration order — but the *presence* rules matter a great deal:
// `thinking` is sent only when the operator asked for reasoning to be off, and
// `tools` only when the caller supplied tools.
type chatBody struct {
	Model            string        `json:"model"`
	Messages         []wireMessage `json:"messages"`
	Stream           bool          `json:"stream"`
	PromptCacheKey   string        `json:"prompt_cache_key"`
	Include          []string      `json:"include"`
	ReasoningSummary string        `json:"reasoning_summary"`
	Thinking         *wireThinking `json:"thinking,omitempty"`
	ToolStream       bool          `json:"tool_stream"`
	MaxTokens        int           `json:"max_tokens"`
	Tools            []wireTool    `json:"tools,omitempty"`
	Temperature      *float64      `json:"temperature,omitempty"`
	TopP             *float64      `json:"top_p,omitempty"`
	Stop             []string      `json:"stop,omitempty"`
}

// buildChatBody renders the request the vendor's API expects.
//
// `sessionID` is this module's own per-request identifier: the reference sends
// it as both `prompt_cache_key` and the `Session-Id` header, which is what
// lets the backend reuse a prefix cache across the turns of one conversation.
func (c *Client) buildChatBody(req *core.ChatRequest, sessionID string) ([]byte, error) {
	msgs := make([]wireMessage, 0, len(req.Messages))
	for _, m := range req.Messages {
		// Assistant history always carries the field, empty or not; see the
		// note on wireMessage.
		var reasoning *string
		if m.Role == roleAssistant {
			r := m.Reasoning
			reasoning = &r
		}
		msgs = append(msgs, wireMessage{
			Role:             m.Role,
			Content:          messageText(m),
			ReasoningContent: reasoning,
			ToolCalls:        wireToolCalls(m.ToolCalls),
			ToolCallID:       m.ToolCallID,
			Name:             m.Name,
		})
	}
	body := chatBody{
		Model:            req.Model,
		Messages:         msgs,
		Stream:           true,
		PromptCacheKey:   sessionID,
		Include:          []string{"reasoning.encrypted_content"},
		ReasoningSummary: "auto",
		ToolStream:       true,
		MaxTokens:        c.maxTokensFor(req),
		Temperature:      req.Temperature,
		TopP:             req.TopP,
		Stop:             req.Stop,
	}
	if c.cfg.reasoningOff() {
		body.Thinking = &wireThinking{Type: "disabled"}
	}
	for _, t := range req.Tools {
		body.Tools = append(body.Tools, wireTool{
			Type: firstNonEmpty(t.Type, "function"),
			Function: wireToolFuncDef{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  t.Parameters,
			},
		})
	}
	return json.Marshal(body)
}

// maxTokensFor resolves the output budget: the caller's own cap if it set one,
// otherwise the module's default.
//
// The caller's value is clamped to the vendor's hard ceiling.  A caller that
// asks for more than the vendor will serve used to get a bare 400
// (`InferHub.001001005.400 "The request param is invalid"`) that named no
// parameter and ended the whole chain (2026-12-15: MiniMax Code asked for
// more than 131072 and every codearts request died).  Asking for the most
// this platform can actually give serves the request instead; the caller's
// own intent above that ceiling is not achievable here, and a log line says
// what was sent.
func (c *Client) maxTokensFor(req *core.ChatRequest) int {
	n := c.cfg.maxTokens()
	if req != nil && req.MaxTokens != nil && *req.MaxTokens > 0 {
		n = *req.MaxTokens
	}
	if n > maxTokensCeiling {
		if c.deps.Logf != nil {
			c.deps.Logf("codearts: max_tokens %d exceeds the vendor ceiling %d; asking for %d", n, maxTokensCeiling, maxTokensCeiling)
		}
		return maxTokensCeiling
	}
	return n
}

// explicitMaxTokens returns the caller's own budget, before any clamp, so the
// refusal wrapper can tell "we asked for too much" from "we asked for what we
// sent".  Zero when the caller left the budget to the gateway.
func explicitMaxTokens(req *core.ChatRequest) int {
	if req == nil || req.MaxTokens == nil || *req.MaxTokens <= 0 {
		return 0
	}
	return *req.MaxTokens
}

// messageText flattens a core.Message into the single string the vendor's API
// takes.  A message carrying ContentParts is joined; a plain Content is used
// as-is.
func messageText(m core.Message) string {
	if m.Content != "" {
		return m.Content
	}
	if len(m.Parts) == 0 {
		return ""
	}
	var b strings.Builder
	for i, p := range m.Parts {
		switch strings.ToLower(strings.TrimSpace(p.Type)) {
		case "", "text":
			if i > 0 && b.Len() > 0 {
				b.WriteString("\n")
			}
			b.WriteString(p.Text)
		case "image_url":
			// The chat endpoint is text-only; an image part is described
			// rather than silently dropped, so the model is not left guessing
			// why the conversation makes no sense.
			if i > 0 && b.Len() > 0 {
				b.WriteString("\n")
			}
			b.WriteString("[image: ")
			b.WriteString(firstNonEmpty(p.ImageURL, "unavailable"))
			b.WriteString("]")
		}
	}
	return b.String()
}

// wireToolCalls converts the gateway's tool calls into the wire shape.
func wireToolCalls(calls []core.ToolCall) []wireToolCall {
	if len(calls) == 0 {
		return nil
	}
	out := make([]wireToolCall, 0, len(calls))
	for _, tc := range calls {
		out = append(out, wireToolCall{
			ID:   tc.ID,
			Type: firstNonEmpty(tc.Type, "function"),
			Function: wireToolFunction{
				Name:      tc.Name,
				Arguments: firstNonEmpty(tc.Arguments, "{}"),
			},
		})
	}
	return out
}

// ---------------------------------------------------------------------------
// credential refresh
// ---------------------------------------------------------------------------

// refreshCredential renews one account's credential in place.
//
// It returns errRefreshTerminal when the vendor says the refresh token itself
// is dead, which is the one failure the pool treats as a reason to park the
// account indefinitely.
//
// Refreshes are serialised per account.  The vendor rotates the refresh token
// on every exchange, so without that lock a second caller would be exchanging
// from a token the first has already replaced.  A caller that finds the stored
// token already rotated by someone else reuses the winner's credential instead
// of exchanging again, which is what keeps a rotation from being spent twice.
func (c *Client) refreshCredential(ctx context.Context, e *entry) error {
	if e == nil {
		return errors.New("codearts: no account to renew")
	}
	// One locked snapshot provides both the id and the credential, so no read of
	// e's fields happens outside the pool lock.
	id, before := c.pool.credSnapshot(e)
	if !before.refreshable() {
		return errors.New("codearts: this credential has no refresh token (or no stored DPoP key), so it cannot be renewed")
	}

	// Serialise per account: the vendor rotates the refresh token it just
	// exchanged, so a second concurrent exchange would be spending a rotation
	// nobody can reuse.
	lock := c.pool.refreshLock(id)
	lock.Lock()
	defer lock.Unlock()

	// Re-read under the lock.  If the token changed while this caller waited,
	// someone else already rotated it and exchanging again would present a
	// token the vendor has retired.
	_, acct := c.pool.credSnapshot(e)
	if acct.RefreshToken != before.RefreshToken {
		return nil
	}

	key, err := keyPairFromStoredJwk(acct.DpopPrivateJwk)
	if err != nil {
		return err
	}
	refreshed, err := c.exchangeRefreshToken(ctx, acct.RefreshToken, acct.CodeVerifier, key)
	if err != nil {
		return err
	}
	// The refresh answer does not repeat the identifying fields, so they are
	// carried over from the credential being renewed.
	refreshed.ID = acct.ID
	refreshed.Note = acct.Note
	refreshed.DomainID = firstNonEmpty(refreshed.DomainID, acct.DomainID)
	refreshed.UserID = firstNonEmpty(refreshed.UserID, acct.UserID)
	refreshed.UserName = firstNonEmpty(refreshed.UserName, acct.UserName)
	if refreshed.RefreshToken == "" {
		// A refresh that returns no new refresh token keeps the old one;
		// dropping it would silently make the account unrefreshable.
		refreshed.RefreshToken = acct.RefreshToken
	}
	c.pool.updateCredential(e, refreshed)
	return nil
}
