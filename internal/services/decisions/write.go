package decisions

import (
	"context"
	"errors"
	"log/slog"
	"maps"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/decide"
	"github.com/permaily-org/permaily/internal/rulewords"
	"github.com/permaily-org/permaily/pkg/attestation"
)

var _ rulewords.Writer = (*Service)(nil)

// Write sends one person's words to the words' model and answers the draft
// it proposed (rulewords.Writer; ADR 0040, "Plain words"). It sends the
// words and nothing else of the account: account names whose share of the
// spend and whose count of words calls the call is in, and is never sent.
//
// In order: words that rulewords.ValidWords refuses are
// contracts.ErrRuleWordsUnusable, with nothing sent or counted; the call is
// counted against the account's rulewords.CallsPerDay of the day (UTC) in
// this enclave, past which it is contracts.ErrTooManyRequests; with no
// words' model or no key it is contracts.ErrModelUnavailable; it takes one
// of the enclave's slots and is reserved through the spend guard at
// rulewords.Estimate in the account's share, as an attempt of Ask is, and
// is not sent when the guard holds it (contracts.ErrModelUnavailable). One
// attempt is made, never tried again; its reservation is settled once: at
// what the answer reports, at the estimate when it reported nothing or the
// attempt failed after it may have been sent, at nothing when it certainly
// was not. A refused key and the provider's limit stop the guard as Ask's
// do. An answer naming another model is contracts.ErrModelUnavailable; a
// refusal, an answer cut at rulewords.MaxOutputTokens or one that
// rulewords.Read refuses is contracts.ErrRuleWordsUnusable, logged with its
// rulewords.Reason (refused, cut, or the check's), as words refused before
// anything is sent are (words).
//
// Each call is counted by its outcome for /status (WordsCalls).
func (s *Service) Write(ctx context.Context, account, words string) (*rulewords.Written, error) {
	w, err := s.write(ctx, account, words)
	s.countWords(err)
	return w, err
}

// WordsCalls counts this enclave's words calls since it started, by outcome
// (attestation.PersonRulesWordsCalls, every one also at zero): a count of
// the image's fixed kinds, never an account's.
func (s *Service) WordsCalls() map[string]int64 {
	out := make(map[string]int64, len(attestation.PersonRulesWordsCalls))
	for _, k := range attestation.PersonRulesWordsCalls {
		out[k] = 0
	}
	s.wordsMu.Lock()
	defer s.wordsMu.Unlock()
	maps.Copy(out, s.wordsCalls)
	return out
}

// countWords counts one words call by what Write answered: a draft
// proposed, unusable, too many of the account's day, or the model
// unavailable (every other error, the caller's giving up included).
func (s *Service) countWords(err error) {
	kind := attestation.WordsProposed
	switch {
	case err == nil:
	case errors.Is(err, contracts.ErrRuleWordsUnusable):
		kind = attestation.WordsUnusable
	case errors.Is(err, contracts.ErrTooManyRequests):
		kind = attestation.WordsTooMany
	default:
		kind = attestation.WordsUnavailable
	}
	s.wordsMu.Lock()
	defer s.wordsMu.Unlock()
	if s.wordsCalls == nil {
		s.wordsCalls = map[string]int64{}
	}
	s.wordsCalls[kind]++
}

func (s *Service) write(ctx context.Context, account, words string) (*rulewords.Written, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !rulewords.ValidWords(words) {
		s.logUnusable(rulewords.ReasonWords)
		return nil, contracts.ErrRuleWordsUnusable
	}
	if account == "" {
		// Every call is in an account's share: one with none is never sent.
		return nil, contracts.ErrModelUnavailable
	}
	if !s.wordsCall(account) {
		return nil, contracts.ErrTooManyRequests
	}
	if s.writer == nil {
		return nil, contracts.ErrModelUnavailable
	}
	k := s.keyState(ctx)
	if !k.set {
		return nil, contracts.ErrModelUnavailable
	}
	select {
	case s.slots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	est := rulewords.Estimate(words)
	r, h := s.reserve(ctx, est, account, k.fp)
	if r == nil || h != holdNone {
		<-s.slots
		s.logKind(slog.LevelInfo, "decisions: a words call was held by the spend guard", "words_held")
		return nil, contracts.ErrModelUnavailable
	}
	ans, err := s.writer.Write(ctx, words)
	<-s.slots
	if err != nil {
		return nil, s.wordsFailed(ctx, r, est, k.fp, err)
	}
	if ans == nil || ans.Model != s.writer.Name() {
		r.settle(est)
		s.logKind(slog.LevelWarn, "decisions: a words answer named another model", "words_other_model")
		return nil, contracts.ErrModelUnavailable
	}
	if ans.Usage.Reported {
		r.settle(rulewords.Cost(ans.Usage))
	} else {
		r.settle(est)
	}
	s.answered(r)
	if ans.Refused {
		s.logUnusable(rulewords.ReasonRefused)
		return nil, contracts.ErrRuleWordsUnusable
	}
	if ans.Incomplete {
		s.logUnusable(rulewords.ReasonCut)
		return nil, contracts.ErrRuleWordsUnusable
	}
	d, err := rulewords.Read(ans.Text)
	if err != nil {
		why, _ := rulewords.ReasonOf(err) // every refusal of Read's has one
		s.logUnusable(why)
		return nil, contracts.ErrRuleWordsUnusable
	}
	return &rulewords.Written{Draft: d, Model: ans.Model, Prompt: rulewords.PromptVersion}, nil
}

// logUnusable logs one unusable words call: its kind and its reason, one of
// rulewords.Reasons, which the code chose and holds nothing of the words or
// the answer.
func (s *Service) logUnusable(why rulewords.Reason) {
	s.cfg.Log.Log(context.Background(), slog.LevelInfo, "decisions: a words answer was unusable", "kind", "words_unusable", "reason", string(why))
}

// wordsFailed settles a failed attempt and says what it means: the
// context's own error once the caller gave up, contracts.ErrModelUnavailable
// otherwise. A refused key and the provider's limit stop the guard as an
// attempt of Ask does.
func (s *Service) wordsFailed(ctx context.Context, r *reservation, est int64, fp string, err error) error {
	var ae *decide.AttemptError
	if !errors.As(err, &ae) {
		ae = &decide.AttemptError{Err: decide.ErrUnavailable, Sent: true}
	}
	if ae.Sent {
		r.settle(est)
	} else {
		r.settle(0)
	}
	switch {
	case errors.Is(ae.Err, decide.ErrKeyRefused):
		if ae.Sent {
			s.keyRefused(ctx, fp)
		}
		s.logKind(slog.LevelWarn, "decisions: a words call failed", "words_key_refused")
	case errors.Is(ae.Err, decide.ErrProviderLimit):
		s.providerLimit(ctx)
		s.logKind(slog.LevelWarn, "decisions: a words call failed", "words_provider_limit")
	case ctx.Err() != nil:
		return ctx.Err()
	default:
		s.logKind(slog.LevelWarn, "decisions: a words call failed", "words_failed")
	}
	return contracts.ErrModelUnavailable
}

// wordsCall counts one words call of account's today, or says the account
// has made rulewords.CallsPerDay of them in this enclave.
func (s *Service) wordsCall(account string) bool {
	day := dayOf(s.now())
	s.wordsMu.Lock()
	defer s.wordsMu.Unlock()
	if s.wordsDay != day || s.words == nil {
		s.wordsDay, s.words = day, map[string]int{}
	}
	if s.words[account] >= rulewords.CallsPerDay {
		return false
	}
	s.words[account]++
	return true
}
