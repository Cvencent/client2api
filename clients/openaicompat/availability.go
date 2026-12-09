package openaicompat

// availability.go implements core.ModelAvailabilityProvider for the router's
// pre-flight check.
//
// The account census cannot answer this question for this platform family.
// A relay/vendor can park ONE model on a credential -- or on the whole pool --
// while every other model keeps serving, so Status() reports the platform
// ready and the router enters Chat only to learn, a round trip later, that no
// key can take this id right now.  officeace's cooldown is exactly that shape:
// on 2026-12-09 the gateway skipped a sibling and entered officeace, which
// answered "has a key for model ... but it is cooling down until ..." while
// nothing but this one model was parked (429 after 226 ms).
//
// Chat already decides that state from memory: its candidate scan walks the
// rows, skips invalid/disabled/credit-parked accounts, the per-pair park and
// the account cooldown.  This probe performs the same scan without the
// network, and mirrors the candidateUnavailable contract -- nil means "try
// it", otherwise the refusal has the same shape Chat would return for that
// state (ErrBusy for a cooldown, FailureModelRefused for a pair park,
// ErrNotConfigured when the pool cannot hold this model at all), so the
// router's skip and the module's own answer never disagree.

import (
	"fmt"
	"time"

	"client2api/internal/core"
)

var _ core.ModelAvailabilityProvider = (*source)(nil)

// Available reports whether any account could serve model right now.
func (s *source) Available(model string, free bool) error {
	if s == nil {
		return nil
	}
	_ = free
	now := s.now()
	s.mu.Lock()
	if !s.active {
		s.mu.Unlock()
		return fmt.Errorf("%w: source %s is disabled or removed", core.ErrNotConfigured, s.name)
	}
	if block := s.sourceLimitBlocked(now); block != nil {
		s.mu.Unlock()
		return fmt.Errorf("%w: %s request limit reached; retry after %s", core.ErrBusy, s.name, block.Until.Format(time.RFC3339))
	}
	advertised, cooling := false, false
	for _, p := range s.rows {
		if p.Disabled || s.invalid[p.ID] {
			continue
		}
		serves := false
		for _, m := range p.Models {
			if m == model {
				serves = true
				break
			}
		}
		if !serves {
			continue
		}
		advertised = true
		if s.modelParkedLocked(p.ID, model, now) {
			continue
		}
		if now.Before(s.cooling[p.ID]) {
			cooling = true
			continue
		}
		if block := s.accountLimitBlocked(p.ID, now); block != nil {
			cooling = true
			continue
		}
		if s.pool != nil && s.pool.stateHook != nil && s.pool.stateHook(p.ID) == "low_credit" {
			// A drained wallet: Chat skips it before spending a round trip.
			cooling = true
			continue
		}
		s.mu.Unlock()
		return nil
	}
	parkUntil, parked, coolUntil := s.earliestParkLocked(model, now)
	s.mu.Unlock()

	switch {
	case cooling:
		// The same answer Chat gives when every key that advertises the model
		// is parked by a cooldown: ErrBusy with the park's own instant, which
		// the router reads as "skip this platform without spending a retry".
		e := &coolingError{source: s.name, model: model, until: "the cooldown lapses", untilAt: coolUntil}
		if !coolUntil.IsZero() {
			e.until = coolUntil.Format(time.RFC3339)
		}
		return e
	case parked:
		note := fmt.Sprintf("%s refuses model %q for every configured key (%s); the pair is parked and will be re-asked after the window lapses",
			s.name, model, modelParkReason)
		if !parkUntil.IsZero() {
			note += fmt.Sprintf("; the earliest park lapses at %s", parkUntil.Format(time.RFC3339))
		}
		return core.Fail(s.name, "", core.FailureModelRefused, 0, fmt.Errorf("%s", note))
	case advertised:
		return fmt.Errorf("%w: %s has no ready API key for model %q; scan models first", core.ErrNotConfigured, s.name, model)
	default:
		return fmt.Errorf("%w: %s has no ready API key for model %q; scan models first", core.ErrNotConfigured, s.name, model)
	}
}

// earliestParkLocked reports the soonest live cooldown and pair park among the
// keys that advertise model.  The caller holds s.mu.
func (s *source) earliestParkLocked(model string, now time.Time) (parkUntil time.Time, parked bool, coolUntil time.Time) {
	for _, p := range s.rows {
		if p.Disabled || s.invalid[p.ID] {
			continue
		}
		serves := false
		for _, m := range p.Models {
			if m == model {
				serves = true
				break
			}
		}
		if !serves {
			continue
		}
		if rec, ok := s.modelCool[modelParkKey{id: p.ID, model: model}]; ok && !rec.until.IsZero() && now.Before(rec.until) {
			parked = true
			if parkUntil.IsZero() || rec.until.Before(parkUntil) {
				parkUntil = rec.until
			}
		}
		if until, ok := s.cooling[p.ID]; ok && now.Before(until) {
			if coolUntil.IsZero() || until.Before(coolUntil) {
				coolUntil = until
			}
		}
	}
	return parkUntil, parked, coolUntil
}
