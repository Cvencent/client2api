package openaicompat

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"client2api/internal/core"
	"client2api/internal/smscap"
)

// The platform this build ships with.  Its model gateway is the Huawei
// AgentArts root the OfficeAce client logs in to; the operator's config can
// override the label and the URL, but the platform itself needs no entry.
const (
	officeAceSourceID       = "officeace"
	officeAceSourceLabel    = "华为"
	officeAceDefaultBaseURL = "https://modelgw-0009.officeace.cn-southwest-2.huaweicloud-agentarts.com/v2"
)

// officeAceSource is a platform that talks to an OfficeAce / Huawei AgentArts
// model gateway.  Two things set it apart from an ordinary relay: it can mint
// its own credentials with the Huawei account login (see officeace_login.go),
// and each of its accounts may live on its own model gateway, so the account's
// URL wins over the platform default.
//
// The wrapper is applied only to relays whose id or host says OfficeAce, so
// every other custom relay keeps exactly its previous surface.
type officeAceSource struct {
	*source

	// eps are the Huawei endpoints.  A zero value falls back to the shipped
	// defaults; tests point them at their own server.
	eps officeAceEndpoints

	loginMu sync.Mutex
	logins  map[string]*officeAceLoginSession

	refreshMu    sync.Mutex
	refreshLocks map[string]*sync.Mutex

	// Premium calls have two independent serialization domains.  A V3
	// credential can be minted from a V5 credential while another goroutine is
	// refreshing the V5 credential, so sharing the refresh lock would deadlock
	// the trial-repair path.  The trial lock prevents two panel actions from
	// placing the same free entitlement order.
	v3Mu    sync.Mutex
	v3Locks map[string]*sync.Mutex

	trialMu    sync.Mutex
	trialLocks map[string]*sync.Mutex

	// repairAt throttles the panel-side trial repair: an account whose
	// login-time order was refused is retried on panel reads, but at most once
	// per officeAceRepairWindow so a permanently ineligible tenant does not
	// knock on the cloud on every balance refresh.
	repairMu sync.Mutex
	repairAt map[string]time.Time

	// The panel's credit reads are the only place that learns an account's
	// live point position, and a drained package makes the model gateway
	// refuse the model key with a bare 401 APIG.1009.  This cache lets the
	// chat failure path tell that exhaustion verdict apart from a genuinely
	// dead key: the former cools down (a refill revives it), the latter is
	// terminal.  A value of -1 means "not drained" (unlimited or credit left).
	pointsMu sync.Mutex
	points   map[string]int64
	pointsAt map[string]time.Time

	// SMS and auto-login state.  The platform token and per-call overrides
	// travel through core.SMSOpts/core.AutoLoginRequest, so no credential is
	// added to SourceConfig.  smsBase is only set by tests.
	smsBase string
	smsRot  smscap.Rotator

	autoMu     sync.Mutex
	autoJobs   map[string]*officeAceAutoJob
	autoDriver officeAceAutoDriver
}

// officeAceLocalSource is the wrapper that can additionally read the logins
// the desktop client already stored.  It exists as its own type because the
// capability is a type assertion: the import tab must stay hidden on a build
// that cannot unwrap the client's DPAPI-protected store, while the account
// login keeps working there.
type officeAceLocalSource struct{ *officeAceSource }

func (o *officeAceSource) officeAceRefreshLock(id string) *sync.Mutex {
	o.refreshMu.Lock()
	defer o.refreshMu.Unlock()
	if o.refreshLocks == nil {
		o.refreshLocks = map[string]*sync.Mutex{}
	}
	lock := o.refreshLocks[id]
	if lock == nil {
		lock = &sync.Mutex{}
		o.refreshLocks[id] = lock
	}
	return lock
}

func (o *officeAceSource) officeAceV3Lock(id string) *sync.Mutex {
	o.v3Mu.Lock()
	defer o.v3Mu.Unlock()
	if o.v3Locks == nil {
		o.v3Locks = map[string]*sync.Mutex{}
	}
	lock := o.v3Locks[id]
	if lock == nil {
		lock = &sync.Mutex{}
		o.v3Locks[id] = lock
	}
	return lock
}

func (o *officeAceSource) officeAceTrialLock(id string) *sync.Mutex {
	o.trialMu.Lock()
	defer o.trialMu.Unlock()
	if o.trialLocks == nil {
		o.trialLocks = map[string]*sync.Mutex{}
	}
	lock := o.trialLocks[id]
	if lock == nil {
		lock = &sync.Mutex{}
		o.trialLocks[id] = lock
	}
	return lock
}

// officeAceRepairDue reports whether a panel read may retry this account's
// login-time trial order, and records the attempt when it may.  The window is
// in-memory only: a restart clears it, which is the desired behaviour -- a
// fresh process gets one repair chance per account per read.
func (o *officeAceSource) officeAceRepairDue(id string, now time.Time) bool {
	o.repairMu.Lock()
	defer o.repairMu.Unlock()
	if last, ok := o.repairAt[id]; ok && now.Sub(last) < officeAceRepairWindow {
		return false
	}
	if o.repairAt == nil {
		o.repairAt = map[string]time.Time{}
	}
	o.repairAt[id] = now
	return true
}

// noteOfficeAcePoints records the credit position a premium read observed and
// acts on it.  remaining -1 records "not drained".
//
// A zero read is the account's own economy, not a minute-scale hiccup: there
// is nothing to refresh and no sibling request that could succeed, so the
// account parks on the quota path the moment the read lands -- without
// waiting for the next chat request to walk into the drained package and pay
// for the discovery with a failed call (issue #57: the panel kept showing the
// row as available between the crash and the next crash).  A non-zero read is
// the opposite verdict: whatever parked the row has healed (a top-up, a daily
// check-in), so the parking is cleared immediately instead of waiting out a
// 5-minute cooldown that no longer means anything.
//
// points may come back; a revoked key does not, so a stale dead-key verdict
// is still superseded -- the read outranks the mark.
func (o *officeAceSource) noteOfficeAcePoints(id string, remaining int64, now time.Time) {
	o.pointsMu.Lock()
	if o.points == nil {
		o.points = map[string]int64{}
		o.pointsAt = map[string]time.Time{}
	}
	o.points[id] = remaining
	o.pointsAt[id] = now
	o.pointsMu.Unlock()
	// The veto that reads this back is what decides dead-key vs credits, and it
	// has to answer across a restart (issue #126): persist the reading.
	o.saveOfficeAcePoints()
	if remaining < 0 {
		// "not drained" records the number without a verdict either way.
		return
	}
	if remaining > 0 {
		o.reviveOfficeAceAccount(id)
		return
	}
	s := o.source
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.invalid[id] {
		delete(s.invalid, id)
	}
	s.parkLocked(id, core.FailureQuota)
}

// reviveOfficeAceAccount clears the quota parking a zero read left behind
// once a later read shows the package refilled.
func (o *officeAceSource) reviveOfficeAceAccount(id string) {
	if o.source == nil {
		return
	}
	s := o.source
	s.mu.Lock()
	defer s.mu.Unlock()
	if until, ok := s.cooling[id]; ok && until.After(s.now()) {
		// The row only re-enters the pick on evidence, and the evidence here
		// is this very read: the same source that parked it unparks it.
		delete(s.cooling, id)
	}
}

// officeAcePointsFileName is where the last credit reading per account survives
// a restart.  It lives beside the module's own accounts.json because it is the
// same kind of state: runtime facts the module keeps about its credentials.
//
// Persisting it is what fixes issue #126.  The veto that decides "this 401 is
// about credits, not the key" is built on "has this account ever been read?"
// -- and with that held only in memory, a boot whose first chat beats the first
// balance sweep has no reading to consult, so the row was marked 账号异常 until
// the operator pressed 余额 by hand and it flipped to 冷却中.  The verdict
// follows the reading, so the reading has to survive the restart.
const officeAcePointsFileName = "officeace_points.json"

type officeAcePointsFile struct {
	Accounts map[string]officeAcePointReading `json:"accounts"`
}

type officeAcePointReading struct {
	Remaining int64     `json:"remaining"`
	ReadAt    time.Time `json:"read_at"`
}

// officeAcePointsPath is "" when the module has no data directory, which keeps
// a hand-built client (tests) fully in-memory.
func (o *officeAceSource) officeAcePointsPath() string {
	if o == nil || o.source == nil || o.source.deps.DataDir == "" {
		return ""
	}
	return filepath.Join(o.source.deps.DataDir, officeAcePointsFileName)
}

// loadOfficeAcePoints restores the persisted readings.  A missing or corrupt
// file is not an error: it means "nothing read yet", which is exactly the state
// a first boot is in.
func (o *officeAceSource) loadOfficeAcePoints() {
	path := o.officeAcePointsPath()
	if path == "" {
		return
	}
	var file officeAcePointsFile
	if err := core.ReadJSON(path, &file); err != nil || len(file.Accounts) == 0 {
		return
	}
	o.pointsMu.Lock()
	defer o.pointsMu.Unlock()
	if o.points == nil {
		o.points = map[string]int64{}
		o.pointsAt = map[string]time.Time{}
	}
	for id, r := range file.Accounts {
		o.points[id] = r.Remaining
		o.pointsAt[id] = r.ReadAt
	}
}

// saveOfficeAcePoints rewrites the persisted readings.  Best-effort: a reading
// that cannot be written must never fail the read that produced it, because the
// in-memory value is still correct for this process.
func (o *officeAceSource) saveOfficeAcePoints() {
	path := o.officeAcePointsPath()
	if path == "" {
		return
	}
	o.pointsMu.Lock()
	file := officeAcePointsFile{Accounts: make(map[string]officeAcePointReading, len(o.pointsAt))}
	for id, at := range o.pointsAt {
		file.Accounts[id] = officeAcePointReading{Remaining: o.points[id], ReadAt: at}
	}
	o.pointsMu.Unlock()
	if len(file.Accounts) == 0 {
		return
	}
	// Still best-effort (a failed write must not fail the read that produced
	// it), but no longer silent (issue #166): a points file that stops being
	// written used to zero every reading on the next restart, and the #104
	// veto treated those zero readings as a drained package.
	if err := core.WriteJSONAtomic(path, file); err != nil && o.deps.Logf != nil {
		o.deps.Logf("openaicompat/%s: writing %s: %v", o.name, path, err)
	}
}

// officeAceRefusalIsCredits reports whether an auth-shaped refusal from this
// vendor is about credits rather than about the key (issue #104).
//
// The signal cannot be the refusal text.  This vendor answers the drained
// package with the very same bare 401 APIG.1009 "AppKey or AppSecret is
// invalid" it would use for a credential problem -- that is documented by the
// fixture the premium tests use to represent exhaustion.  So a message-based
// rule either freezes the drained case (the operator's #57 behaviour) or lets a
// genuinely dead key cool down for ever; neither is acceptable.
//
// The credit position is the discriminator, and the operator narrowed the veto
// on 2026-12-09:
//
//	"401是没有权限，那401这个账号肯定就废了 ... 碰到401，直接就把这个账号停了"
//
//	zero       -> quota park; a refill revives it (#57).  This is the vendor's
//	              billing refusal, not a permission verdict: the account has
//	              nothing to spend, so waiting (and skipping it) is correct.
//	positive   -> 账号异常 immediately.  A 401 with points in hand is the model
//	              App Key / App Secret pair being rejected -- revoked, rotated,
//	              or the entitlement behind it stopped.  Cooling it down only
//	              re-selects it every five minutes and the operator sees a 限流
//	              row that never recovers (2026-12-09: a 50-point account
//	              answered APIG.1009 for days).
//	unlimited  -> same as positive: nothing can be drained, so the key itself
//	              was refused.
//
// This corrects the earlier widening (#104, 2026-11-02), which exempted any
// account with a reading.  Its evidence (#85's "APIG.1009 is never the model
// key dying") was measured on the READ path (IAM-signed models/balance calls);
// chat authenticates with the long-lived App Key / App Secret pair over HTTP
// Basic, and that pair really can be rejected.
//
// An account no read has touched also goes to 账号异常: there is no credit
// opinion to consult, and a 401 that arrives before any read is the same
// permission verdict.
func (o *officeAceSource) officeAceRefusalIsCredits(id string) bool {
	o.pointsMu.Lock()
	defer o.pointsMu.Unlock()
	if _, ok := o.pointsAt[id]; !ok {
		return false
	}
	return o.points[id] == 0
}

// officeAceCreditsExhausted is the veto verdict for one account, in the shape
// the premium tests ask it.  It answers "does this source have a credit opinion
// about the account", which is what officeAceRefusalIsCredits uses.
func (o *officeAceSource) officeAceCreditsExhausted(id string, now time.Time) bool {
	_ = now
	return o.officeAceRefusalIsCredits(id)
}

// bindAuthExhaustedHook teaches the generic source about the exhaustion veto.
// bindStateHook teaches the generic pool to classify the zero-credit parking
// as its own economy verdict instead of a cooldown (issue #24): the account's
// own read is 0 -- there is nothing traffic can do, only a top-up or a daily
// check-in refills it.  Only the zero reading answers; -1 ("not drained") and
// positive readings leave the pool's own cooling verdict untouched.
func (o *officeAceSource) bindStateHook() {
	o.source.pool.mu.Lock()
	o.source.pool.stateHook = func(id string) string {
		o.pointsMu.Lock()
		defer o.pointsMu.Unlock()
		if o.points[id] == 0 && !o.pointsAt[id].IsZero() {
			return "low_credit"
		}
		return ""
	}
	o.source.pool.mu.Unlock()
}

func (o *officeAceSource) bindAuthExhaustedHook() {
	o.source.authExhausted = func(id, refusal string) bool {
		// refusal is accepted and ignored on purpose: for this vendor the text
		// cannot separate exhaustion from a dead key (see above).  The hook
		// takes it because a source that CAN read the text (a relay that spells
		// "insufficient credit" in its 401) would need it.
		_ = refusal
		return o.officeAceRefusalIsCredits(id)
	}
}

func wrapOfficeAceSource(name string, cfg core.SourceConfig, s *source) core.SourceClient {
	if s == nil || !officeAceEndpoint(name, cfg.BaseURL) {
		return s
	}
	oa := &officeAceSource{source: s, eps: defaultOfficeAceEndpoints()}
	oa.loadOfficeAcePoints()
	oa.enableDesktopModelSelection()
	oa.bindStateHook()
	oa.bindAuthExhaustedHook()
	if !officeAceLocalSupported() {
		return oa
	}
	return &officeAceLocalSource{officeAceSource: oa}
}

// officeAceEndpoint reports whether a custom relay is meant to be the OfficeAce
// model gateway.  The id is the operator's own choice; the host is what the
// OfficeAce client stores in its profile.
func officeAceEndpoint(name, baseURL string) bool {
	if strings.EqualFold(strings.TrimSpace(name), "officeace") {
		return true
	}
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || u == nil {
		return false
	}
	return strings.Contains(strings.ToLower(u.Hostname()), "officeace")
}

// officeAceSecureDirs lists the profile stores the OfficeAce client may use.
// The desktop runtime's working directory wins (packages/api); the packaged
// green copy and the legacy HOME fallback stay for already-migrated installs.
func officeAceSecureDirs() []string {
	var out []string
	seen := map[string]bool{}
	add := func(dir string) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			return
		}
		dir = filepath.Clean(dir)
		key := strings.ToLower(dir)
		if seen[key] {
			return
		}
		if st, err := os.Stat(dir); err != nil || !st.IsDir() {
			return
		}
		if len(officeAceProfileFiles(dir)) == 0 {
			return
		}
		seen[key] = true
		out = append(out, dir)
	}
	if dir := strings.TrimSpace(os.Getenv(officeAceSecureDirEnv)); dir != "" {
		add(dir)
		// The client itself treats the override as exclusive: when it is set,
		// that directory is the whole profile store.  Honouring the same rule
		// keeps an overridden install from also reading the real one.
		return out
	}
	rel := filepath.FromSlash(officeAceSecureDirRel)
	for _, root := range officeAceInstallDirs() {
		add(filepath.Join(root, "packages", "api", rel))
		add(filepath.Join(root, "packages", "green-package", "api", rel))
	}
	if home, err := os.UserHomeDir(); err == nil {
		add(filepath.Join(home, rel))
	}
	return out
}

// officeAceCandidates reads every OfficeAce profile it can find.  A profile
// whose key or envelope cannot be read is still reported, with the reason, so
// the panel can explain the failure instead of showing an empty list.
func officeAceCandidates() []officeAceCandidate {
	var out []officeAceCandidate
	for _, dir := range officeAceSecureDirs() {
		files := officeAceProfileFiles(dir)
		if len(files) == 0 {
			continue
		}
		secret, keyErr := officeAceInstallSecret(dir)
		var key []byte
		if keyErr == nil {
			key = officeAceProfileKey(secret)
		}
		for _, file := range files {
			cand := officeAceCandidate{path: file.path, err: keyErr}
			if keyErr == nil {
				cand.cred, cand.err = officeAceReadProfile(file, key)
			}
			out = append(out, cand)
		}
	}
	return out
}

func officeAceInstallSecret(dir string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(dir, officeAceKeyFileName))
	if err != nil {
		return "", fmt.Errorf("reading %s: %w", officeAceKeyFileName, err)
	}
	return parseOfficeAceInstallSecret(raw, unprotectOfficeAceDPAPI)
}

func officeAceReadProfile(file officeAceProfileFile, key []byte) (officeAceCredential, error) {
	raw, err := os.ReadFile(file.path)
	if err != nil {
		return officeAceCredential{}, err
	}
	plain, err := decryptOfficeAceProfile(raw, key)
	if err != nil {
		return officeAceCredential{}, err
	}
	return parseOfficeAceCredential(plain, file.path, file.userID)
}

// Discover lists the OfficeAce logins this machine already holds.  It is
// read-only and never returns the key pair itself.
func (s *officeAceLocalSource) Discover(ctx context.Context) ([]core.DiscoveredCredential, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	srcBase := normalizeOfficeAceBaseURL(s.source.currentBaseURL())
	out := []core.DiscoveredCredential{}
	for _, cand := range officeAceCandidates() {
		dc := core.DiscoveredCredential{Path: cand.path, Kind: "officeace-oauth-profile"}
		if cand.err != nil {
			dc.Label = officeAceLabelFromPath(cand.path)
			dc.Note = "无法读取 OfficeAce 凭据：" + cand.err.Error()
			out = append(out, dc)
			continue
		}
		cred := cand.cred
		dc.Label = cred.label()
		if !cred.usable() {
			dc.Note = "该 OfficeAce 登录没有模型网关信息（model_app_key / model_app_secret）"
			out = append(out, dc)
			continue
		}
		mismatch := srcBase != "" && cred.BaseURL != "" && srcBase != cred.BaseURL
		dc.Note = officeAceNote(cred, srcBase, mismatch)
		// Each OfficeAce account carries the model gateway the client recorded
		// for it, so an account on another gateway is imported with its own
		// URL instead of being refused.
		dc.Importable = true
		dc.Imported = s.source.hasCredential(cred.AppKey, cred.AppSecret)
		out = append(out, dc)
	}
	return out, nil
}

// Import adopts the named OfficeAce logins, or every importable one when all is
// true.  The key pair lands in this relay's own account store; the OfficeAce
// client keeps its copy.
func (s *officeAceLocalSource) Import(ctx context.Context, paths []string, all bool) ([]core.AccountRecord, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(paths) == 0 && !all {
		// CredentialImporter contract: an empty selection that did not ask for
		// "all" is a no-op, not an implicit import everything.
		return nil, nil
	}
	cands := officeAceCandidates()
	var selected []officeAceCandidate
	if all {
		for _, cand := range cands {
			if officeAceSelectable(cand) {
				selected = append(selected, cand)
			}
		}
		if all && len(selected) == 0 {
			return nil, errors.New("officeace: no importable OfficeAce credential found on this machine")
		}
	} else {
		byPath := make(map[string]officeAceCandidate, len(cands))
		for _, cand := range cands {
			byPath[filepath.Clean(cand.path)] = cand
		}
		for _, p := range paths {
			p = strings.TrimSpace(p)
			cand, ok := byPath[filepath.Clean(p)]
			if !ok {
				selected = append(selected, officeAceCandidate{path: p, err: errors.New("no such OfficeAce credential file")})
				continue
			}
			selected = append(selected, cand)
		}
	}
	var (
		out      []core.AccountRecord
		failures []string
	)
	for _, cand := range selected {
		label := officeAceLabelFromPath(cand.path)
		if cand.err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", cand.path, cand.err))
			continue
		}
		cred := cand.cred
		if !cred.usable() {
			failures = append(failures, fmt.Sprintf("%s: the OfficeAce login carries no model_app_key / model_app_secret pair", cand.path))
			continue
		}
		rec, err := s.source.addAccount(ctx, core.AccountSpec{
			ID:    cred.accountID(),
			Label: firstNonEmpty(cred.label(), label),
			Fields: map[string]string{
				"api_key":    cred.AppKey,
				"app_secret": cred.AppSecret,
			},
		}, cred.BaseURL)
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", cand.path, err))
			continue
		}
		if cred.Session != nil {
			if err := s.saveOfficeAceSession(rec.ID, *cred.Session); err != nil {
				s.source.deps.Log("%s: imported %s, but its cloud session could not be stored: %v", officeAceSourceID, rec.ID, core.Redact(err.Error()))
			}
		}
		out = append(out, rec)
	}
	if len(out) == 0 {
		if len(failures) > 0 {
			return nil, errors.New(strings.Join(failures, "; "))
		}
		return nil, errors.New("officeace: no OfficeAce credential was selected")
	}
	return out, nil
}

func officeAceSelectable(cand officeAceCandidate) bool {
	return cand.err == nil && cand.cred.usable()
}

func officeAceNote(cred officeAceCredential, srcBase string, mismatch bool) string {
	var b strings.Builder
	b.WriteString("OfficeAce 客户端（华为账号 OAuth）")
	if cred.BaseURL != "" {
		b.WriteString("；上游 " + cred.BaseURL)
	}
	if mismatch {
		b.WriteString("；与本平台的默认地址（" + srcBase + "）不同，导入后这个账号走它自己的网关地址")
	} else {
		b.WriteString("；导入后点“扫描模型”。Key 在客户端重新登录并轮换后可再次导入覆盖")
	}
	return b.String()
}

func officeAceLabelFromPath(path string) string {
	name := strings.TrimSuffix(filepath.Base(path), officeAceFileSuffix)
	name = strings.TrimPrefix(name, officeAceFilePrefix)
	if decoded := officeAceDecodeUserID(name); decoded != "" {
		return truncate(decoded, 40)
	}
	return filepath.Base(path)
}

// --- small helpers ----------------------------------------------------------

func (s *source) currentBaseURL() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg.BaseURL
}

// hasCredential reports whether the pool already holds this exact pair.  It
// compares secrets in memory only; nothing is written or logged.
func (s *source) hasCredential(appKey, appSecret string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, row := range s.rows {
		if row.APIKey == appKey && row.AppSecret == appSecret {
			return true
		}
	}
	return false
}
