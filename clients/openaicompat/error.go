package openaicompat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"client2api/internal/core"
)

// failureKind is this module's own, finer vocabulary, borrowed from the
// openrouter module: collapsing vendor errors early would lose the distinction
// between "this key is out of money" (park for a while) and "this model does
// not exist" (do not blame the account at all).
type failureKind string

const (
	kindNone            failureKind = ""
	kindCredit          failureKind = "credit"
	kindDailyQuota      failureKind = "daily"
	kindRateLimit       failureKind = "rate_limit"
	kindAuth            failureKind = "auth"
	kindNotFound        failureKind = "not_found"
	kindModelTurnedAway failureKind = "model_turned_away"
	kindBlocked         failureKind = "blocked"
	kindServer          failureKind = "server"
	kindClient          failureKind = "client"
	// kindForbidden is a 403 whose text names neither a dead credential nor a
	// satisfied billing complaint.  Relays use 403 for three different things
	// -- a revoked key, a spent free tier, and "this account is not allowed
	// this group/model" -- and only the first is about the credential.  It is
	// kept apart from kindAuth so it rotates and fails over instead of marking
	// the key 账号异常.
	kindForbidden failureKind = "forbidden"
	// kindPayloadTooLarge is HTTP 413.  It is deliberately its own kind rather
	// than part of kindClient: the body was too large for THIS provider's own
	// limit, and providers differ by orders of magnitude (a 32 KiB edge limit
	// next to a 10 MiB one).  Sending the same request to a sibling with a
	// bigger ceiling is a genuine chance of serving the caller, so it must not
	// be lumped in with the "every provider refuses this shape" 400/422 class.
	kindImageRefused    failureKind = "image_refused"
	kindPayloadTooLarge failureKind = "payload_too_large"
)

var (
	creditMarkers = []string{
		"insufficient credit", "insufficient balance", "not enough credit",
		"out of credit", "no credit", "requires more credit", "add credit",
		"credit limit", "payment required", "exceeded your current quota",
		"quota exceeded", "insufficient_quota", "billing",
		// A relay that meters a free tier per window refuses with 403, not 429,
		// once that window is spent: chatanywhere answers "The free points
		// available in the current 7-day window are insufficient for this
		// request".  Read as auth, that marks the credential 账号异常 and asks
		// the operator to re-import a key that is perfectly valid; the window
		// resets on its own, which is exactly what the quota cooldown models.
		"insufficient for this request", "free points", "7-day window",
		// The pre-consume vendors: they estimate each request's cost and refuse
		// with 403 "Not enough quota to pre-consume for this request: ¥x
		// remaining, ¥y required" when the estimate exceeds the balance.  Small
		// requests pre-consume fine, so the same account answers 200 and 403
		// interchangeably -- "insufficient quota" does not contain-match this
		// wording, and unclassified the 403 lands on kindForbidden, keeping a
		// ¥0 account ready while every large request burns a 12-18s round trip
		// before failing over (issue #77).
		"not enough quota", "to pre-consume",
		"点数不足", "额度不足", "余额不足", "配额不足", "额度已用完",
	}
	rateMarkers = []string{
		"rate limit", "rate-limit", "ratelimit", "too many requests",
		"requests per", "temporarily rate-limited", "slow down", "try again in",
	}
	authMarkers = []string{
		"no auth credentials", "missing authentication", "invalid api key",
		"invalid_api_key", "api key not found", "invalid key",
		"key was disabled", "key has been disabled", "revoked", "unauthorized",
		"authentication", "invalid credentials",
		"appkey or appsecret is invalid",
	}
	notFoundMarkers = []string{
		"model not found", "not a valid model", "unknown model",
		"invalid model", "does not exist", "no such model",
	}
	// banMarkers are the 403s that really do end a credential's life.  They
	// must stay ahead of the ambiguous-403 branch, or a banned key would be
	// kept in rotation and asked again on every request.
	banMarkers = []string{
		"banned", "has been banned", "account is banned", "封禁", "已封",
		"account suspended", "account disabled", "key has been disabled",
	}
	// turnedAwayMarkers name refusals about what the model can do on this
	// relay, not about the credential or the content: the relay's upstream
	// cannot serve tools (or this tool shape) for the model that was asked
	// for.  The vendor wording is "当前模型或上游不支持工具调用", which reads
	// like the model cannot call tools at all but only ever means "not on
	// this relay".  Classifying them as a model-scoped refusal is what lets
	// the gateway move a model-group request to a sibling that does serve
	// tools instead of returning the 400 to the caller.
	//
	// The group-permission entries are the same shape one level up: lingxiai
	// answers "No permission to access group Gemini 反重力" with a 403 while the
	// key serves every other group fine.  The status-only branch read that 403
	// as a dead credential and marked the whole key 账号异常, which also took
	// the models it CAN serve out of rotation.
	turnedAwayMarkers = []string{
		"tool choice not supported", "tool_choice not supported",
		"model_tool_choice_not_supported", "model_tool_not_supported",
		"does not support tool", "doesn't support tool", "do not support tool",
		"not support tool calling", "not support function call",
		"tool use is not supported", "tools are not supported",
		"不支持工具调用", "不支持工具", "不支持函数调用",
		"no permission to access group", "permission to access group",
		"无权访问分组", "无权访问该分组", "分组无权限",
	}
	// imageRefusedMarkers name an IMAGE-content refusal: the vendor's filter
	// rejected the picture itself.  Filters disagree per platform -- the same
	// image officeace refuses loomy serves (issue #243) -- so this maps to
	// core.FailureImageRefused and the gateway makes ONE platform change.
	imageRefusedMarkers = []string{
		"image_url.url field is unsafe", "image_url is unsafe",
		"image is unsafe", "unsafe image",
		"image rejected", "image content rejected",
	}
	// wireMismatchMarkers name a vendor answering with a DIFFERENT wire
	// protocol than the one the request used: "contents is required" is
	// Gemini's native parser refusing an OpenAI-shaped body (issue #239 --
	// lingxiai moved gemini-3.8-flash to a group whose backend only serves
	// the native line).  The credential is fine; the fix is on the relay's
	// routing, so this must not park the account and the text should point
	// the operator at the wire mismatch instead of a generic 500.
	wireMismatchMarkers = []string{
		"contents is required", "contents field is required",
		"contents: required", "'contents' is required",
	}
	blockedMarkers = []string{
		"flagged", "moderation", "moderated", "content policy",
		"content_policy", "prohibited", "violates",
	}
)

func containsMarker(text string, markers []string) bool {
	if text == "" {
		return false
	}
	lower := strings.ToLower(text)
	for _, m := range markers {
		if m == "" {
			continue
		}
		if strings.Contains(lower, strings.ToLower(m)) || strings.Contains(text, m) {
			return true
		}
	}
	return false
}

// hasJSONErrorEnvelope reports whether a raw response body carries any JSON:
// an error envelope or an object.  A body that carries none of it -- a bare
// word like "openai_error", an HTML error page -- cannot match any marker
// table, so the caller falls back to the status's own semantics.
func hasJSONErrorEnvelope(body string) bool {
	return strings.ContainsAny(body, "{}")
}

// ambiguousChatStatuses are the statuses whose bare form means nothing useful
// on a chat endpoint.  A text/plain 429 or a 401 is a complete vendor verdict
// (throttled, rejected key) and the status branch classifies it correctly; a
// bare 404 is not -- a model that the same relay served seconds earlier is not
// "not found", and 498 is not a standard status at all.  hcnsec intermittently
// answers both with the bare word "openai_error" between perfectly served
// turns, and reading them through the status table turned a transient relay
// hiccup into a terminal caller-shaped refusal.
func ambiguousChatStatus(status int) bool {
	return status == http.StatusNotFound || (status >= 400 && status < 500 &&
		status != http.StatusUnauthorized && status != http.StatusPaymentRequired &&
		status != http.StatusTooManyRequests && status != http.StatusRequestEntityTooLarge &&
		status != http.StatusForbidden && status != http.StatusBadRequest && status != http.StatusUnprocessableEntity)
}

// classifyFailure is a pure function of the status and the message text.
func classifyFailure(status int, text string) failureKind {
	if status == 402 {
		return kindCredit
	}
	if containsMarker(text, imageRefusedMarkers) {
		return kindImageRefused
	}
	if containsMarker(text, blockedMarkers) {
		return kindBlocked
	}
	if containsMarker(text, creditMarkers) {
		return kindCredit
	}
	if containsMarker(text, notFoundMarkers) {
		return kindNotFound
	}
	// The tool-capability refusal must be tested before the auth/rate tables
	// but after not-found: a message that names both ("model not found" and
	// "tools") is still a missing model.  It lands before the status-only
	// branches so a 400 carrying it stops reading as a generic client error
	// that fails the request instead of failing the platform over.
	if containsMarker(text, turnedAwayMarkers) {
		return kindModelTurnedAway
	}
	// A ban is the one 403 that really is terminal for the credential: the
	// vendor will never serve this key again, so the row has to become 账号异常
	// and stop consuming requests.
	if containsMarker(text, banMarkers) {
		return kindAuth
	}
	if containsMarker(text, authMarkers) {
		return kindAuth
	}
	if containsMarker(text, rateMarkers) {
		return kindRateLimit
	}
	switch {
	case status == 401:
		return kindAuth
	case status == 403:
		// A bare 403 is ambiguous, and the two ways of guessing wrong are not
		// equally bad.  Calling it auth (the old behaviour) marks the key
		// 账号异常 and removes a credential that may be perfectly good; calling
		// it a transport fault keeps the account in rotation and lets the
		// sibling account or the next platform serve the turn.  A 403 that
		// really means "this key is dead" says so -- "invalid api key", "has
		// been banned", "revoked" -- and those are matched above.
		return kindForbidden
	case status == 413:
		return kindPayloadTooLarge
	case status == 429:
		return kindRateLimit
	case status == 404:
		// A structured 404 with no not-found marker is still most likely a
		// missing route or missing model on THIS relay.  kindNotFound maps to
		// FailureModelRefused, which keeps the account healthy and moves the
		// request to the next platform -- the same verdict trae, openrouter,
		// kilocode, minimaxcode and lobsterai hand down, and the reason the
		// gateway's old "unclassified 404" guess was retired.
		return kindNotFound
	case status >= 500:
		return kindServer
	case status >= 400:
		return kindClient
	}
	return kindNone
}

func coreKindFor(k failureKind) core.FailureKind {
	switch k {
	case kindCredit, kindDailyQuota:
		return core.FailureQuota
	case kindRateLimit:
		return core.FailureRateLimited
	case kindModelTurnedAway:
		return core.FailureModelRefused
	case kindNotFound:
		// "This model / this route does not exist here": the credential is not
		// implicated, and every account on this relay would answer the same, so
		// the request belongs on the next platform.  FailureModelRefused is the
		// kind that does both; the other not-found-carrying modules already
		// answer this way.
		return core.FailureModelRefused
	case kindAuth:
		return core.FailureAuth
	case kindForbidden:
		// An ambiguous 403: the credential is not provably dead, so nothing is
		// marked invalid.  FailureModelRefused is the shape that keeps the
		// account in rotation, records the model as unavailable on this
		// platform, and lets the gateway try a sibling -- which is what the
		// group-permission refusals and the spent-free-tier refusals need.
		return core.FailureModelRefused
	case kindServer:
		return core.FailureUpstream
	case kindBlocked:
		return core.FailureContentBlocked
	case kindImageRefused:
		// Filters disagree per platform (issue #243): one platform change is
		// worth it, and the gateway bounds it to a single hop.
		return core.FailureImageRefused
	case kindPayloadTooLarge:
		// This provider's own request-size ceiling refused the body.  A sibling
		// account may have a larger one, and a sibling platform almost certainly
		// does, so this has to rotate and fail over.  FailureUpstream is the
		// kind that does both; the vendor's 413 is preserved on the Failure, so
		// a caller that exhausts every candidate still sees 413 rather than a
		// generic 502.
		return core.FailureUpstream
	default:
		return core.FailureOther
	}
}

// --- error envelope ----------------------------------------------------------

type compatErrorEnvelope struct {
	Error struct {
		Message string `json:"message"`
		Code    any    `json:"code"`
		Type    string `json:"type"`
	} `json:"error"`
	Message string `json:"message"`
}

func parseErrorEnvelope(body []byte) (int, string) {
	var env compatErrorEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return 0, ""
	}
	code, _ := toInt(env.Error.Code)
	msg := strings.TrimSpace(env.Error.Message)
	if msg == "" {
		msg = strings.TrimSpace(env.Message)
	}
	if msg == "" {
		msg = strings.TrimSpace(env.Error.Type)
	}
	return code, msg
}

func errorTextOf(body []byte) string {
	_, msg := parseErrorEnvelope(body)
	if msg != "" {
		return truncate(msg, 300)
	}
	return truncate(strings.TrimSpace(string(body)), 300)
}

func toInt(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	case json.Number:
		i, err := n.Int64()
		return int(i), err == nil
	}
	return 0, false
}

// upstreamError is the transport-level detail inside a core.Failure.
type upstreamError struct {
	Op     string
	Status int
	Msg    string
}

func (e *upstreamError) Error() string {
	if e.Status > 0 {
		return fmt.Sprintf("openai-compat: %s (HTTP %d): %s", e.Op, e.Status, e.Msg)
	}
	return fmt.Sprintf("openai-compat: %s: %s", e.Op, e.Msg)
}

// scrubFor strips anything credential-shaped out of a message.
func (c *Client) scrubFor(accountID, msg string) string {
	for _, p := range c.cfg.Providers {
		if p.ID == accountID && p.APIKey != "" {
			msg = strings.ReplaceAll(msg, p.APIKey, "<redacted>")
		}
	}
	if c.pool != nil {
		if p, ok := c.pool.byID(accountID); ok && p.APIKey != "" {
			msg = strings.ReplaceAll(msg, p.APIKey, "<redacted>")
		}
	}
	msg = core.Redact(msg)
	return truncate(msg, 300)
}

// classifyHTTP turns a non-2xx response into a typed failure.  header may be
// nil: a rate-limit verdict that carries a Retry-After hint hands that hint to
// the gateway, which parks the (account, model) pair for exactly that long
// instead of doubling its own backoff (issue #9).
func (c *Client) classifyHTTP(op, accountID string, status int, body []byte, header http.Header) error {
	_, msg := parseErrorEnvelope(body)
	if msg == "" {
		msg = truncate(strings.TrimSpace(string(body)), 300)
	}
	k := classifyFailure(status, msg)
	// A bare status whose chat semantics are meaningless -- a 404 for a model
	// the relay served seconds earlier, a non-standard 498 -- with a body that
	// names no vendor verdict is a relay hiccup, not a refusal.  Clear status
	// verdicts (401/402/403/400/413/422/429, 5xx) and any JSON body keep the
	// whole classification below.  See ambiguousChatStatus.
	if ambiguousChatStatus(status) && !hasJSONErrorEnvelope(string(body)) {
		k = kindServer
	}
	msg = c.scrubFor(accountID, msg)
	f := core.Fail(c.Name(), accountID, coreKindFor(k), status, &upstreamError{Op: op, Status: status, Msg: msg})
	if k == kindRateLimit {
		f.RetryAfter = parseRetryAfter(header)
	}
	return f
}

// parseRetryAfter honours the reset headers relays actually send, capped at two
// hours so a broken or hostile value cannot park an account for a week.  The
// same three forms cline/trae/qwenwork already parse: "Retry-After" in seconds
// or as an HTTP date, "X-Ratelimit-Reset" as an epoch second count, and
// "Retry-After-Ms" in milliseconds (issue #9).
// parseRetryAfter delegates to the shared parser (issue #210): the local
// copy read X-Ratelimit-Reset as "seconds from now", turning the vendor's
// 90-second window into the 2 * time.Hour cap -- and an already-reset window into the
// same parking.  core.RetryAfterReset handles the epoch spelling, the past
// window ("no wait") and the relative forms.
func parseRetryAfter(h http.Header) time.Duration {
	return core.RetryAfterReset(h, 2*time.Hour)
}

// classifyUpstream turns a transport error into a typed failure.
//
// An error that means "this URL cannot be used at all" -- unsupported scheme,
// unresolvable host from a typo -- is a CONFIGURATION fault, not a vendor
// one: it used to land on kindServer, so the gateway answered 502 with the
// "vendor is degraded, retry" hint about a misspelled base_url, and three
// identical failures spent the provider's failure budget and parked the
// account (issue #21).  FailureOther is the shape noteProviderFailure already
// skips, so the account stays in the pool and nothing suggests retrying.
func (c *Client) classifyUpstream(accountID string, err error) error {
	if err == nil {
		return nil
	}
	// A caller cancellation or an exhausted deadline is not a verdict about
	// the platform, and its identity must survive the envelope: the gateway's
	// failureReason probes errors.Is(err, context.Canceled/DeadlineExceeded)
	// to name the row 调用方已取消 / 请求超时, and the routing loop treats a
	// bare context.Canceled as "nobody's failure".  classifyUpstream used to
	// recognise both and then map them to kindNone -> FailureOther inside a
	// fresh upstreamError whose Unwrap chain drops the original error, so the
	// identity was severed right here and the same cancellation wore the
	// 上游拒绝 label or the 调用方已取消 one depending on which layer noticed
	// it first (issue #69).  Handing the error back unwrapped keeps those
	// probes working and leaves the classification of real vendor faults
	// untouched.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	k := kindServer
	if isTimeout(err) {
		k = kindServer
	} else if isUnusableURLError(err) {
		k = kindClient
	}
	msg := truncate(core.Redact(err.Error()), 300)
	// A wire mismatch is a RELAY misroute: the credential is fine, and the
	// same OpenAI-shaped body will land on the same native-only backend via
	// any sibling, so failover would just repeat the 500 (issue #239).  The
	// message names the mismatch -- the status text itself ("contents is
	// required") gives an operator nothing actionable.
	if containsMarker(msg, wireMismatchMarkers) {
		return core.Fail(c.Name(), accountID, core.FailureUpstream, 0, &upstreamError{Op: "request",
			Msg: msg + "（疑似线格式不匹配：厂商把该模型路由到了 Gemini 原生接口，OpenAI 兼容线不可用；请向厂商反馈或为该分组挂兼容接口）"})
	}
	return core.Fail(c.Name(), accountID, coreKindFor(k), 0, &upstreamError{Op: "request", Msg: msg})
}

// unusableURLMarkers are the transport-layer spellings of "the request never
// left because the address itself is wrong".  A DNS failure is included: a
// typo'd host name produces the same misleading "vendor down" surface as a
// typo'd scheme, and a relay that really existed does not disappear between
// two saves.
var unusableURLMarkers = []string{
	"unsupported protocol scheme",
	"no such host",
	"not a valid url",
	"invalid url",
}

func isUnusableURLError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, m := range unusableURLMarkers {
		if strings.Contains(msg, m) {
			return true
		}
	}
	return false
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// retryableChatError decides whether another provider is worth trying.
func retryableChatError(err error) bool {
	if err == nil {
		return false
	}
	var f *core.Failure
	if !errors.As(err, &f) {
		return false
	}
	switch f.Kind {
	case core.FailureQuota, core.FailureRateLimited, core.FailureAuth:
		return true
	case core.FailureUpstream:
		// Re-sending the same oversized body to the same relay re-trips the
		// same 413; every account on the platform shares its size ceiling.
		// Stop the in-platform loop here so the gateway fails over to a roomier
		// platform after one attempt instead of spending maxRotate round trips
		// re-uploading a body the relay already refused.
		return f.Status != http.StatusRequestEntityTooLarge
	}
	return false
}

// failureStatus returns the HTTP status carried by a classified *core.Failure,
// or 0 when the error names none.  Callers use it to keep request-scoped
// refusals (a 413 "body too large") from parking an otherwise healthy account.
func failureStatus(err error) int {
	var f *core.Failure
	if errors.As(err, &f) {
		return f.Status
	}
	return 0
}

// describeError is the one line Status()/Detail carries.
func describeError(err error) string {
	if err == nil {
		return ""
	}
	return truncate(core.Redact(err.Error()), 300)
}
