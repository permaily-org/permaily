package providersync_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/envelope"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/store"
)

// The oracle (docs/testing.md, "The simulation"). It is derived from ADR
// 0042 alone: what it knows of the engine is what the store holds (claims
// and copies, read through the mailboxes service as the person's pages
// read them) and what the provider told the engine; never the engine's
// variables.
//
// At every instant (each turn of the controller, after the one call that
// ran):
//   - copy-removed: a copy is removed only by the person, at the mailbox's
//     end, or after a deletion committed (its claim written deleting) at a
//     version whose window (from the claim's previous write, the checking
//     one for Gmail and Graph) saw the provider's own truth say that very
//     occurrence gone, or (Gmail, Graph) in an excluded place ("Deletions",
//     "Effect boundaries");
//   - deleting-unchecked: Gmail's and Graph's deletions commit only at the
//     version of a checking write, or of a takeover's importing one (G2);
//   - person-holds: a copy the person deleted never comes back while its
//     claim lives (choice 11), the late item of choice 41 named;
//   - held-twice: no occurrence has two copies;
//   - terminal-readable: no copy is readable under a claim gone or excluded;
//   - refusal-back: a claim stored never counts a refusal again, by any
//     later write (the fifth review of #310, S4).
//
// After the faults stop and the life settles: what the person holds is
// exactly what the provider holds within the admission rules (the record's
// gaps named and counted), nothing is owed, the schedule and its due entry
// are there, the counts agree, and a quiet poll writes nothing.

type simClaimView struct {
	key     string
	occ     string
	state   mailboxes.ClaimState
	deleted bool
	message string
	version uint64
	// prevSeq is the sequence of the write before the last one; lastSeq the
	// last one's; prevState the state that write replaced.
	lastSeq, prevSeq uint64
	prevState        mailboxes.ClaimState
	// justified: its deleting write was justified by the window.
	justified bool
	// refused: a content reason (too large, too complex) one of its writes
	// committed, which no write but a stored copy may take away (R6).
	refused string
	// stored: a write of it marked a copy stored since it was last
	// importing; a refusal it took away never comes back (S4).
	stored bool
	// importing counts its importing writes: the claim's first and each
	// take-over (X10, probeImports).
	importing int
}

type simItemView struct {
	msg     string
	occ     string
	visible bool
	putAt   time.Time
}

// simFinding is one breach of the record.
type simFinding struct {
	Rule   string
	Grade  string
	At     time.Time
	Detail string
}

func (f simFinding) String() string {
	return fmt.Sprintf("%s [%s] at %s: %s", f.Rule, f.Grade, f.At.UTC().Format("01-02 15:04:05"), f.Detail)
}

type simOracle struct {
	// retentionBefore: the retention in force before each change of it
	// (retentionDecided).
	retentionBefore []simRetention
	// walkDeadline: by when the claims' walk owes each claim left with no
	// copy its end (walkOwedUntil).
	walkDeadline map[string]time.Time
	// dry: a judgement wouldSettle makes and forgets, not logged.
	dry bool
	// writes counts the writes of claims and copies seen.
	writes int
	// included and flips: each folder's class as last written, and its
	// changes; folderStep is the world's last change of folders.
	included   map[string]bool
	flips      []simFlip
	folderStep time.Time
	// epochBase: each IMAP folder epoch's ("name/uidvalidity") baseline.
	epochBase map[string]uint32
	r         *simRun
	mb        *mailboxes.Service
	box       *mailboxes.ProviderBox
	seq       uint64

	claims map[string]*simClaimView
	byOcc  map[string]*simClaimView
	// heldN are the messages a copy of was ever held.
	heldN map[int]bool
	items map[string]*simItemView

	findings []simFinding
	seen     map[string]bool
	gaps     map[string]int
	// personErrs are the person's actions that failed, by kind.
	personErrs map[string]int
	ctx        context.Context
	// recording keeps the calls observed, for the quiet stretch.
	recording bool
	recorded  []simOp
}

func newSimOracle(r *simRun) *simOracle {
	return &simOracle{r: r, claims: map[string]*simClaimView{}, byOcc: map[string]*simClaimView{}, heldN: map[int]bool{}, items: map[string]*simItemView{}, seen: map[string]bool{}, gaps: map[string]int{}, personErrs: map[string]int{}}
}

func (o *simOracle) fail(rule, grade, format string, args ...any) {
	d := fmt.Sprintf(format, args...)
	if o.seen[rule+d] {
		return
	}
	o.seen[rule+d] = true
	o.findings = append(o.findings, simFinding{Rule: rule, Grade: grade, At: time.Now(), Detail: d})
	if !o.dry {
		o.r.logf("ORACLE %s: %s", rule, d)
	}
}

func (o *simOracle) gap(name string) { o.gaps[name]++ }

// stop says the run can end: a finding of a copy lost ends it early.
func (o *simOracle) stop() bool {
	for _, f := range o.findings {
		if f.Grade == "P1" {
			return true
		}
	}
	return false
}

func (o *simOracle) personResult(what string, err error) {
	o.personErrs[what+": "+err.Error()]++
}

// readBox opens the mailbox as the oracle's own service does, once.
func (o *simOracle) readBox() *mailboxes.ProviderBox {
	if o.box != nil {
		return o.box
	}
	if o.mb == nil {
		o.mb = o.r.service(nil)
		o.ctx = context.Background()
	}
	b, err := o.mb.Importer().OpenProvider(o.ctx, o.r.mailbox)
	if err != nil {
		return nil
	}
	o.box = &b
	return o.box
}

// afterWorld logs the provider's statuses after a change of the world.
func (o *simOracle) afterWorld() {
	if !o.r.ended {
		o.box = nil
	}
	o.seq++
	o.r.prov.seqNow.Store(o.seq)
	o.r.prov.refresh(o.seq)
}

// observe takes the store calls since the last turn, in order.
func (o *simOracle) observe() {
	ops := o.r.st.takeLog()
	if o.recording {
		o.recorded = append(o.recorded, ops...)
	}
	if o.r.mailbox == "" {
		return
	}
	part := inbox.Partition(o.r.mailbox)
	for _, op := range ops {
		o.seq++
		o.r.prov.seqNow.Store(o.seq)
		if op.partition != part {
			continue
		}
		if op.step != store.StepRead && (strings.HasPrefix(op.key, mailboxes.KeyProviderSeen) || strings.HasPrefix(op.key, "msg#")) {
			o.writes++
		}
		switch {
		case op.step == store.StepEntry && strings.HasPrefix(op.key, mailboxes.KeyProviderSeen):
			o.claimWritten(op)
		case op.step == store.StepEntry && strings.HasPrefix(op.key, mailboxes.KeyFold) && op.err == nil:
			o.foldWritten(op)
		case op.step == store.StepEntry && op.key == mailboxes.KeySync:
			o.syncWritten(op)
		case op.step == store.StepItem && strings.HasPrefix(op.key, "msg#"):
			o.itemPut(op)
		case op.step == store.StepDeleteItem && strings.HasPrefix(op.key, "msg#"):
			o.itemDeleted(op)
		}
	}
}

// claimByKey reads a claim by its key: the listing maps keys to
// occurrences, read again when a key is new.
func (o *simOracle) claimByKey(key string) *mailboxes.ProviderClaim {
	b := o.readBox()
	if b == nil {
		return nil
	}
	if v := o.claims[key]; v != nil {
		oc := o.r.prov.occOf(v.occ)
		if oc != nil {
			c, err := o.mb.Importer().Read(o.ctx, *b, oc.o)
			if err == nil {
				return c
			}
		}
	}
	for _, c := range o.allClaims() {
		if c.Key == key {
			cc := c
			return &cc
		}
	}
	return nil
}

func (o *simOracle) allClaims() []mailboxes.ProviderClaim {
	b := o.readBox()
	if b == nil {
		return nil
	}
	var out []mailboxes.ProviderClaim
	after := ""
	for {
		page, err := o.mb.Importer().List(o.ctx, *b, "", after, 100)
		if err != nil {
			return out
		}
		out = append(out, page...)
		if len(page) < 100 {
			return out
		}
		after = page[len(page)-1].Key
	}
}

func (o *simOracle) claimWritten(op simOp) {
	c := o.claimByKey(op.key)
	if c == nil {
		return
	}
	v := o.claims[op.key]
	if v == nil {
		v = &simClaimView{key: op.key, occ: simOccKey(c.Occurrence)}
		o.claims[op.key] = v
		o.byOcc[v.occ] = v
	}
	if c.Version == v.version {
		return
	}
	if c.Version < v.version {
		// The entry made again after it expired: a new claim, owing
		// nothing of the old one's refusal.
		v.refused, v.stored = "", false
	}
	v.prevSeq, v.lastSeq, v.prevState = v.lastSeq, o.seq, v.state
	v.state, v.deleted, v.message, v.version = c.State, c.Deleted, c.Message, c.Version
	n := c.Counts()
	switch {
	case c.State == mailboxes.ClaimImporting:
		v.stored = false
		v.importing++
	case c.State == mailboxes.ClaimStored:
		v.stored = true
		// A claim turning stored holds its copy: its item is there at that
		// moment, or the engine marked a copy it does not have.
		if v.prevState == mailboxes.ClaimImporting && !c.Deleted && c.Message != "" && time.Now().Before(c.ExpiresAt) {
			if o.itemThere(c.Message) {
				if oc := o.r.prov.occOf(v.occ); oc != nil {
					o.heldN[oc.n] = true
				}
			} else {
				o.fail("stored-without-copy", "P1", "%s's claim was written stored with no copy (%s)", o.name(v.occ), op.actor)
			}
		}
	case v.stored && n.TooLarge+n.TooComplex > 0:
		// The fifth review of #310, S4: a claim stored loses its reason,
		// whichever path stored it, and no later deleting or gone brings
		// it back.
		o.fail("refusal-back", "P3", "%s's claim was stored and counts a refusal again (%s)", o.name(v.occ), c.State)
	}
	switch {
	case n.TooLarge > 0:
		v.refused = mailboxes.ExcludedTooLarge
	case n.TooComplex > 0:
		v.refused = mailboxes.ExcludedTooComplex
	case c.State == mailboxes.ClaimStored:
		v.refused = ""
	}
	if o.r.sched.keep {
		o.r.sched.record = append(o.r.sched.record, fmt.Sprintf("  claim of %s by %s: %s%s (deleted %v, kept %v, acquired %s, date %s)", o.name(v.occ), op.actor, c.State, strings.TrimSuffix(" "+c.ExcludedWhy+c.Refused, " "), c.Deleted, c.Kept, c.Acquired, c.Date.UTC().Format(time.RFC3339)))
	}
	if c.Message != "" {
		if it := o.items[c.Message]; it == nil {
			o.items[c.Message] = &simItemView{msg: c.Message, occ: v.occ}
		}
	}
	if v.deleted {
		return
	}
	switch v.state {
	case mailboxes.ClaimDeleting:
		v.justified = false
		kind := o.r.script.Kind
		if kind != contracts.MailboxIMAP && v.prevState != mailboxes.ClaimChecking && v.prevState != mailboxes.ClaimImporting && v.prevState != mailboxes.ClaimDeleting {
			o.fail("deleting-unchecked", "P1", "%s claim of %s written deleting from %s, not after a checking write", kind, o.name(v.occ), v.prevState)
			return
		}
		if v.prevState == mailboxes.ClaimDeleting {
			v.justified = true
			return
		}
		if o.evidenceSince(v.occ, v.prevSeq) {
			if it := o.items[v.message]; it != nil && it.visible && o.itemThere(v.message) && !o.r.prov.askedSince(v.occ, v.prevSeq) {
				// Gone in truth, but the engine read nothing about it
				// since its checking write, over a copy the person could
				// read: what it decided on was not fresh evidence (the
				// seventh review's audit, b). Staged parts alone go as
				// any stopped writer's do.
				o.fail("deleting-unasked", "P1", "the claim of %s committed deleting with no answer about it read since its %s write (%s)", o.name(v.occ), v.prevState, o.history(v.occ))
				return
			}
			v.justified = true
			o.checkNewEpochFirst(v)
			return
		}
		if it := o.items[v.message]; it != nil && it.visible && o.itemThere(v.message) {
			o.fail("deleting-without-evidence", "P1", "the claim of %s committed deleting over a readable copy, but the provider's truth never said it was gone or excluded since its %s write (%s)", o.name(v.occ), v.prevState, o.history(v.occ))
			return
		}
		// Nothing the person can read: what a stopped writer staged is
		// removed (the review of #310, F1).
		v.justified = true
		o.gap("deleting_staged_only")
	case mailboxes.ClaimGone, mailboxes.ClaimExcluded:
		if it := o.items[v.message]; it != nil && it.visible && o.itemThere(v.message) {
			o.fail("terminal-readable", "P2", "the claim of %s is %s while its copy is readable", o.name(v.occ), v.state)
		}
	}
}

// checkNewEpochFirst: an old IMAP epoch's copy goes only once the new
// epoch holds the message's copy, or the message is gone (ADR 0042, G2:
// "a message still there is copied again before its old copy goes").
func (o *simOracle) checkNewEpochFirst(v *simClaimView) {
	oc := o.r.prov.occOf(v.occ)
	if oc == nil || oc.status != stGoneEpoch || o.refusedByDate(oc.date) {
		return
	}
	if it := o.items[v.message]; it == nil || !it.visible || !o.itemThere(v.message) {
		// No readable copy goes: a stale import's staged parts.
		return
	}
	next := o.r.prov.successor(oc)
	if next == nil {
		return
	}
	if base, ok := o.epochBase[fmt.Sprintf("%s/%d", next.o.Folder, next.o.UIDValidity)]; ok && base > 0 && next.o.UID >= base {
		// The message came back into the folder after the new epoch's
		// baseline: a live addition of the new epoch, which its
		// enumeration never lists and G2's order does not cover (nothing
		// ties the two occurrences without comparing content); the end's
		// "missed" holds it to its copy. Counted apart.
		o.gap("g2_entered_after_baseline")
		return
	}
	// Stored, or checked over its stored copy at this moment.
	if nv := o.byOcc[next.key]; nv != nil && !nv.deleted && (nv.state == mailboxes.ClaimStored || nv.state == mailboxes.ClaimChecking) {
		return
	}
	o.fail("old-epoch-first", "P1", "the old epoch's copy of %s committed deleting while the message is still there and its new epoch holds no copy", o.name(v.occ))
}

// evidenceSince says whether the provider's truth said occ gone, or in a
// place that is evidence of leaving, at some moment from seq on.
func (o *simOracle) evidenceSince(occ string, seq uint64) bool {
	oc := o.r.prov.occOf(occ)
	if oc == nil {
		return false
	}
	ok := func(s simStatus) bool {
		switch s {
		case stGoneEpoch:
			// G2: an old epoch's copy goes only when the new epoch's
			// enumeration admits the message by its date, judged with the
			// retention the deciding step read (retentionDecided).
			return !o.refusedByDateWith(oc.date, o.retentionDecided())
		case stExcluded:
			return o.r.script.Kind != contracts.MailboxIMAP
		}
		return s == stGone
	}
	var at simStatus
	for _, s := range oc.statusLog {
		if s.seq <= seq {
			at = s.st
			continue
		}
		if ok(s.st) {
			return true
		}
	}
	return ok(at)
}

func (o *simOracle) itemThere(msg string) bool {
	_, err := o.r.st.Item(context.Background(), o.r.mailbox, msg)
	return err == nil
}

func (o *simOracle) itemPut(op simOp) {
	msg := strings.TrimPrefix(op.key, "msg#")
	if op.err != nil && !errors.Is(op.err, errSimLost) {
		return
	}
	if !o.itemThere(msg) {
		return
	}
	it := o.items[msg]
	if it == nil {
		// The claim naming it is read now (an import writes its claim first).
		for _, c := range o.allClaims() {
			if c.Message == msg {
				it = &simItemView{msg: msg, occ: simOccKey(c.Occurrence)}
				o.items[msg] = it
			}
		}
		if it == nil {
			if o.ended() {
				// A step admitted before the terminal commit writes in the
				// old partition until its deadline (O3); the sweep's last
				// pass removes it (checkEnded).
				o.gap("o3_terminal_window")
				return
			}
			o.fail("orphan-copy", "P2", "a copy no claim names was written (%s)", op.actor)
			return
		}
	}
	it.visible, it.putAt = true, time.Now()
	if oc := o.r.prov.occOf(it.occ); oc != nil {
		o.heldN[oc.n] = true
	}
	if v := o.byOcc[it.occ]; v != nil {
		if v.deleted {
			o.gap("choice41_late_item")
		}
	}
	for _, other := range o.items {
		if other != it && other.occ == it.occ && other.visible && o.itemThere(other.msg) {
			o.fail("held-twice", "P2", "%s has two copies", o.name(it.occ))
		}
	}
}

func (o *simOracle) itemDeleted(op simOp) {
	msg := strings.TrimPrefix(op.key, "msg#")
	it := o.items[msg]
	if it == nil || !it.visible {
		return
	}
	if op.err != nil && !errors.Is(op.err, errSimLost) {
		return
	}
	if o.itemThere(msg) {
		return
	}
	it.visible = false
	v := o.byOcc[it.occ]
	switch {
	case op.actor == "P":
		return
	case o.r.ended || o.ended():
		return
	case v != nil && v.deleted:
		return
	case v != nil && (v.state == mailboxes.ClaimDeleting || v.state == mailboxes.ClaimGone) && v.justified:
		return
	case v != nil && v.message != msg:
		// Another copy of the occurrence: the claim names a newer one.
		return
	}
	state := "no claim"
	if v != nil {
		state = string(v.state)
	}
	o.fail("copy-removed", "P1", "the copy of %s was removed (by %s, claim %s) without evidence (%s)", o.name(it.occ), op.actor, state, o.history(it.occ))
}

// name describes an occurrence for a report.
func (o *simOracle) name(occ string) string {
	oc := o.r.prov.occOf(occ)
	if oc == nil {
		return occ
	}
	return fmt.Sprintf("message %d (%s)", oc.n, occ)
}

func (o *simOracle) history(occ string) string {
	oc := o.r.prov.occOf(occ)
	if oc == nil {
		return "unknown"
	}
	var b strings.Builder
	for i, s := range oc.statusLog {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "%s@%d", s.st, s.seq)
	}
	return b.String()
}

// ---- after the life settles ----

// simExpect is what the record makes of one occurrence at the end.
type simExpect int

const (
	expMust simExpect = iota + 1
	expMustNot
	expEither
)

// ended says the mailbox's record has ended (disconnected): its copies go
// with its partition.
func (o *simOracle) ended() bool {
	if o.mb == nil {
		o.readBox()
	}
	_, err := o.mb.Importer().OpenProvider(context.Background(), o.r.mailbox)
	if errors.Is(err, mailboxes.ErrProviderEnded) || errors.Is(err, contracts.ErrNotFound) || errors.Is(err, store.ErrNotFound) {
		o.r.ended = true
	}
	return o.r.ended
}

// settled checks the end state.
func (o *simOracle) settled() {
	o.ended()
	if !o.r.ended {
		// The settings may have changed since the box was first read (the
		// person's retention).
		o.box = nil
	}
	b := o.readBox()
	if b == nil {
		if !o.r.ended {
			o.fail("mailbox-unreadable", "P2", "the mailbox does not open")
		}
		o.checkEnded()
		return
	}
	if o.r.ended {
		o.checkEnded()
		return
	}
	held := map[string][]string{}
	claims := o.allClaims()
	byOcc := map[string]mailboxes.ProviderClaim{}
	for _, c := range claims {
		byOcc[simOccKey(c.Occurrence)] = c
	}
	msgs := o.messages()
	for _, m := range msgs {
		occ := ""
		for _, c := range claims {
			if c.Message == m {
				occ = simOccKey(c.Occurrence)
			}
		}
		if occ == "" {
			o.fail("orphan-copy", "P2", "a copy no claim names is held at the end")
			continue
		}
		held[occ] = append(held[occ], m)
	}
	// A grant broken at the end (needs_reauth) is not polled: what it
	// holds stays, nothing more is owed to it (ADR 0042, "States").
	broken := false
	if g, err := o.mb.Grant(context.Background(), *b); err != nil || g.State != mailboxes.GrantOK {
		if !o.r.worldRevoked() {
			// Only the world breaks a grant (its script revoked it): one
			// the engine broke for slow or failing calls stops the
			// person's mail until they act.
			o.fail("reauth-without-cause", "P2", "the mailbox asks to be reconnected, but its grant was never revoked")
		} else {
			broken = true
			o.gap("needs_reauth_at_the_end")
		}
	}
	view, sync := o.syncView()
	// What the person is shown is the engine's view (the counts live in
	// sync and in each folder's entry, G6).
	if l := o.r.live(); len(l) > 0 {
		if _, v, err := l[0].eng.SyncView(context.Background(), b.Box, o.r.script.Kind); err == nil {
			view = v
		}
	}
	p := o.r.prov
	p.mu.Lock()
	occs := slices.Clone(p.occOrder)
	p.mu.Unlock()
	for _, k := range occs {
		oc := p.occOf(k)
		exp, why := o.expect(oc, byOcc[k], view)
		n := len(held[k])
		switch {
		case n > 1:
			o.fail("held-twice", "P2", "%s is held %d times at the end", o.name(k), n)
		case exp == expMust && n == 0 && broken:
			o.gap("needs_reauth_not_copied")
		case exp == expMust && n == 0:
			c := byOcc[k]
			o.fail("missed", "P1", "%s is %s at the provider (%s), admitted, and not held (claim %s)", o.name(k), oc.status, why, c.State)
		case exp == expMustNot && n == 1 && broken:
			// Not polled while it needs reauthorising: it keeps what it
			// holds ("States").
			o.gap("needs_reauth_keeps")
		case exp == expMustNot && n == 1 && oc.unanswered && (oc.status == stGone || oc.status == stExcluded || oc.status == stGoneEpoch):
			// Its check was answered with no fact: no evidence, the copy
			// stays until a later event names it, or its retention ends.
			o.gap("no_evidence_copy_stays")
		case exp == expMustNot && n == 1:
			o.fail("kept", "P2", "%s is held at the end, but %s", o.name(k), why)
		case exp == expEither:
			o.gap(why)
		}
		if c, ok := byOcc[k]; ok && n == 1 {
			o.checkOrigin(oc, c)
		}
		if c, ok := byOcc[k]; ok {
			switch c.State {
			case mailboxes.ClaimImporting, mailboxes.ClaimChecking, mailboxes.ClaimDeleting:
				if c.State == mailboxes.ClaimImporting && oc.status == stOther && n == 0 && o.r.prov.unplaced(k) {
					// Its message is in a place no listing classes: "a
					// parent the listing does not place is not terminal".
					// One whose copy is published is no gap: its import is
					// owed a decision (the sixth review, U6).
					o.gap("unplaced_not_terminal")
				} else if d, ok := o.walkDeadline[c.Key]; !c.Deleted && ok && o.walkOwes(&c, exp) && time.Now().Before(d) {
					// No copy and none due: the claims' walk ends it, at its
					// first walk after a TallyEvery of age (leftOver), so
					// within simWalkOwesFor; the life played on to that
					// bound (walkOwedUntil), and a claim younger is told.
					o.gap("owed_by_the_walk")
				} else if !c.Deleted && time.Since(c.ClaimedAt) > 10*time.Minute && !broken {
					o.fail("owed", "P2", "%s's claim is still %s at the end", o.name(k), c.State)
				}
			}
			if c.Deleted && n > 0 {
				o.fail("person-holds", "P1", "%s, deleted by the person, is held at the end", o.name(k))
			}
		}
	}
	if sync != nil {
		if (sync.Reconcile != nil || sync.Rebuild || sync.Phase == providersync.PhaseResyncing) && !broken {
			o.fail("owed", "P2", "the sync state still owes a reconciliation (phase %s, reconcile %v, rebuild %v)", sync.Phase, sync.Reconcile != nil, sync.Rebuild)
		}
	} else {
		o.fail("owed", "P2", "no sync state at the end")
	}
	o.checkCounts(view, sync)
	o.checkSchedule()
}

// diag describes the engine's stored state of the mailbox, for a report:
// the sync state's phase, its reconciliation, its folders, the away
// entries, and the schedule.
func (o *simOracle) diag() string {
	_, s := o.syncView()
	if s == nil {
		return "no sync state"
	}
	var b strings.Builder
	// Values, never pointers: a dump prints the same for two plays.
	imp, result := s.Import, s.Import.Result
	imp.Result = nil
	fmt.Fprintf(&b, "phase %s (before %s), reconcile %v, rebuild %v, away %+v, import %+v result %+v, folders:", s.Phase, s.PhaseBefore, s.Reconcile != nil, s.Rebuild, s.Away, imp, result)
	for _, f := range s.Folders {
		fmt.Fprintf(&b, " %s:inc=%v,cur=%v,live=%v", f.Folder[:6], f.Included, f.Cursor, f.Live)
	}
	away := 0
	for _, e := range o.r.st.AllEntries() {
		if e.Partition == inbox.Partition(o.r.mailbox) && strings.HasPrefix(e.Key, mailboxes.KeyAway) {
			away++
		}
	}
	fmt.Fprintf(&b, "; %d away# entries", away)
	return b.String()
}

// window is the admission rule's dates now: from lo, up to now and
// ClockSkew.
func (o *simOracle) window() (lo, hi time.Time) {
	b := o.readBox()
	lo = b.ConnectedAt.AddDate(0, 0, -b.HistoryDays).Add(-providersync.ConnectMargin)
	if r := time.Now().AddDate(0, 0, -b.RetentionDays); r.After(lo) {
		lo = r
	}
	return lo, time.Now().Add(mailboxes.ClockSkew)
}

// refusedByDate: a listing now would refuse a message of date d, with a
// day's margin either side (or d unknown).
func (o *simOracle) refusedByDate(d time.Time) bool {
	b := o.readBox()
	if b == nil {
		return true
	}
	return o.refusedByDateWith(d, b.RetentionDays)
}

// refusedByDateWith is refusedByDate under a retention of days.
func (o *simOracle) refusedByDateWith(d time.Time, days int) bool {
	if d.IsZero() {
		return true
	}
	b := o.readBox()
	if b == nil {
		return true
	}
	lo := b.ConnectedAt.AddDate(0, 0, -b.HistoryDays).Add(-providersync.ConnectMargin)
	if r := time.Now().AddDate(0, 0, -days); r.After(lo) {
		lo = r
	}
	hi := time.Now().Add(mailboxes.ClockSkew)
	return d.Before(lo.Add(-24*time.Hour)) || d.After(hi.Add(24*time.Hour))
}

// simRetention is the retention in force until a change of it, at.
type simRetention struct {
	at   time.Time
	days int
}

// retentionDecided is the longest retention a step deciding now may have
// read: the mailbox's now, and the one before each change made within a
// step's time (IngestDeadline), since a step decides on the mailbox it read
// at its start (6f, IMAP 63067: an old epoch's copy deleted one second
// after the retention went from 90 days to 30, by a step that read 90; the
// message was held still through the folder it was renamed to).
func (o *simOracle) retentionDecided() int {
	b := o.readBox()
	days := 0
	if b != nil {
		days = b.RetentionDays
	}
	for _, r := range o.retentionBefore {
		if time.Since(r.at) <= mailboxes.IngestDeadline && r.days > days {
			days = r.days
		}
	}
	return days
}

// admittedByDate: a listing now would admit it, with a day's margin.
func (o *simOracle) admittedByDate(d time.Time) bool {
	lo, hi := o.window()
	return !d.IsZero() && d.After(lo.Add(24*time.Hour)) && d.Before(hi.Add(-time.Hour))
}

// expect is what the record makes of oc at the end, and why.
func (o *simOracle) expect(oc *simOcc, c mailboxes.ProviderClaim, view contracts.MailboxSync) (simExpect, string) {
	if c.Deleted {
		return expMustNot, "the person deleted it"
	}
	if c.Kept {
		// Retained by a reset (G2): checked by nothing more, until its
		// retention or the person's delete.
		return expEither, "g2_old_epoch_retained"
	}
	switch oc.status {
	case stGoneEpoch:
		if o.r.prov.classNow(oc.o.Folder) != providers.ClassIncluded {
			// No new epoch's enumeration of a folder not read: the copy is
			// retained (G2).
			return expEither, "g2_folder_not_enumerated"
		}
		switch {
		case c.Kept || o.refusedByDate(oc.date):
			return expEither, "g2_old_epoch_retained"
		case o.admittedByDate(oc.date):
			return expMustNot, "its epoch is gone and the new one admits it"
		}
		return expEither, "g2_date_at_the_edge"
	case stGone:
		return expMustNot, "it is gone at the provider"
	case stExcluded:
		return expMustNot, "it is in an excluded place"
	case stOther:
		if oc.everIncluded {
			return expEither, "kept_away_place_no_evidence"
		}
		if o.keptPlaceAdmitted(oc, c) {
			return expEither, "kept_place_admitted"
		}
		return expMustNot, "it was never in an included place"
	}
	if oc.large {
		return expMustNot, "it is too large"
	}
	if oc.complex {
		return expMustNot, "it is too complex"
	}
	if oc.unreadable < 0 {
		return expMustNot, "it cannot be read"
	}
	if oc.unreadable >= providersync.RawTriesMax {
		return expEither, "unreadable_reads_ended_it"
	}
	if c.State == mailboxes.ClaimStored && !c.ExpiresAt.After(time.Now()) {
		return expEither, "retention_passed"
	}
	if c.Key != "" && !c.ReceivedAt.IsZero() && c.State == mailboxes.ClaimStored && c.ExpiresAt.Before(time.Now().Add(time.Hour)) {
		return expEither, "retention_passing"
	}
	return o.admission(oc, c, view)
}

// admission is what the admission rule says of an occurrence the engine
// may read: bound to admit it, free to, or bound not to.
func (o *simOracle) admission(oc *simOcc, c mailboxes.ProviderClaim, view contracts.MailboxSync) (simExpect, string) {
	exp, why := o.admissionByDate(oc, c, view)
	if exp == expMustNot && oc.everLive {
		// Told as live in an included place before a move to another: a
		// copy made then stays, the move no evidence ("Deletions"). It
		// only excuses a copy that is there, never a missing one the date
		// alone requires (the fourth review of #310).
		return expEither, "live_before_a_move"
	}
	return exp, why
}

func (o *simOracle) admissionByDate(oc *simOcc, c mailboxes.ProviderClaim, view contracts.MailboxSync) (simExpect, string) {
	sc := o.r.script
	// A copy's retention runs from when it was made, not from the
	// message's arrival (the sixth review, U8): its claim's ReceivedAt
	// when the claim says it, else the arrival, the earliest it was made.
	made := oc.arrived
	if !c.ReceivedAt.IsZero() && c.ReceivedAt.After(made) {
		made = c.ReceivedAt
	}
	if o.heldN[oc.n] && time.Now().After(made.AddDate(0, 0, o.retentionMin()).Add(-mailboxes.IngestDeadline-mailboxes.ClockSkew)) {
		// A copy of it was held and its retention has ended (a slow
		// life's settle may run for weeks): nothing more is owed. The
		// allowance begins where the engine's own rule stops writing to a
		// claim, IngestDeadline plus ClockSkew before its expiry
		// (mailboxes' nearExpiry, ErrClaimTooOld), not a day before (the
		// seventh review, V5). One never held is still owed: its retention
		// is no excuse.
		return expEither, "retention_ended"
	}
	if oc.servedLive && sc.Kind == contracts.MailboxOutlook && o.graphOld(oc.date) && c.Key == "" {
		// A Graph change of a message older than the admission rule's
		// lower bounds, no claim of it made before: not copied, a copy is
		// a finding (the eighth round's 49293).
		return expMustNot, "a graph change of a message older than the window"
	}
	if oc.servedLive && sc.Kind == contracts.MailboxOutlook && o.graphOld(oc.date) && c.Key != "" && c.Origin != mailboxes.OriginLive {
		// The same change with a claim never told live (one made while the
		// message was inside the window, then cut): judged by its date as
		// the engine judges it at the takeover, the retention included; a
		// copy made inside the window stays, none is owed outside it
		// (Outlook 70409: the retention lowered to 7 days ended a claim of
		// a message dated 11 days back).
		return expEither, "graph_change_dated_out_never_live"
	}
	if oc.servedLive {
		return expMust, "told as live"
	}
	if oc.date.IsZero() && oc.liveElsewhere && !oc.labelServed {
		// An undated Graph item a folder's live delta served while the
		// folder was out: an engine whose listing was older claims it told
		// live and copies it (6j, Outlook 100168); one that knew the
		// folder out passes it over with no claim, and the round of the
		// folder back only lists it, which admits nothing undated (R11.4;
		// Outlook 109875, 109937).
		if c.Origin == mailboxes.OriginLive {
			return expMust, "undated_served_live_elsewhere"
		}
		return expEither, "undated_served_elsewhere_not_claimed"
	}
	if oc.date.IsZero() && oc.labelServed {
		// No date proves nothing old: a Gmail label's change of it served
		// after connecting is admitted (the owner's ruling on the tenth
		// review, R10.3, b). A Graph delta's change is told live above; an
		// undated message only ever listed is not admitted (R11.4). Before
		// the allowances for what dates cannot prove: a served change is no
		// unseen arrival (the twelfth review, R12.2).
		return expMust, "undated_label_change_served"
	}
	if oc.date.After(oc.arrived.Add(mailboxes.ClockSkew)) && !oc.listedNotAhead && !o.heldN[oc.n] && o.otherClaimed(oc) {
		// IMAP's epoch change (the fifth review of #310, a named cost for
		// the owner): an import of the message's old occurrence, claimed
		// and cut before its body, ends with its epoch; the new epoch's
		// listing refused the new occurrence for its date, and nothing
		// ties the two without comparing content. Counted apart.
		return expEither, "imap_epoch_import_lost"
	}
	if oc.date.After(oc.arrived.Add(mailboxes.ClockSkew)) && !oc.listedNotAhead && !o.heldN[oc.n] {
		// Listed while its date was in the future: not admitted then, if
		// every listing since refused it so and no copy of it was ever
		// held (the gap never covers the loss of a copy, S1).
		return expEither, "future_date_when_listed"
	}
	box := o.readBox()
	lo := box.ConnectedAt.AddDate(0, 0, -box.HistoryDays).Add(time.Hour)
	// The shortest retention the mailbox had: a listing made while it was
	// in force refused what it does not admit.
	if r := time.Now().AddDate(0, 0, -o.retentionMin()).Add(24 * time.Hour); r.After(lo) {
		lo = r
	}
	in := !oc.date.IsZero() && oc.date.After(lo) && oc.date.Before(time.Now().Add(-time.Hour))
	if in && view.Imported.Bounded {
		return expEither, "history_bound_reached"
	}
	if in && o.importOutlived() {
		// The import outlived its 24 hours (an outage): history may have
		// been refused by the time bound (choice 10), whether or not the
		// view says so (D7).
		return expEither, "history_time_bound"
	}
	if in {
		return expMust, "dated in the window"
	}
	if oc.lost {
		return expEither, "reset_dates_cannot_prove"
	}
	if oc.arrived.After(box.ConnectedAt) || sc.Kind == contracts.MailboxIMAP && oc.o.UIDValidity != 0 && !oc.arrived.Before(box.ConnectedAt) {
		return expEither, "choice36_dates_cannot_prove"
	}
	// Outside the window now; inside it when a longer retention was in
	// force, under which a listing may have admitted it.
	wide := box.ConnectedAt.AddDate(0, 0, -box.HistoryDays).Add(-time.Hour)
	if r := time.Now().AddDate(0, 0, -o.retentionMax()).Add(-24 * time.Hour); r.After(wide) {
		wide = r
	}
	if !oc.date.IsZero() && oc.date.After(wide) {
		return expEither, "retention_changed_window"
	}
	return expMustNot, "dated outside the window, never live"
}

// keptPlaceAdmitted: a Graph copy made while its folder's place, kept by
// an enclave from when it was included, could still admit (KeepFor after
// the folder left an included place: anything kept may only admit, R2's
// rule; with no evidence to remove it after, as a copy moved into a junk
// subfolder, choice 48).
func (o *simOracle) keptPlaceAdmitted(oc *simOcc, c mailboxes.ProviderClaim) bool {
	if o.r.script.Kind != contracts.MailboxOutlook || c.Key == "" {
		return false
	}
	p := o.r.prov
	p.mu.Lock()
	defer p.mu.Unlock()
	m := p.msgs[oc.o.ID]
	if m == nil {
		return false
	}
	// Any folder it was in when copied: a copy admitted on a kept place
	// stays when its message moves on to a place that is no evidence.
	for _, id := range m.places {
		f := p.gfold[id]
		if f != nil && !f.leftIncluded.IsZero() && c.ReceivedAt.Before(f.leftIncluded.Add(providersync.KeepFor+providersync.PollEvery)) {
			return true
		}
	}
	return false
}

// importOutlived: the enclaves were down long enough for the history
// import to pass its 24 hours.
func (o *simOracle) importOutlived() bool {
	for _, s := range o.r.script.Steps {
		if s.Op == "outage" && time.Duration(s.D)*time.Minute >= providersync.HistoryTimeMax-6*time.Hour {
			return true
		}
	}
	return false
}

// retentionMin is the shortest retention the mailbox had.
func (o *simOracle) retentionMin() int {
	m := o.readBox().RetentionDays
	for _, s := range o.r.script.Steps {
		if s.Op == "retention" && s.D < m {
			m = s.D
		}
	}
	return m
}

// retentionMax is the longest retention the mailbox had.
func (o *simOracle) retentionMax() int {
	m := o.r.script.RetentionDays
	if m == 0 {
		m = 365
	}
	for _, s := range o.r.script.Steps {
		if s.Op == "retention" && s.D > m {
			m = s.D
		}
	}
	return m
}

// messages are the copies the mailbox holds now.
func (o *simOracle) messages() []string {
	var out []string
	before := ""
	for {
		ms, err := o.r.st.ListMessages(context.Background(), o.r.mailbox, 1000, before)
		if err != nil {
			return out
		}
		for _, m := range ms {
			out = append(out, m.ID)
		}
		if len(ms) < 1000 {
			return out
		}
		before = ms[len(ms)-1].ID
	}
}

// simWalkOwesFor is the most a claim left importing or checking with no
// copy waits for the claims' walk to end it: the walk takes over one stale
// for a whole TallyEvery (leftOver), and a walk begins every TallyEvery, a
// poll to run it; its takeover then reads the body up to RawTriesMax
// times, a poll each (6k, Outlook 106833: a message that never reads, left
// by an excluded folder's unit, 3 h 44 min old at the walk before the end).
const simWalkOwesFor = 2*providersync.TallyEvery + providersync.PollEvery + providersync.RawTriesMax*(providersync.PollEvery+providersync.PollJitter)

// walkOwes says c, importing or checking, is the claims' walk's to end: it
// holds no published copy, and none is due (its message need not be held).
func (o *simOracle) walkOwes(c *mailboxes.ProviderClaim, exp simExpect) bool {
	if c.State != mailboxes.ClaimImporting && c.State != mailboxes.ClaimChecking {
		return false
	}
	return exp != expMust && (c.Message == "" || !o.itemThere(c.Message))
}

// walkOwedUntil is when the last claim the walk owes (walkOwes) is past
// simWalkOwesFor, each claim's deadline fixed now (walkDeadline: a takeover
// writes the claim again): the life is played on to it before its end is
// judged, so the walk's part is checked, not excused.
func (o *simOracle) walkOwedUntil() time.Time {
	if o.ended() {
		return time.Time{}
	}
	view, _ := o.syncView()
	var until time.Time
	for _, c := range o.allClaims() {
		oc := o.r.prov.occOf(simOccKey(c.Occurrence))
		if oc == nil || c.Deleted {
			continue
		}
		cc := c
		if exp, _ := o.expect(oc, cc, view); o.walkOwes(&cc, exp) {
			t := c.ClaimedAt.Add(simWalkOwesFor)
			if o.walkDeadline == nil {
				o.walkDeadline = map[string]time.Time{}
			}
			o.walkDeadline[c.Key] = t
			if t.After(until) {
				until = t
			}
		}
	}
	return until
}

func (o *simOracle) syncView() (contracts.MailboxSync, *providersync.SyncState) {
	b := o.readBox()
	if b == nil {
		// Ended: nothing opens.
		return contracts.MailboxSync{}, nil
	}
	ent, err := o.r.st.GetEntry(context.Background(), inbox.Partition(o.r.mailbox), mailboxes.KeySync)
	if err != nil {
		return contracts.MailboxSync{}, nil
	}
	plain, err := envelope.OpenText(b.Box.Key, ent.Value, envelope.AAD(providersync.PurposeSync, o.r.mailbox, mailboxes.KeySync))
	if err != nil {
		o.fail("sync-unreadable", "P2", "the sync state does not open")
		return contracts.MailboxSync{}, nil
	}
	s, err := providersync.UnmarshalSync(plain)
	if err != nil {
		o.fail("sync-unreadable", "P2", "the sync state does not read")
		return contracts.MailboxSync{}, nil
	}
	return contracts.MailboxSync{TooLarge: s.TooLarge, TooComplex: s.TooComplex, PartialFolders: s.PartialFolders, CaughtUp: s.CaughtUp, Imported: contracts.MailboxImported{Stored: s.Import.Stored, Bounded: s.Import.StoppedWhy != ""}}, s
}

type simFlip struct {
	folder string
	at     time.Time
	to     bool
	actor  string
}

// outdatedFlip: a folder with a cursor written excluded by one enclave and
// included again by another within KeepFor, both after the world's last
// change of folders and within the two hours before now (D30's terms).
func (o *simOracle) outdatedFlipFolders() map[string]bool {
	var hs []string
	for i, a := range o.flips {
		if a.to || !a.at.After(o.folderStep) || time.Since(a.at) > 2*time.Hour+providersync.KeepFor {
			continue
		}
		for _, b := range o.flips[i+1:] {
			if b.folder == a.folder && b.to && b.actor != a.actor && b.at.Sub(a.at) <= providersync.KeepFor && time.Since(b.at) <= 2*time.Hour {
				hs = append(hs, a.folder)
			}
		}
	}
	if len(hs) == 0 {
		return nil
	}
	// The provider's ids of those folders, from their fold# entries.
	out := map[string]bool{}
	b := o.readBox()
	if b == nil {
		return nil
	}
	for _, h := range hs {
		key := mailboxes.KeyFold + h
		ent, err := o.r.st.GetEntry(context.Background(), inbox.Partition(o.r.mailbox), key)
		if err != nil {
			continue
		}
		plain, err := envelope.OpenText(b.Box.Key, ent.Value, envelope.AAD(providersync.PurposeFold, o.r.mailbox, key))
		if err != nil {
			continue
		}
		if c, err := providersync.UnmarshalFold(plain); err == nil && c.FolderID != "" {
			out[c.FolderID] = true
		}
	}
	return out
}

// foldWritten notes each IMAP folder epoch's baseline (its first UID the
// live stream reads, not its enumeration).
func (o *simOracle) foldWritten(op simOp) {
	b := o.readBox()
	if b == nil {
		return
	}
	ent, err := o.r.st.GetEntry(context.Background(), op.partition, op.key)
	if err != nil {
		return
	}
	plain, err := envelope.OpenText(b.Box.Key, ent.Value, envelope.AAD(providersync.PurposeFold, o.r.mailbox, op.key))
	if err != nil {
		return
	}
	c, err := providersync.UnmarshalFold(plain)
	if err != nil || c.Name == "" {
		return
	}
	if o.epochBase == nil {
		o.epochBase = map[string]uint32{}
	}
	o.epochBase[fmt.Sprintf("%s/%d", c.Name, c.UIDValidity)] = c.BaselineUIDNext
}

// foldsOwe says an included folder's cursor still owes work the oracle's
// expectations do not see: an IMAP enumeration not done, a Graph round
// pending. A slow life settles only once none does (a new epoch copying
// again what its old copies held was cut short as settled: IMAP 3927).
func (o *simOracle) foldsOwe() bool {
	b := o.readBox()
	if b == nil {
		return false
	}
	_, s := o.syncView()
	if s == nil {
		return false
	}
	included := map[string]bool{}
	for _, f := range s.Folders {
		included[f.Folder] = f.Included
	}
	part := inbox.Partition(o.r.mailbox)
	ents, err := o.r.st.ListEntries(context.Background(), part, mailboxes.KeyFold, "", 1000)
	if err != nil {
		return false
	}
	for _, ent := range ents {
		if !included[strings.TrimPrefix(ent.Key, mailboxes.KeyFold)] {
			continue
		}
		plain, err := envelope.OpenText(b.Box.Key, ent.Value, envelope.AAD(providersync.PurposeFold, o.r.mailbox, ent.Key))
		if err != nil {
			continue
		}
		c, err := providersync.UnmarshalFold(plain)
		if err != nil {
			continue
		}
		if c.Name != "" && !c.BackfillDone || c.FolderID != "" && (c.Backfill != "" || c.Round || c.Unit != nil) {
			return true
		}
		if c.FolderID != "" && o.r.prov.graphFolderGone(c.FolderID) {
			// A folder deleted for good whose cursor the engine still
			// holds: its absence and the reconciliation it owes are still
			// to come (a slow mailbox's walk spans hours: Outlook 15472).
			return true
		}
	}
	return false
}

// checkCounts: what the person is shown of messages not copied is what the
// claims count (ADR 0042, "After the third review of #310": the claims are
// the counts' one durable truth, "Too large": "the claim counts it"): each
// claim that ended its message too large or too complex once, the shown
// total right again after the last walk; and no claim counts a message the
// provider did not answer so: those whose bytes it was answered too large
// for (or, for IMAP, listed past the bound), those read past the
// preflight's bounds, and those whose reads kept answering outside their
// shape; and each complex body the engine was bound to meet (served live,
// or before a reset lost its scope) counted.
func (o *simOracle) checkCounts(view contracts.MailboxSync, s *providersync.SyncState) {
	var large, cplx int
	for _, c := range o.allClaims() {
		n := c.Counts()
		large, cplx = large+n.TooLarge, cplx+n.TooComplex
		// A refusal already committed stays counted while its claim is
		// terminal and holds no copy (the lower bound, R6).
		v := o.claims[c.Key]
		terminal := c.State == mailboxes.ClaimExcluded || c.State == mailboxes.ClaimDeleting || c.State == mailboxes.ClaimGone
		if v != nil && v.refused != "" && terminal && !c.Deleted && n.TooLarge+n.TooComplex == 0 {
			o.fail("counts", "P3", "%s's claim was refused %s and no longer counts it (%s)", o.name(v.occ), v.refused, c.State)
		}
	}
	p := o.r.prov
	p.mu.Lock()
	metLarge, unread, readComplex := len(p.metLarge), len(p.metUnreadable), len(p.readComplex)
	var met []*simOcc
	for k := range p.metComplex {
		met = append(met, p.occ[k])
	}
	p.mu.Unlock()
	// Of the complex bodies it met, those the admission rule bound it to
	// admit, still in an included place, reach the preflight: a message
	// refused by its date, or once a bound stopped history, is not (the
	// copies' own expectations), nor one that left before an attempt
	// finished (faults can stop each).
	metComplex := 0
	for _, oc := range met {
		// Still in an included place: one moved out, or deleted, before an
		// attempt finished its preflight is refused for its place.
		if oc == nil || oc.status != stIncluded {
			continue
		}
		if time.Now().After(oc.arrived.Add(mailboxes.SeenFor - 24*time.Hour)) {
			// Its claim, which counts it, has ended with its life (a slow
			// life's settle may run for weeks).
			continue
		}
		if exp, _ := o.admission(oc, mailboxes.ProviderClaim{}, view); exp == expMust {
			metComplex++
		}
	}
	// The estimate is the claims' after the last walk; the person is
	// shown it, and never fewer than the import's result, frozen when it
	// ended (a message deleted since stays told).
	estLarge, estComplex, frozenLarge, frozenComplex := view.TooLarge, view.TooComplex, 0, 0
	if s != nil {
		estLarge, estComplex = s.TooLarge, s.TooComplex
		if r := s.Import.Result; r != nil {
			frozenLarge, frozenComplex = r.TooLarge, r.TooComplex
		}
	}
	if estLarge != large || view.TooLarge != max(large, frozenLarge) || large > metLarge {
		o.fail("counts", "P3", "too_large shows %d (estimate %d, the import's %d), its claims count %d, the engine met %d messages too large", view.TooLarge, estLarge, frozenLarge, large, metLarge)
	}
	if estComplex != cplx || view.TooComplex != max(cplx, frozenComplex) || cplx < metComplex || cplx > readComplex+unread {
		o.fail("counts", "P3", "too_complex shows %d (estimate %d, the import's %d), its claims count %d, the engine met %d messages too complex (read %d) and %d unreadable", view.TooComplex, estComplex, frozenComplex, cplx, metComplex, readComplex, unread)
	}
}

// checkOrigin: the origin a copy's claim stores (G8) is the record's:
// live for new mail from the live stream or a provider date at or after
// connected_at, history otherwise ("Origin"). Only clear contradictions
// count, with an hour's margin.
func (o *simOracle) checkOrigin(oc *simOcc, c mailboxes.ProviderClaim) {
	b := o.readBox()
	if b == nil || c.Origin == "" || oc.date.IsZero() {
		return
	}
	switch {
	case c.Origin == mailboxes.OriginHistory && oc.date.After(b.ConnectedAt.Add(time.Hour)):
		o.fail("origin", "P3", "%s, dated after connecting, is stored as history", o.name(oc.key))
	case c.Origin == mailboxes.OriginLive && oc.date.Before(b.ConnectedAt.Add(-time.Hour)) && !oc.servedLive && oc.arrived.Before(b.ConnectedAt):
		o.fail("origin", "P3", "%s, there before connecting, dated before it and never live, is stored as live", o.name(oc.key))
	case c.Origin == mailboxes.OriginLive && oc.date.Before(b.ConnectedAt.Add(-time.Hour)) && o.r.script.Kind == contracts.MailboxOutlook:
		// A Graph delta item is added or only changed: served live (a
		// touch set it) is no arrival, and one dated before connecting is
		// history, never told to a webhook (the eighth round's 49293; the
		// allowance above, servedLive, hid it).
		o.fail("origin", "P3", "%s, dated before connecting, is stored as live from a Graph change", o.name(oc.key))
	}
	if !c.Date.IsZero() && !c.Date.Equal(oc.date) {
		o.fail("claim-date", "P3", "%s's claim stores the provider date %s, the provider says %s", o.name(oc.key), c.Date.UTC().Format(time.RFC3339), oc.date.UTC().Format(time.RFC3339))
	}
}

// checkSchedule: an active mailbox keeps its schedule entry and a due
// minute, so it is polled again (no due entry lost).
func (o *simOracle) checkSchedule() {
	ctx := context.Background()
	if _, err := o.r.st.GetEntry(ctx, providersync.SchedulePartition(o.r.mailbox), o.r.mailbox); err != nil {
		o.fail("schedule-lost", "P1", "the active mailbox has no schedule entry: %v", err)
		return
	}
	found := false
	for _, e := range o.r.st.AllEntries() {
		if strings.HasPrefix(e.Partition, providersync.PartitionDue) && e.Key == o.r.mailbox && (e.ExpiresAt.IsZero() || e.ExpiresAt.After(time.Now())) {
			found = true
		}
	}
	if !found {
		o.fail("due-lost", "P1", "the active mailbox has no due entry")
	}
}

// checkEnded: a disconnected mailbox holds nothing once the sweep ran.
func (o *simOracle) checkEnded() {
	if n := len(o.messages()); n > 0 {
		o.fail("ended-holds", "P2", "the disconnected mailbox still holds %d copies", n)
	}
	var left []string
	for _, e := range o.r.st.AllEntries() {
		if e.Partition == inbox.Partition(o.r.mailbox) && (e.ExpiresAt.IsZero() || e.ExpiresAt.After(time.Now())) {
			left = append(left, strings.SplitN(e.Key, "#", 2)[0])
		}
	}
	if len(left) > 0 {
		sort.Strings(left)
		o.fail("ended-holds", "P3", "the disconnected mailbox's partition keeps %v", slices.Compact(left))
	}
}

// quiet counts the writes of the mailbox's claims and copies a quiet
// stretch made: none is due once everything settled, but for the hourly
// checks the record keeps (copies kept away).
func (o *simOracle) quiet(ops []simOp) {
	if o.r.ended || o.r.mailbox == "" {
		return
	}
	part := inbox.Partition(o.r.mailbox)
	n, epoch := 0, 0
	defer func() {
		if epoch > 0 {
			o.fail("old-epoch-rechecked", "P3", "%d writes in a quiet hour of claims of an old epoch's copies, which a reset retains and checks by nothing more (G2)", epoch)
		}
	}()
	// D30's stated cost (the owner's ruling): an enclave back within
	// KeepFor on its outdated walk excluded folders the other then included
	// again, with no change of folders in the world since; the folders' new
	// rounds write their own messages' claims and copies, and only those
	// are excused (the sixth review, U8).
	flipped := o.outdatedFlipFolders()
	// One recovery round a flipped folder: a check and its return for
	// each of its messages, no more (the eighth review's audit).
	allowance := 0
	for f := range flipped {
		allowance += 2*o.r.prov.graphMessagesIn(f) + 2
	}
	excused := 0
	for _, op := range ops {
		if op.partition != part || !strings.HasPrefix(op.key, mailboxes.KeyProviderSeen) && !strings.HasPrefix(op.key, "msg#") || op.step == store.StepRead {
			continue
		}
		occ := ""
		if c := o.claims[op.key]; c != nil {
			occ = c.occ
		} else if it := o.items[op.key]; it != nil {
			occ = it.occ
		}
		if occ != "" {
			if oc := o.r.prov.occOf(occ); oc != nil && oc.status == stOther && o.r.prov.unplaced(occ) {
				// Where no listing places it, a claim waits (not a known
				// excluded subtree, whose claims end: the seventh review's
				// audit).
				continue
			}
			if oc := o.r.prov.occOf(occ); oc != nil && oc.status == stGoneEpoch {
				epoch++
				continue
			}
			if len(flipped) > 0 && flipped[o.r.prov.graphParentOf(occ)] && excused < allowance {
				excused++
				continue
			}
		}
		n++
	}
	if excused > 0 {
		o.gap("d30_outdated_walk_flip")
	}
	if n > 0 {
		// The hourly pass over copies kept away looks before it writes: a
		// copy unchanged is written nothing, whatever its folders' live
		// or the pace (the fifth review of #310: such copies were written
		// checking and back stored every hour for ever).
		o.fail("not-quiet", "P3", "%d writes of claims or copies in an hour after everything settled", n)
	}
}

// occOf is an occurrence the provider ever held.
func (p *simProvider) occOf(k string) *simOcc {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.occ[k]
}

// wouldSettle says the end checks would find nothing now: the life's work is
// done. It judges and forgets what it found.
func (o *simOracle) wouldSettle() bool {
	findings, seen := slices.Clone(o.findings), maps.Clone(o.seen)
	gaps := maps.Clone(o.gaps)
	o.dry = true
	o.settled()
	o.dry = false
	clean := len(o.findings) == len(findings)
	o.findings, o.seen, o.gaps = findings, seen, gaps
	return clean
}

// syncWritten notes a lost checkpoint: a sync write that asks every scope to
// reset (Rebuild) or begins a resync drops what the live stream told of an
// occurrence no claim held then (choice 36, the owner's ruling on Outlook
// 3134): its position is lost before anything of it was written.
func (o *simOracle) syncWritten(op simOp) {
	_, s := o.syncView()
	if s != nil && op.err == nil {
		// Each folder's class as the enclaves write it (D30's stated
		// cost: a flip on an outdated walk, undone by the other's).
		if o.included == nil {
			o.included = map[string]bool{}
		}
		for _, f := range s.Folders {
			if was, ok := o.included[f.Folder]; ok && was != f.Included && f.Cursor {
				o.flips = append(o.flips, simFlip{folder: f.Folder, at: time.Now(), to: f.Included, actor: op.actor})
			}
			o.included[f.Folder] = f.Included
		}
	}
	if s == nil || !s.Rebuild && s.Resync == nil {
		return
	}
	claimed := map[string]bool{}
	for _, c := range o.allClaims() {
		claimed[simOccKey(c.Occurrence)] = true
	}
	p := o.r.prov
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, oc := range p.occ {
		if oc.servedLive && !claimed[k] {
			oc.servedLive, oc.lost = false, true
		}
	}
}

// otherClaimed says another IMAP occurrence of oc's message had a claim.
func (o *simOracle) otherClaimed(oc *simOcc) bool {
	if o.r.script.Kind != contracts.MailboxIMAP {
		return false
	}
	p := o.r.prov
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, other := range p.occ {
		if other != oc && other.n == oc.n && o.byOcc[k] != nil {
			return true
		}
	}
	return false
}

// graphOld is the engine's rule for a Graph delta item no claim holds: its
// date older than connected_at less the history and ConnectMargin, or than
// now less the shortest retention; a date missing or ahead is not.
func (o *simOracle) graphOld(date time.Time) bool {
	b := o.readBox()
	if b == nil || date.IsZero() || date.After(time.Now().Add(mailboxes.ClockSkew)) {
		return false
	}
	from := b.ConnectedAt.AddDate(0, 0, -b.HistoryDays).Add(-providersync.ConnectMargin)
	return date.Before(from) || date.Before(time.Now().AddDate(0, 0, -o.retentionMin()))
}
