package providersync_test

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The simulation's proof (docs/testing.md, "The simulation"): defects
// known to have existed, and guards removed, put back one at a time
// through the compiler's -overlay (the tree is never edited), each
// mutant's long run compared seed by seed with the engine's own. A mutant
// is found on a seed when that seed breaks a rule it does not break
// without the mutant.
//
//	PROVIDERSYNC_SIM_MUTANTS=all PROVIDERSYNC_SIM_SEEDS=200 PROVIDERSYNC_SIM_CHUNK=25 PROVIDERSYNC_SIM_PROCS=8 \
//	  go test ./internal/services/providersync -run TestSimMutants -timeout 3h -v

type simEdit struct{ file, old, new string }

type simMutant struct {
	name, family string
	edits        []simEdit
}

var simMutants = []simMutant{
	{"graph-change-live", "the eighth round's 49293: every Graph delta item taken as live, whatever its date", []simEdit{
		{"graph.go", "if !held && !toldLive(c) && (c == nil || c.State != mailboxes.ClaimImporting) && st.graphOld(ch.Date) {", "if false {"},
		{"graph.go", "live := ch.Date.IsZero() || !ch.Date.Before(st.box.ConnectedAt) || toldLive(c)", "live := true"},
	}},
	{"u2-no-own-place-mark", "U2: a refusal for the folder's own place marks nothing", []simEdit{
		{"graph.go", "if w.placeRefused && w.parent == fe.c.FolderID {", "if false && w.placeRefused {"},
	}},
	{"u3-fold-reads-one-by-one", "U3: fold# entries read one by one, not by their listing", []simEdit{
		{"step.go", "if t, ok := st.ps.foldText(h); !ok || t.version < ent.Version {", "if t, ok := st.ps.foldText(h); false && (!ok || t.version < ent.Version) {"},
	}},
	{"u6-left-over-claims-stay", "U6: an excluded folder's unit and the walk leave a claim left unfinished", []simEdit{
		{"graph.go", "if c == nil || c.Deleted {\n\t\t\t\t\treturn nil\n\t\t\t\t}\n\t\t\t\tswitch c.State {", "if c == nil || c.Deleted || true {\n\t\t\t\t\treturn nil\n\t\t\t\t}\n\t\t\t\tswitch c.State {"},
		{"counts.go", "return age >= TallyEvery", "return false && age >= TallyEvery"},
	}},
	{"u7-retired-counted-settled", "U7: Graph's rotation counts a retired folder settled", []simEdit{
		{"graph.go", "for i := 0; i < n && st.settledCount() < n; i++ {", "for i := 0; i < n && len(st.ps.settled) < n; i++ {"},
	}},
	{"u10-newer-reading-link", "U10: a resumed unit moves to the newer reading's link", []simEdit{
		{"graph.go", "if resumedFrom != nil {", "if false && resumedFrom != nil {"},
	}},
	{"u11-round-blanks-live", "U11: an add-only round blanks the live position", []simEdit{
		{"graph.go", "if fe.c != nil && fe.c.Delta != \"\" {", "if false && fe.c != nil && fe.c.Delta != \"\" {"},
	}},
	{"d44-past-depth-unknown", "D44: a message past the depth bound placed unknown", []simEdit{
		{"reconcile.go", "\t\tif root != \"\" {\n\t\t\t// A chain past MaxFolderDepth", "\t\tif false && root != \"\" {\n\t\t\t// A chain past MaxFolderDepth"},
	}},
	{"v1-listing-from-the-start", "V1: the fold# listing starts again after every cut", []simEdit{
		{"step.go", "fl := st.ps.foldList", "fl := (*foldListing)(nil)"},
	}},
	{"v2-no-progress-ok", "V2: a poll that read nothing ends OK", []simEdit{
		{"poll.go", "if ps.outcome == providers.OutcomeOK && ps.steps > 0 && !ps.last401.Load() && !ps.progressed.Load() && (!ps.readOK.Load() || ps.claimsOpen() || ps.undone.Load()) {", "if false {"},
	}},
	{"u5-streak-any-authorisation", "U5/V3: a streak counts across reconnections", []simEdit{
		{"poll.go", "return sched.LastOutcome == o && sched.Auth == mailboxes.AuthOf(g)", "return sched.LastOutcome == o"},
	}},
	{"u4-unread-not-retried", "U4: an unread schedule waits for the next deep pass", []simEdit{
		{"due.go", "e.count(\"schedule_unreadable\")\n\t\tkeepIn(e, &e.scheduleRetry, ent.Key, ent)", "e.count(\"schedule_unreadable\")"},
	}},
	{"evidence-not-read", "the audit's b: a deletion decided on an earlier answer, not one read after its checking write", []simEdit{
		{"effects.go", "\tevs, err := st.source(w).Evidence(st.ctx, s, []providers.Occurrence{o})\n\tif err != nil {\n\t\treturn providers.Evidence{}, err\n\t}\n\tif len(evs) != 1 || evs[0].Occurrence != o {\n\t\treturn providers.Evidence{}, providers.ErrInvalid\n\t}\n\treturn evs[0], nil\n}",
			"\tst.e.mu.Lock()\n\tif ev, ok := mutEvidence[o]; ok && ev.Fact == providers.FactNotFound {\n\t\tst.e.mu.Unlock()\n\t\treturn ev, nil\n\t}\n\tst.e.mu.Unlock()\n\tevs, err := st.source(w).Evidence(st.ctx, s, []providers.Occurrence{o})\n\tif err != nil {\n\t\treturn providers.Evidence{}, err\n\t}\n\tif len(evs) != 1 || evs[0].Occurrence != o {\n\t\treturn providers.Evidence{}, providers.ErrInvalid\n\t}\n\tst.e.mu.Lock()\n\tmutEvidence[o] = evs[0]\n\tst.e.mu.Unlock()\n\treturn evs[0], nil\n}\n\nvar mutEvidence = map[providers.Occurrence]providers.Evidence{}"},
	}},
	{"ancestry-is-evidence", "I2: a folder's ancestry taken as evidence", []simEdit{
		{"effects.go", `return st.caps.WellKnownIsEvidence && st.list != nil && st.list.WellKnownOf(ev.Parent) != ""`, `return st.caps.WellKnownIsEvidence && st.list != nil && st.list.ClassOf(ev.Parent) == providers.ClassExcluded`},
	}},
	{"no-checking-write", "G2: evidence read without the claim's checking write", []simEdit{
		{"effects.go", "case mailboxes.ClaimStored:\n\t\treturn st.checking(w)", "case mailboxes.ClaimStored:\n\t\tw.opened = true\n\t\treturn nil"},
		{"../mailboxes/providers.go", "(w.To == ClaimDeleting && c.Occurrence.Kind == contracts.MailboxIMAP)", "w.To == ClaimDeleting"},
	}},
	{"no-fact-is-gone", "evidence: no answer read as gone (for IMAP, X6: a FactNone of the message's folder taken for evidence)", []simEdit{
		{"effects.go", "\tif st.gone(ev) {\n\t\tif err := imp.Transit(st.ctx, st.box, c, mailboxes.ClaimWrite{To: mailboxes.ClaimDeleting", "\tif st.gone(ev) || ev.Fact == providers.FactNone {\n\t\tif err := imp.Transit(st.ctx, st.box, c, mailboxes.ClaimWrite{To: mailboxes.ClaimDeleting"},
	}},
	{"refusal-deletes", "F1: a refusal ends a stale import through Rejection (deleting)", []simEdit{
		{"effects.go", "if w.c != nil && w.c.Acquired == mailboxes.AcquiredStale && w.c.State == mailboxes.ClaimImporting {", "if false {"},
	}},
	{"person-delete-ignored", "choice 11: the person's delete not held", []simEdit{
		{"units.go", "if c != nil && c.Deleted {", "if false && c != nil && c.Deleted {"},
		{"effects.go", "\tif c.Deleted {\n\t\tif err := st.finishPersons(c); err != nil {", "\tif false && c.Deleted {\n\t\tif err := st.finishPersons(c); err != nil {"},
		{"../mailboxes/providers.go", "\tif c.Deleted {\n\t\treturn ErrTransition // the person's deletion holds until the claim expires\n\t}\n", ""},
		{"../mailboxes/provider_service.go", "\t\tif c.Deleted {\n", "\t\tif false && c.Deleted {\n"},
	}},
	{"person-half-done-passes", "F8: a unit passes a person's delete left half done", []simEdit{
		{"units.go", "err := st.finishPersons(c)\n\t\t\tif err != nil {\n\t\t\t\tres.done, res.waiting = false, true\n\t\t\t}\n\t\t\tmark(i, err == nil)", "_ = st.finishPersons(c)\n\t\t\tmark(i, true)"},
	}},
	{"wait-is-done", "G3: a unit waiting on a younger claim counted done", []simEdit{
		{"units.go", "if errors.Is(err, errWait) {\n\t\t\tif !w.settleOnly {\n\t\t\t\tres.done, res.waiting = false, true", "if errors.Is(err, errWait) {\n\t\t\tif !w.settleOnly {\n\t\t\t\tres.waiting = true"},
	}},
	{"open-effect-done", "G3: a unit with an effect not terminal counted done", []simEdit{
		{"units.go", "\t\tif !w.terminal && !w.settleOnly {\n\t\t\tres.done = false\n\t\t}\n\t\t// A refusal for the folder's own place", "\t\t// A refusal for the folder's own place"},
	}},
	{"backfill-skips-unfinished", "F2: Gmail's backfill passes over claims not stored", []simEdit{
		{"gmail.go", "if c != nil && c.State == mailboxes.ClaimStored || closed && !claimHeld(c) || tooLarge(c) || !resync && excludedAs(c, mailboxes.ExcludedTooComplex) {\n\t\t\t\t\treturn nil\n\t\t\t\t}\n\t\t\t\treturn &work{o: ch.Occurrence, op: opImport, adm: importAdmission(admitInfo{listed: true, gmailBackfill: !resync}", "if c != nil {\n\t\t\t\t\treturn nil\n\t\t\t\t}\n\t\t\t\treturn &work{o: ch.Occurrence, op: opImport, adm: importAdmission(admitInfo{listed: true, gmailBackfill: !resync}"},
	}},
	{"imap-live-as-history", "Bootstrap: IMAP UIDs above the baseline admitted by date", []simEdit{
		{"imap.go", "adm := importAdmission(admitInfo{live: !listed && ch.Occurrence.UID >= fe.c.BaselineUIDNext, listed: listed || ch.Occurrence.UID < fe.c.BaselineUIDNext,", "adm := importAdmission(admitInfo{live: false, listed: true,"},
	}},
	{"window-too-wide", "admission: history_days ignored", []simEdit{
		{"effects.go", "from := st.box.ConnectedAt.AddDate(0, 0, -st.box.HistoryDays).Add(-ConnectMargin)", "from := st.box.ConnectedAt.AddDate(0, 0, -st.box.HistoryDays-60).Add(-ConnectMargin)"},
	}},
	{"reconcile-checks-nothing", "G4: a reconciliation passes every stored claim", []simEdit{
		{"reconcile.go", "case c.State == mailboxes.ClaimStored && c.ReconciledIn == nonce:", "case c.State == mailboxes.ClaimStored:"},
	}},
	{"reconcile-ends-early", "G4: a reconciliation cleared before its last claim", []simEdit{
		{"reconcile.go", "walked := !stopped && len(page) < ReconcilePage", "walked := true"},
	}},
	{"imap-absence-no-evidence", "evidence: an IMAP UID absent from a completed search ignored", []simEdit{
		{"effects.go", "return ev.Proof == providers.ProofAbsent || ev.Proof == providers.ProofGreaterValidity || ev.Proof == providers.ProofNonexistent", "return ev.Proof == providers.ProofGreaterValidity || ev.Proof == providers.ProofNonexistent"},
	}},
	{"gmail-label-no-evidence", "evidence: Gmail's excluded labels ignored", []simEdit{
		{"effects.go", "return ev.Class == providers.ClassExcluded\n\t\tcase contracts.MailboxOutlook:", "return false\n\t\tcase contracts.MailboxOutlook:"},
	}},
	{"away-cleans-other-copy", "F7: the away pass deletes an entry naming another copy", []simEdit{
		{"effects.go", "if ent == nil || a == nil || a.Message != w.c.Message {", "if ent == nil || a == nil {"},
	}},
	{"handoff-without-round", "L1/O1: a handoff on live without a completed round", []simEdit{
		{"effects.go", "return fe.c != nil && fe.c.Complete(folder), nil", "return fe.c != nil || fe == nil || true, nil"},
	}},
	{"excluded-place-waits", "a fetched message in an excluded place waits for ever", []simEdit{
		{"effects.go", "switch class {\n\tcase providers.ClassExcluded:", "switch class {\n\tcase providers.ClassNotRead:"},
	}},
	{"gmail-relabel-unchecked", "Gmail: a held message relabelled into spam not checked", []simEdit{
		{"gmail.go", "if removedOrOut || ch.Class != providers.ClassIncluded {", "if ch.Kind == providers.ChangeRemoved {"},
	}},
	{"due-deleted-first", "F15: the due entry deleted though its replacement was not written", []simEdit{
		{"poll.go", "if dueWritten && DuePartition(next) != q.due.Partition {", "if (dueWritten || !dueWritten) && DuePartition(next) != q.due.Partition {"},
	}},
	{"stale-deleting-unfinished", "H2: a stale deleting claim taken over and not finished", []simEdit{
		{"effects.go", "if err := imp.Finish(st.ctx, st.box, c); err != nil {\n\t\t\t\treturn err\n\t\t\t}\n\t\t\tif w.op != opImport {", "if w.op != opImport {"},
	}},
	{"r1-wrong-epoch", "R1: an old epoch's copy goes on another epoch's finished enumeration", []simEdit{
		{"effects.go", "if observed != 0 && fe.c != nil && fe.c.UIDValidity == observed && fe.c.Reset && fe.c.BackfillDone && fe.c.PassedOver.IsZero() {", "if fe.c != nil && fe.c.UIDValidity > c.Occurrence.UIDValidity && fe.c.Reset && fe.c.BackfillDone && fe.c.PassedOver.IsZero() {"},
	}},
	{"s2-kept-link-refuses", "S2: a link kept from before the unit began refuses, or passes over additions", []simEdit{
		{"reconcile.go", "if missing == \"\" && (class == providers.ClassIncluded || oldest.IsZero() || !oldest.Before(since)) {", "if missing == \"\" && (class == providers.ClassIncluded || oldest.IsZero() || true) {"},
	}},
	{"s2-removal-on-kept-links", "S2: a published copy's watcher handed off on links kept from other steps", []simEdit{
		{"reconcile.go", "return st.ancestry(w, folder, since, true)", "return st.ancestry(w, folder, time.Time{}, false)"},
	}},
	{"r4-walk-takes-the-step", "R4: the walk of the claims reads until the deadline", []simEdit{
		{"counts.go", "ctx, cancel := withDeadline(st.ctx, st.e.clock, st.e.now().Add(TallyShare))", "ctx, cancel := context.WithCancel(st.ctx)"},
		{"counts.go", "|| st.ctx.left() < StepCutoff+TallyShare {", "{"},
		{"counts.go", "\tTallyPages = 20\n", "\tTallyPages = 2000\n"},
	}},
	{"s3-walk-read-holds-the-step", "S3: a walk's read that waits or fails holds the step, step after step", []simEdit{
		{"counts.go", "ctx, cancel := withDeadline(st.ctx, st.e.clock, st.e.now().Add(TallyShare))", "ctx, cancel := context.WithCancel(st.ctx)"},
		{"counts.go", "resting && st.e.now().Sub(rest) < PollEvery", "resting && st.e.now().Sub(rest) < 0"},
	}},
	{"s1-judged-when-decided", "S1: an old epoch judged by the time of the decision, not when its enumeration began", []simEdit{
		{"effects.go", "c.Date.After(fe.c.EnumBegan.Add(-clockSkew))", "c.Date.After(st.e.now())"},
	}},
	{"s4-stored-keeps-refusal", "S4: a claim stored keeps its refusal's reason", []simEdit{
		{"../../inbox/deliver.go", "\tif s.State == SeenStored && s.Provider != nil {\n\t\ts.Provider.Refused = \"\"\n\t}\n", ""},
	}},
	{"pace-overruns", "a call started that does not fit the step at its pace", []simEdit{
		{"step.go", "if st.alive() != nil || st.ctx.left()-st.cutoff() < per {", "if st.alive() != nil || st.ctx.left() < st.cutoff()+0*per {"},
	}},
	{"stored-without-copy", "a takeover marks stored a claim whose copy is not there", []simEdit{
		{"../mailboxes/provider_service.go", "history, err := s.reader.History(ctx, b.Box, c.Message)\n\tif errors.Is(err, contracts.ErrNotFound) {\n\t\treturn false, nil\n\t}", "history, err := s.reader.History(ctx, b.Box, c.Message)\n\tif errors.Is(err, contracts.ErrNotFound) {\n\t\terr = nil\n\t}"},
	}},
	{"cut-ends-poll", "a step cut by time ends its poll", []simEdit{
		{"units.go", "return (more || st.cut.Load()) && st.syncOK, nil", "return more && st.syncOK, nil"},
	}},
	{"r6-takeover-drops-reason", "R6: a takeover clears the content reason", []simEdit{
		{"../mailboxes/provider_service.go", "c.Replaced, c.Refused = replaced, reason", "c.Replaced, c.Refused = replaced, reason[:0]"},
	}},
	{"r8-restart-owes-nothing", "R8: a round restarted or behind sync owes no reconciliation", []simEdit{
		{"graph.go", "if err == nil && (again || behind) && !fe.c.RoundOwed {", "if false && err == nil && (again || behind) && !fe.c.RoundOwed {"},
	}},
	{"deleting-not-finished", "the order: a deletion committed and its copy left", []simEdit{
		{"effects.go", "\t\tif err := imp.FinishIn(st.ctx, st.box, c, checked, reconciled); err != nil {\n\t\t\tst.e.oweFinish(st.id(), w.o)\n\t\t\treturn err\n\t\t}\n\t\tst.e.count(\"deleted\")", "\t\t_, _ = checked, reconciled\n\t\tst.e.count(\"deleted\")"},
	}},
	{"repair-no-pass", "R12.1: a repair walk longer than a pass makes none of the passes that fall due", []simEdit{
		{"repair.go", "if e.now().Sub(passed) >= passEvery {", "if false && e.now().Sub(passed) >= passEvery {"},
	}},
	{"repair-pass-only-deep", "R12.1: a repair walk makes its passes only to go on with a deep pass, not for what falls due", []simEdit{
		{"repair.go", "if e.now().Sub(passed) >= passEvery {", "if e.deepPending() && e.now().Sub(passed) >= passEvery {"},
	}},
	{"r13-gone-rows-stay", "R13.1: a folder without a cursor that discovery no longer lists keeps its row", []simEdit{
		{"folders.go", "if l.Complete || len(s.Folders) >= providers.MaxFolders {", "if false && (l.Complete || len(s.Folders) >= providers.MaxFolders) {"},
	}},
	{"r14-blank-written-again", "R14.2: a Graph folder already blank is written again, so a reset of every folder cut by time begins again", []simEdit{
		{"units.go", "if fe.c.Delta == \"\" && fe.c.Backfill == \"\" && fe.c.Unit == nil && fe.c.LiveUnit == nil {", "if false && fe.c.Delta == \"\" && fe.c.Backfill == \"\" && fe.c.Unit == nil && fe.c.LiveUnit == nil {"},
	}},
	{"r14-no-writes-reserve", "R14.2's twin: a step keeps StepCutoff for its end writes, whatever they need at its pace", []simEdit{
		{"step.go", "return max(StepCutoff, time.Duration(st.reserve.Load()))", "return StepCutoff + 0*time.Duration(st.reserve.Load())"},
	}},
	{"r15-reserve-on-reads", "R15.1: the end writes' reserve measured on the sync entry's read, not on writes", []simEdit{
		{"engine.go", "func (e *Engine) wrote(began time.Time) { e.writePace.Store(int64(e.now().Sub(began))) }", "func (e *Engine) wrote(began time.Time) { _ = began }"},
		{"step.go", "\tent, err := st.e.cfg.Entries.GetEntry(st.ctx, st.partition(), mailboxes.KeySync)\n", "\tbegan := st.e.now()\n\tent, err := st.e.cfg.Entries.GetEntry(st.ctx, st.partition(), mailboxes.KeySync)\n\tst.e.writePace.Store(int64(st.e.now().Sub(began)))\n"},
	}},
	{"r15-open-every-claim", "R15.2: an IMAP reconciliation opens every claim of a page before its Evidence", []simEdit{
		{"reconcile.go", "func (st *step) openFits(began time.Time, n int) bool {\n\tif n == 0 {", "func (st *step) openFits(began time.Time, n int) bool {\n\tif true || n == 0 {"},
	}},
	{"r15-kept-first-needs-page", "R15.3: a pending unit goes first only while its page is kept", []simEdit{
		{"graph.go", "\tfor _, f := range st.cursored() {\n\t\tfe, err := st.readFold(f.Folder)\n\t\tif err != nil {\n\t\t\treturn false, false, err\n\t\t}\n\t\tif fe.c == nil || fe.c.Role == roleGone {", "\tfor _, f := range st.cursored() {\n\t\tif _, kept := st.e.keptPageOf(st.id() + \"\\x00\" + f.Folder); !kept {\n\t\t\tcontinue\n\t\t}\n\t\tfe, err := st.readFold(f.Folder)\n\t\tif err != nil {\n\t\t\treturn false, false, err\n\t\t}\n\t\tif fe.c == nil || fe.c.Role == roleGone {"},
	}},
	{"r16-paid-without-time", "R16.1: payDebts answers paid although the step had no time left to clear a debt", []simEdit{
		{"graph.go", "\t\t\tst.cut.Store(true)\n\t\t\treturn false, nil\n\t\t}\n\t\tfe.c.ResetIn = \"\"", "\t\t\tst.cut.Store(true)\n\t\t\treturn true, nil\n\t\t}\n\t\tfe.c.ResetIn = \"\""},
	}},
	{"r16-pays-names-only", "R16.1: a reconciliation pays only the debts and marks that name it, not those older than it", []simEdit{
		{"graph.go", "return running != \"\" && name == running || st.covers(running, began, owed)", "return running != \"\" && name == running || false && st.covers(running, began, owed)"},
	}},
	{"r14-imap-slice-wraps", "R14.1: IMAP's live slice is added before it is bounded, and wraps near the top of the UIDs", []simEdit{
		{"../../providers/imap/source.go", "if slice := uint32(r.Limit); last-first >= slice {", "if slice := uint32(r.Limit); first+slice-1 < last {"},
	}},
}

// simFindings parses a long run's findings: by seed and kind, the rules.
func simFindings(out string) (map[string]map[string]bool, int) {
	got := map[string]map[string]bool{}
	runs := 0
	for _, l := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(l, "SIM seed="):
			runs++
		case strings.HasPrefix(l, "SIM   finding "):
			f := strings.Fields(l)
			if len(f) < 7 {
				continue
			}
			k := f[2] + " " + f[3]
			if got[k] == nil {
				got[k] = map[string]bool{}
			}
			got[k][f[5]] = true
		}
	}
	return got, runs
}

func TestSimMutants(t *testing.T) {
	which := os.Getenv("PROVIDERSYNC_SIM_MUTANTS")
	if which == "" {
		t.Skip("PROVIDERSYNC_SIM_MUTANTS (all, or names) runs the proof")
	}
	if os.Getenv("PROVIDERSYNC_SIM_SEEDS") == "" {
		t.Fatal("PROVIDERSYNC_SIM_SEEDS sets each mutant's long run")
	}
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	build := func(name string, overlay map[string]string) string {
		bin := filepath.Join(tmp, name+".test")
		args := []string{"test", "-c", "-o", bin}
		if overlay != nil {
			ov := filepath.Join(tmp, name+".json")
			b, _ := json.Marshal(map[string]any{"Replace": overlay})
			if err := os.WriteFile(ov, b, 0o600); err != nil {
				t.Fatal(err)
			}
			args = append(args, "-overlay", ov)
		}
		cmd := exec.Command("go", append(args, ".")...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%s does not build: %v\n%s", name, err, out)
			return ""
		}
		return bin
	}
	exe := func(bin string, from, n int) string {
		cmd := exec.Command(bin, "-test.run=^TestSimLong$", "-test.timeout=0")
		cmd.Env = append(os.Environ(), fmt.Sprintf("PROVIDERSYNC_SIM_FROM=%d", from), fmt.Sprintf("PROVIDERSYNC_SIM_SEEDS=%d", n))
		out, _ := cmd.CombinedOutput()
		return string(out)
	}
	total := envInt("PROVIDERSYNC_SIM_SEEDS", 0)
	from := envInt("PROVIDERSYNC_SIM_FROM", 1)
	// A mutant runs its seeds a chunk at a time and stops at the first
	// chunk where it breaks a rule the engine does not (the orchestrator's
	// ruling: each mutant stopped at its first finding).
	chunk := envInt("PROVIDERSYNC_SIM_CHUNK", total)
	run := func(name string, overlay map[string]string, stop func(string) bool) string {
		bin := build(name, overlay)
		if bin == "" {
			return ""
		}
		var all strings.Builder
		for at := from; at < from+total; at += chunk {
			out := exe(bin, at, min(chunk, from+total-at))
			all.WriteString(out)
			if stop != nil && stop(out) {
				break
			}
		}
		return all.String()
	}
	base, runs := simFindings(run("engine", nil, nil))
	fmt.Printf("MUTANT engine runs=%d failing=%d\n", runs, len(base))
	for _, m := range simMutants {
		if which != "all" && !slices.Contains(strings.Split(which, ","), m.name) {
			continue
		}
		sources := map[string]string{}
		ok := true
		for _, e := range m.edits {
			path := filepath.Join(dir, e.file)
			src, seen := sources[path]
			if !seen {
				b, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				src = string(b)
			}
			if n := strings.Count(src, e.old); n != 1 {
				t.Errorf("mutant %s: %q appears %d times in %s (stale mutant)", m.name, e.old, n, e.file)
				ok = false
				break
			}
			sources[path] = strings.Replace(src, e.old, e.new, 1)
		}
		if !ok {
			continue
		}
		overlay := map[string]string{}
		for _, path := range slices.Sorted(maps.Keys(sources)) {
			out := filepath.Join(tmp, m.name+"-"+strings.ReplaceAll(filepath.Clean(path), "/", "_"))
			if err := os.WriteFile(out, []byte(sources[path]), 0o600); err != nil {
				t.Fatal(err)
			}
			overlay[filepath.Clean(path)] = out
		}
		novelIn := func(out string) bool {
			got, _ := simFindings(out)
			for k, rs := range got {
				for r := range rs {
					if !base[k][r] {
						return true
					}
				}
			}
			return false
		}
		got, n := simFindings(run(m.name, overlay, novelIn))
		var found []string
		rules := map[string]int{}
		for k, rs := range got {
			novel := false
			for r := range rs {
				if !base[k][r] {
					novel = true
					rules[r]++
				}
			}
			if novel {
				found = append(found, k)
			}
		}
		slices.Sort(found)
		var rl []string
		for _, r := range slices.Sorted(maps.Keys(rules)) {
			rl = append(rl, fmt.Sprintf("%s=%d", r, rules[r]))
		}
		fmt.Printf("MUTANT %s found=%d/%d rules=[%s] family=%q seeds=%v\n", m.name, len(found), n, strings.Join(rl, ","), m.family, found[:min(len(found), 6)])
	}
}
