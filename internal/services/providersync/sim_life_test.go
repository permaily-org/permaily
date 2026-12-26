package providersync_test

import (
	"sort"

	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
)

// A life is a script: the mailbox's kind and settings, the faults, the mail
// there before connecting, and the steps after, each at a played time. It
// is all a run needs besides the seed, which also drives the scheduler and
// the faults' draws, so a failing seed's script can be shrunk step by step
// and pinned as an ordinary test (simScript.Go).

type simScript struct {
	Seed          uint64
	Kind          contracts.MailboxKind
	HistoryDays   int
	RetentionDays int
	// Unlabelled is, of 4, how many Gmail history records name no labels.
	Unlabelled int
	PassEvery  time.Duration
	Faults     simFaultRates
	// Slow is a life's lasting slowness, on from connecting to its end,
	// the settle included (the fifth review of #310).
	Slow simSlow
	// FaultsFor is how long after connecting the faults are armed; Settle
	// how long the world runs, faults off, after the last step.
	FaultsFor time.Duration
	Settle    time.Duration
	History   []simStep
	Steps     []simStep
	// Start is the instant the life connects (the bubble's clock).
	Start time.Time `json:"-"`
}

// simFaultRates are per mille of the calls.
type simFaultRates struct {
	StoreFail, StoreLost, StoreSlow, StoreNever                     int
	ProvThrottle, ProvFail, ProvSlow, ProvNever, ProvPage, ProvNone int
	// StoreSlowRead: a read answers in seconds (a claim walk's pages);
	// ProvEpoch: an IMAP folder's UIDVALIDITY changes during an evidence
	// call (the fourth review of #310).
	StoreSlowRead, ProvEpoch int
}

// simSlow is what stays slow for a whole life: every provider call answers
// in Pace (14 to 24 seconds, under CallTimeout); StoreSlow per mille of the
// store's reads answer in 1 to 12 seconds, and StoreBlock per mille never,
// until their deadline; an IMAP server's enumeration pages hold at most
// Slice UIDs, so a reset's enumeration takes many pages that an outage can
// cut apart.
type simSlow struct {
	Pace                         time.Duration
	StoreSlow, StoreBlock, Slice int
	// Command is a slow IMAP server's time a command (2 to 6 seconds,
	// within IMAPSlowestCommand): each call costs its commands, and one
	// past providers.CallTimeout is a timeout, as the real adapter's (the
	// sixth review's U1, which one latency a call could not find). Over,
	// when set, is the time a command while the faults last, past the
	// limit (8 to 12 seconds): no session opens, every poll is told as a
	// failure, nothing is lost, and the life recovers once it is over.
	Command, Over time.Duration
}

// simStep is one change of the world.
type simStep struct {
	At time.Duration
	Op string
	// N names a message; S and T a place, a folder or an enclave; D a date
	// mode, a count or minutes; F a message's flags.
	N    int
	S, T string
	D, F int
	// Added: a step a later model of the simulator added (the seventh
	// review's: folders out and back in minutes, a reconnection while
	// calls are under way, many folders); a pinned life plays without.
	Added bool `json:",omitempty"`
}

// Date modes.
const (
	dNow = iota
	dBackdated
	dOld
	dNone
	dFuture
	dHistory
)

// Flags of a message.
const (
	fLarge = 1 << iota
	fComplex
	fUnreadable2
	fUnreadableAll
	fUnreadable3
)

func (s simStep) String() string {
	var parts []string
	parts = append(parts, fmt.Sprintf("At: %s", goDuration(s.At)), fmt.Sprintf("Op: %q", s.Op))
	if s.N != 0 {
		parts = append(parts, fmt.Sprintf("N: %d", s.N))
	}
	if s.S != "" {
		parts = append(parts, fmt.Sprintf("S: %q", s.S))
	}
	if s.T != "" {
		parts = append(parts, fmt.Sprintf("T: %q", s.T))
	}
	if s.D != 0 {
		parts = append(parts, fmt.Sprintf("D: %d", s.D))
	}
	if s.F != 0 {
		parts = append(parts, fmt.Sprintf("F: %d", s.F))
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

func goDuration(d time.Duration) string {
	switch {
	case d == 0:
		return "0"
	case d%time.Minute == 0:
		return fmt.Sprintf("%d * time.Minute", d/time.Minute)
	case d%time.Second == 0:
		return fmt.Sprintf("%d * time.Second", d/time.Second)
	}
	return fmt.Sprintf("time.Duration(%d)", d)
}

// Go is the script as a Go literal, to pin as a test.
func (sc *simScript) Go() string {
	var b strings.Builder
	fmt.Fprintf(&b, "&simScript{\n\tSeed: %d, Kind: %q, HistoryDays: %d, RetentionDays: %d, Unlabelled: %d, PassEvery: %s,\n", sc.Seed, sc.Kind, sc.HistoryDays, sc.RetentionDays, sc.Unlabelled, goDuration(sc.PassEvery))
	fmt.Fprintf(&b, "\tFaults: %#v,\n", sc.Faults)
	if sc.Slow != (simSlow{}) {
		fmt.Fprintf(&b, "\tSlow: %#v,\n", sc.Slow)
	}
	fmt.Fprintf(&b, "\tFaultsFor: %s, Settle: %s,\n", goDuration(sc.FaultsFor), goDuration(sc.Settle))
	b.WriteString("\tHistory: []simStep{\n")
	for _, s := range sc.History {
		fmt.Fprintf(&b, "\t\t%s,\n", s)
	}
	b.WriteString("\t},\n\tSteps: []simStep{\n")
	for _, s := range sc.Steps {
		fmt.Fprintf(&b, "\t\t%s,\n", s)
	}
	b.WriteString("\t},\n}")
	return strings.ReplaceAll(b.String(), "providersync_test.", "")
}

func (sc *simScript) clone() *simScript {
	c := *sc
	c.History = slices.Clone(sc.History)
	c.Steps = slices.Clone(sc.Steps)
	return &c
}

// ---- the generator ----

// simPlaces are the places a kind's message can be put, the included ones
// first.
func simPlaces(kind contracts.MailboxKind) (included, excluded []string) {
	switch kind {
	case contracts.MailboxGmail:
		return []string{"inbox", "archive", "starred", "label", "important", "sentinbox"}, []string{"spam", "trash", "sent", "draft"}
	case contracts.MailboxOutlook:
		// Eight links below the root, MaxFolderDepth, under a folder of
		// the person's and under junk (the fifth review of #310, S2).
		return []string{"inbox", "archive", "f1", "f2", "f1/sub", "f1/a/b/c/d/e/f/g"}, []string{"junk", "deleted", "sent", "drafts", "junk/sub", "junk/s/t/u/v/w/x/y"}
	}
	return []string{"INBOX", "Archive", "F1", "F2", "F1/Sub"}, []string{"Junk", "Trash", "Sent", "Drafts", "Junk/Sub"}
}

// generate makes a life from a seed.
func generate(seed uint64, kind contracts.MailboxKind, size int) *simScript {
	g := rand.New(rand.NewPCG(seed, seed^0x1fe))
	sc := &simScript{Seed: seed, Kind: kind, HistoryDays: []int{0, 30, 90}[g.IntN(3)], RetentionDays: []int{30, 90, 365}[g.IntN(3)], PassEvery: time.Duration(15+g.IntN(46)) * time.Second, Settle: 6 * time.Hour}
	if kind == contracts.MailboxGmail {
		sc.Unlabelled = g.IntN(5)
	}
	if g.IntN(4) > 0 {
		sc.Faults = simFaultRates{
			StoreFail: g.IntN(40), StoreLost: g.IntN(40), StoreSlow: g.IntN(20), StoreNever: g.IntN(8),
			ProvThrottle: g.IntN(30), ProvFail: g.IntN(40), ProvSlow: g.IntN(30), ProvNever: g.IntN(8), ProvPage: g.IntN(60), ProvNone: g.IntN(60),
			StoreSlowRead: g.IntN(60), ProvEpoch: g.IntN(40),
		}
	}
	if g.IntN(5) == 0 {
		// A slow life: Graph and IMAP answering in 14 to 24 seconds a
		// call, the store's reads in seconds, some held to their deadline,
		// to the end; its mail is copied within the settle all the same.
		sc.Slow = simSlow{Pace: time.Duration(14+g.IntN(11)) * time.Second, StoreSlow: 20 + g.IntN(130), StoreBlock: g.IntN(6)}
		// Its reconciliations and checks take a call or two a claim, at
		// two or three calls a step: a day to settle, not six hours.
		sc.Settle = 24 * time.Hour
	}
	if kind == contracts.MailboxIMAP && g.IntN(3) == 0 {
		sc.Slow.Slice = 1 + g.IntN(3)
	}
	inc, exc := simPlaces(kind)
	n := 0
	flags := func() int {
		switch g.IntN(40) {
		case 0:
			return fLarge
		case 1:
			return fComplex
		case 2:
			return fUnreadable2
		case 3:
			return fUnreadableAll
		}
		return 0
	}
	folderOps := kind != contracts.MailboxGmail
	// The mail there before connecting.
	for range g.IntN(size/2 + 1) {
		n++
		place := inc[g.IntN(len(inc))]
		if g.IntN(4) == 0 {
			place = exc[g.IntN(len(exc))]
		}
		d := []int{dHistory, dHistory, dOld, dNone, dFuture, dBackdated}[g.IntN(6)]
		sc.History = append(sc.History, simStep{Op: "add", N: n, S: place, D: d, F: flags()})
	}
	at := time.Duration(0)
	steps := size + g.IntN(size)
	life := time.Duration(1+g.IntN(4)) * time.Hour
	sc.FaultsFor = life + time.Duration(g.IntN(60))*time.Minute
	enclaves := 2
	var recent []int
	for range steps {
		at += time.Duration(g.Int64N(int64(life) / int64(steps) * 2))
		pick := func() int {
			if n == 0 {
				return 1
			}
			// Half the time one of the messages the life touched last, so
			// that one message lives through several changes in a row.
			if len(recent) > 0 && g.IntN(2) == 0 {
				return recent[g.IntN(len(recent))]
			}
			return 1 + g.IntN(n)
		}
		var s simStep
		switch r := g.IntN(100); {
		case r < 30:
			n++
			place := inc[g.IntN(len(inc))]
			if g.IntN(5) == 0 {
				place = exc[g.IntN(len(exc))]
			}
			d := dNow
			if g.IntN(5) == 0 {
				d = []int{dBackdated, dOld, dNone, dFuture}[g.IntN(4)]
			}
			s = simStep{Op: "add", N: n, S: place, D: d, F: flags()}
		case r < 40:
			s = simStep{Op: "move", N: pick(), S: inc[g.IntN(len(inc))]}
		case r < 48:
			s = simStep{Op: "move", N: pick(), S: exc[g.IntN(len(exc))]}
		case r < 53:
			s = simStep{Op: "restore", N: pick()}
		case r < 60:
			s = simStep{Op: "purge", N: pick()}
		case r < 66:
			s = simStep{Op: "pdelete", N: pick()}
		case r < 70:
			s = simStep{Op: "touch", N: pick()}
		case r < 78 && folderOps:
			s = simFolderStep(g, kind)
		case r < 81:
			s = simStep{Op: "lose", S: []string{"", inc[g.IntN(len(inc))]}[g.IntN(2)]}
		case r < 83:
			s = simStep{Op: "token"}
		case r < 85:
			sc.Steps = append(sc.Steps, simStep{At: at, Op: "revoke"})
			at += time.Duration(5+g.IntN(60)) * time.Minute
			s = simStep{Op: "reconnect"}
		case r < 89:
			e := []string{"A", "B"}[g.IntN(2)]
			s = simStep{Op: "crash", S: e}
			if g.IntN(2) == 0 {
				sc.Steps = append(sc.Steps, simStep{At: at, Op: "crash", S: e})
				at += time.Duration(g.IntN(10)) * time.Minute
				s = simStep{Op: "restart", S: e}
				enclaves++
			}
		case r < 91:
			s = simStep{Op: "outage", D: []int{30, 180, 24 * 60, 3 * 24 * 60}[g.IntN(4)]}
		case r < 92:
			s = simStep{Op: "retention", D: []int{7, 30}[g.IntN(2)]}
		case r < 95:
			// One message's churn: the person deletes its copy here, then
			// it goes to an excluded place there and comes back.
			m := pick()
			sc.Steps = append(sc.Steps, simStep{At: at, Op: "pdelete", N: m})
			at += time.Duration(1+g.IntN(15)) * time.Minute
			sc.Steps = append(sc.Steps, simStep{At: at, Op: "move", N: m, S: exc[g.IntN(len(exc))]})
			at += time.Duration(1+g.IntN(30)) * time.Minute
			s = simStep{Op: "restore", N: m}
		default:
			n++
			s = simStep{Op: "add", N: n, S: inc[0], D: dNow}
		}
		s.At = at
		sc.Steps = append(sc.Steps, s)
		if s.N != 0 {
			recent = append(recent, s.N)
			if len(recent) > 4 {
				recent = recent[1:]
			}
		}
	}
	if kind == contracts.MailboxIMAP && g.IntN(3) == 0 {
		// An enumeration cut between pages for hours, with a date ahead
		// (the fifth review of #310, S1): a message dated three days
		// ahead is copied live, its folder's UIDVALIDITY changes, and the
		// new epoch's enumeration, which refuses it while its date is
		// ahead, is cut by an outage past that date.
		at += time.Duration(1+g.IntN(30)) * time.Minute
		n++
		sc.Steps = append(sc.Steps, simStep{At: at, Op: "add", N: n, S: inc[0], D: dFuture})
		for range 2 + g.IntN(6) {
			n++
			sc.Steps = append(sc.Steps, simStep{At: at, Op: "add", N: n, S: inc[0], D: dNow})
		}
		at += time.Duration(10+g.IntN(30)) * time.Minute
		sc.Steps = append(sc.Steps, simStep{At: at, Op: "lose", S: inc[0]})
		at += time.Duration(1+g.IntN(20)) * time.Minute
		sc.Steps = append(sc.Steps, simStep{At: at, Op: "outage", D: 3*24*60 + g.IntN(24*60)})
		if sc.Slow.Slice == 0 {
			sc.Slow.Slice = 1 + g.IntN(2)
		}
		if sc.Slow.Pace == 0 {
			// Slow, so its pages take steps an outage can fall between.
			sc.Slow.Pace = time.Duration(14+g.IntN(11)) * time.Second
			sc.Settle = 24 * time.Hour
		}
	}
	if g.IntN(12) == 0 {
		sc.Steps = append(sc.Steps, simStep{At: at + time.Duration(g.IntN(30))*time.Minute, Op: "disconnect"})
	}
	if kind == contracts.MailboxIMAP && sc.Slow.Pace > 0 {
		// Drawn last, so every earlier draw of a seed is unchanged.
		sc.Slow.Command = time.Duration(2+g.IntN(5)) * time.Second
		if g.IntN(4) == 0 {
			sc.Slow.Over = time.Duration(8+g.IntN(5)) * time.Second
		}
	}
	addLater(g, sc, kind, at)
	return sc
}

// addLater adds, after every earlier draw, the later models' steps
// (Added): a folder of the person's moved out of the included places and
// back within minutes while mail arrives in it (the sixth review's U2, U10
// and U11 lived there), a reconnection while the mailbox's calls are under
// way (U5, V3), and, for Graph, many folders, which a slow store's reads
// make long to list (U3, V1).
func addLater(g *rand.Rand, sc *simScript, kind contracts.MailboxKind, end time.Duration) {
	if kind == contracts.MailboxGmail || end <= time.Hour {
		return
	}
	var add []simStep
	for i := range g.IntN(3) {
		at := 30*time.Minute + time.Duration(g.Int64N(int64(end-time.Hour)))
		n := 900 + i
		if kind == contracts.MailboxOutlook {
			f := []string{"f1", "f2"}[g.IntN(2)]
			out := []string{"junk", "deleted"}[g.IntN(2)]
			add = append(add,
				simStep{At: at, Op: "fadd", S: f, T: "inbox", Added: true},
				simStep{At: at + time.Minute, Op: "add", N: n, S: f, D: dNow, Added: true},
				simStep{At: at + time.Duration(2+g.IntN(4))*time.Minute, Op: "fmove", S: f, T: out, Added: true},
				simStep{At: at + time.Duration(7+g.IntN(8))*time.Minute, Op: "fmove", S: f, T: "inbox", Added: true})
		} else {
			f := []string{"F1", "F2"}[g.IntN(2)]
			add = append(add,
				simStep{At: at, Op: "fadd", S: f, T: "", Added: true},
				simStep{At: at + time.Minute, Op: "add", N: n, S: f, D: dNow, Added: true},
				simStep{At: at + time.Duration(2+g.IntN(4))*time.Minute, Op: "frole", S: f, T: `\Junk`, Added: true},
				simStep{At: at + time.Duration(7+g.IntN(8))*time.Minute, Op: "frole", S: f, T: "", Added: true})
		}
	}
	if g.IntN(4) == 0 {
		add = append(add, simStep{At: 20*time.Minute + time.Duration(g.Int64N(int64(end))), Op: "reconnect", Added: true})
	}
	if kind == contracts.MailboxOutlook && g.IntN(6) == 0 && sc.Slow.Pace == 0 {
		// Not in a slow life: a hundred folders at 14 to 24 seconds a call
		// is past the stated cost of the slow lives (twenty-odd folders),
		// a question for the owner, not a finding.
		add = append(add, simStep{At: time.Minute, Op: "folders", D: 40 + g.IntN(60), Added: true})
	}
	sc.Steps = append(sc.Steps, add...)
	sort.SliceStable(sc.Steps, func(i, j int) bool { return sc.Steps[i].At < sc.Steps[j].At })
}

// withoutLater is sc as it was pinned: no later model's steps or slowness.
func withoutLater(sc *simScript) *simScript {
	out := *sc
	out.Slow.Command, out.Slow.Over = 0, 0
	out.Steps = slices.DeleteFunc(slices.Clone(sc.Steps), func(s simStep) bool { return s.Added })
	return &out
}

func simFolderStep(g *rand.Rand, kind contracts.MailboxKind) simStep {
	if kind == contracts.MailboxOutlook {
		names := []string{"f1", "f2", "f1/sub", "junk/sub", "f3"}
		parents := []string{"", "f1", "f2", "junk", "deleted", "inbox"}
		switch g.IntN(5) {
		case 0, 1:
			return simStep{Op: "fadd", S: names[g.IntN(len(names))], T: parents[g.IntN(len(parents))]}
		case 2:
			return simStep{Op: "fmove", S: names[g.IntN(len(names))], T: parents[g.IntN(len(parents))]}
		case 3:
			return simStep{Op: "fdel", S: names[g.IntN(len(names))]}
		default:
			return simStep{Op: "fpurge", S: names[g.IntN(len(names))]}
		}
	}
	names := []string{"F1", "F2", "F1/Sub", "F3", "Junk/Sub"}
	switch g.IntN(5) {
	case 0, 1:
		return simStep{Op: "fadd", S: names[g.IntN(len(names))], T: []string{"", "", `\Junk`, `\Archive`}[g.IntN(4)]}
	case 2:
		return simStep{Op: "fmove", S: names[g.IntN(len(names))], T: names[g.IntN(len(names))]}
	case 3:
		return simStep{Op: "fdel", S: names[g.IntN(len(names))]}
	default:
		return simStep{Op: "frole", S: names[g.IntN(len(names))], T: []string{"", `\Junk`, `\Trash`, `\Archive`}[g.IntN(4)]}
	}
}

// ---- playing a step ----

// dateOf is a date mode's date for a message arriving now.
func (r *simRun) dateOf(d int) time.Time {
	now := time.Now().UTC().Truncate(time.Second)
	h := r.script.HistoryDays
	switch d {
	case dBackdated:
		return now.AddDate(0, 0, -2)
	case dOld:
		return now.AddDate(0, 0, -(h + 20))
	case dNone:
		return time.Time{}
	case dFuture:
		return now.AddDate(0, 0, 3)
	case dHistory:
		if h == 0 {
			return now.AddDate(0, 0, -1)
		}
		return now.AddDate(0, 0, -1-h/3)
	}
	return now
}

func (r *simRun) newMsg(s simStep) simNewMsg {
	m := simNewMsg{n: s.N, date: r.dateOf(s.D), large: s.F&fLarge != 0, complex: s.F&fComplex != 0}
	switch {
	case s.F&fUnreadableAll != 0:
		m.unreadable = -1
	case s.F&fUnreadable3 != 0:
		m.unreadable = 3
	case s.F&fUnreadable2 != 0:
		m.unreadable = 2
	}
	return m
}

// gmailLabels are a place's labels.
func gmailLabels(place string) []string {
	return map[string][]string{
		"inbox": {"INBOX", "UNREAD"}, "archive": nil, "starred": {"INBOX", "STARRED"}, "label": {"Label_7"},
		"important": {"IMPORTANT", "CATEGORY_UPDATES"}, "sentinbox": {"SENT", "INBOX"}, "spam": {"SPAM"}, "trash": {"TRASH"},
		"sent": {"SENT"}, "draft": {"DRAFT"},
	}[place]
}

// graphFolder is a script's Graph folder name as the provider's id, made
// on first use under its parent when it is one of the person's.
func (r *simRun) graphFolder(name string) string {
	switch name {
	case "inbox", "":
		return gInbox
	case "archive":
		return gArchive
	case "junk":
		return gJunk
	case "deleted":
		return gDeleted
	case "sent":
		return gSent
	case "drafts":
		return gDrafts
	}
	if id, ok := r.gnames[name]; ok && !r.prov.graphGone(id) {
		return id
	}
	// A name whose folder is gone is made again: Graph makes no folder
	// under one that is gone (a message put in a nested place under a
	// purged folder otherwise lived in a folder no ancestry reaches).
	parent := ""
	if i := strings.LastIndex(name, "/"); i >= 0 {
		parent = r.graphFolder(name[:i])
	}
	return r.graphFolderAt(name, parent)
}

func (r *simRun) graphFolderAt(name, parent string) string {
	if parent == "" {
		parent = r.graphRoot()
	}
	id := r.prov.graphFolderAdd(parent)
	r.gnames[name] = id
	return id
}

// graphRoot: the person's top folders sit beside the well-known ones,
// under the mailbox's root, which the played provider leaves empty.
func (r *simRun) graphRoot() string { return "" }

// imapFolder makes a script's IMAP folder when it is not there.
func (r *simRun) imapFolder(name string) string {
	r.prov.mu.Lock()
	f := r.prov.ifold[name]
	r.prov.mu.Unlock()
	if f == nil || f.gone {
		role := ""
		if strings.HasPrefix(name, "Junk/") {
			role = ""
		}
		r.prov.imapFolderAdd(name, role)
	}
	return name
}

// whereIs is where message n is now: its id, or its IMAP folder and UID.
func (r *simRun) whereIs(n int) (id, folder string, uid uint32) {
	p := r.prov
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, k := range sortedMapKeys(p.msgs) {
		if m := p.msgs[k]; m.n == n && !m.deleted {
			return k, "", 0
		}
	}
	for _, name := range sortedMapKeys(p.ifold) {
		f := p.ifold[name]
		if f.gone {
			continue
		}
		for _, u := range sortedUIDKeys(f.msgs) {
			if f.msgs[u].n == n {
				return "", name, u
			}
		}
	}
	return "", "", 0
}

// apply plays one step.
func (r *simRun) apply(s simStep) {
	if strings.HasPrefix(s.Op, "f") || s.Op == "lose" {
		r.oracle.folderStep = time.Now()
	}
	r.logf("step %s", s)
	r.stats["step_"+s.Op]++
	kind := r.script.Kind
	switch s.Op {
	case "add":
		m := r.newMsg(s)
		switch kind {
		case contracts.MailboxGmail:
			r.prov.gmailAdd(m, gmailLabels(s.S), r.rng.IntN(4) < r.script.Unlabelled)
		case contracts.MailboxOutlook:
			r.prov.graphAdd(m, r.graphFolder(s.S))
		default:
			r.prov.imapAdd(m, r.imapFolder(s.S))
		}
	case "move":
		id, folder, uid := r.whereIs(s.N)
		switch {
		case kind == contracts.MailboxGmail && id != "":
			r.prov.gmailRelabel(id, gmailLabels(s.S), r.rng.IntN(4) < r.script.Unlabelled)
		case kind == contracts.MailboxOutlook && id != "":
			r.prov.graphMove(id, r.graphFolder(s.S))
		case folder != "":
			r.prov.imapMove(folder, uid, r.imapFolder(s.S))
		}
	case "restore":
		id, folder, uid := r.whereIs(s.N)
		inc, _ := simPlaces(kind)
		switch {
		case kind == contracts.MailboxGmail && id != "":
			r.prov.gmailRelabel(id, gmailLabels(inc[0]), r.rng.IntN(4) < r.script.Unlabelled)
		case kind == contracts.MailboxOutlook && id != "":
			r.prov.graphMove(id, gInbox)
		case folder != "":
			r.prov.imapMove(folder, uid, "INBOX")
		}
	case "purge":
		id, folder, uid := r.whereIs(s.N)
		switch {
		case kind == contracts.MailboxGmail && id != "":
			r.prov.gmailDelete(id)
		case kind == contracts.MailboxOutlook && id != "":
			r.prov.graphDelete(id)
		case folder != "":
			r.prov.imapExpunge(folder, uid)
		}
	case "touch":
		id, _, _ := r.whereIs(s.N)
		if id == "" {
			break
		}
		if kind == contracts.MailboxGmail {
			r.prov.mu.Lock()
			labels := slices.Clone(r.prov.msgs[id].labels)
			r.prov.mu.Unlock()
			if i := slices.Index(labels, "UNREAD"); i >= 0 {
				labels = slices.Delete(labels, i, i+1)
			} else {
				labels = append(labels, "UNREAD")
			}
			r.prov.gmailRelabel(id, labels, r.rng.IntN(4) < r.script.Unlabelled)
		} else {
			r.prov.graphTouch(id)
		}
	case "fadd":
		if kind == contracts.MailboxOutlook {
			if _, ok := r.gnames[s.S]; !ok {
				parent := ""
				if s.T != "" {
					parent = r.graphFolder(s.T)
				}
				r.graphFolderAt(s.S, parent)
			}
		} else {
			r.prov.imapFolderAdd(s.S, s.T)
		}
	case "fmove":
		if kind == contracts.MailboxOutlook {
			if id, ok := r.gnames[s.S]; ok {
				parent := r.graphRoot()
				if s.T != "" {
					parent = r.graphFolder(s.T)
				}
				r.prov.graphFolderMove(id, parent)
			}
		} else {
			r.prov.imapRename(s.S, s.T)
		}
	case "fdel":
		if kind == contracts.MailboxOutlook {
			if id, ok := r.gnames[s.S]; ok {
				r.prov.graphFolderMove(id, gDeleted)
			}
		} else {
			r.prov.imapDelete(s.S)
		}
	case "fpurge":
		if kind == contracts.MailboxOutlook {
			if id, ok := r.gnames[s.S]; ok {
				r.prov.graphFolderPurge(id)
			}
		} else {
			r.prov.imapDelete(s.S)
		}
	case "frole":
		r.prov.imapRole(s.S, s.T)
	case "lose":
		switch kind {
		case contracts.MailboxGmail:
			r.prov.gmailLose()
		case contracts.MailboxOutlook:
			if s.S == "" {
				for _, f := range []string{"inbox", "archive", "f1", "f2", "f1/sub"} {
					if id, ok := r.gnames[f]; ok || f == "inbox" || f == "archive" {
						if !ok {
							id = r.graphFolder(f)
						}
						r.prov.graphExpire(id)
					}
				}
			} else if id, ok := r.gnames[s.S]; ok || s.S == "inbox" || s.S == "archive" {
				if !ok {
					id = r.graphFolder(s.S)
				}
				r.prov.graphExpire(id)
			}
		default:
			if s.S == "" {
				for _, name := range sortedMapKeys(r.prov.ifold) {
					r.prov.imapRevalidate(name)
				}
			} else {
				r.prov.imapRevalidate(s.S)
			}
		}
	case "token":
		r.prov.mu.Lock()
		r.prov.tokenGen++
		r.prov.mu.Unlock()
	case "revoke":
		if kind == contracts.MailboxIMAP {
			r.prov.mu.Lock()
			r.prov.authFail = true
			r.prov.mu.Unlock()
		} else {
			r.tokens.mu.Lock()
			r.tokens.gone = true
			r.tokens.mu.Unlock()
		}
	case "folders":
		// Many folders of the person's, empty, under the inbox.
		for i := range s.D {
			r.graphFolderAt(fmt.Sprintf("many/%d", i), r.graphFolder("inbox"))
		}
	case "reconnect":
		r.prov.mu.Lock()
		r.prov.authFail = false
		r.prov.mu.Unlock()
		r.tokens.mu.Lock()
		r.tokens.gone = false
		r.tokens.mu.Unlock()
		r.reconnect()
	case "pdelete":
		r.personDelete(s.N)
	case "crash", "stop":
		for _, e := range r.live() {
			if enclaveOf(e.name) == s.S || strings.HasPrefix(e.name, s.S) {
				r.stopEnclave(e, s.Op == "crash")
			}
		}
	case "restart":
		r.gen++
		r.startEnclave(fmt.Sprintf("%s%d", s.S, r.gen))
	case "outage":
		for _, e := range r.live() {
			r.stopEnclave(e, true)
		}
		r.waitStopped()
		r.idle(time.Duration(s.D) * time.Minute)
		r.gen++
		r.startEnclave(fmt.Sprintf("A%d", r.gen))
		r.startEnclave(fmt.Sprintf("B%d", r.gen))
	case "retention":
		days := s.D
		id := r.mailbox
		if b := r.oracle.readBox(); b != nil {
			// The retention in force until now: a step that read the
			// mailbox before the change decides on it (retentionDecided).
			r.oracle.retentionBefore = append(r.oracle.retentionBefore, simRetention{at: time.Now(), days: b.RetentionDays})
		}
		r.personDo("retention", func(ctx context.Context) error {
			_, err := r.web().Update(ctx, simCaller(), id, contracts.MailboxUpdate{RetentionDays: &days})
			return err
		})
	case "disconnect":
		id := r.mailbox
		r.personDo("disconnect", func(ctx context.Context) error {
			var err error
			for range 10 {
				if err = simAttempt(ctx, func(ctx context.Context) error { return r.web().Disconnect(ctx, simCaller(), id) }); err == nil {
					return nil
				}
				time.Sleep(5 * time.Second)
			}
			return err
		})
	}
}

// simAttempt is one of the person's requests, under its own deadline.
func simAttempt(ctx context.Context, f func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return f(ctx)
}

// web is the service that answers the person's requests: the first live
// enclave's.
func (r *simRun) web() *mailboxes.Service {
	if l := r.live(); len(l) > 0 {
		return l[0].mb
	}
	return r.enclaves[len(r.enclaves)-1].mb
}

// waitStopped lets every stopped enclave's goroutines end.
func (r *simRun) waitStopped() {
	for {
		running := false
		for _, e := range r.enclaves {
			select {
			case <-e.done:
			default:
				running = true
			}
		}
		if !running {
			return
		}
		ws := r.sched.quiet()
		r.oracle.observe()
		for _, w := range ws {
			if w.actor == "P" {
				r.sched.release(w, simFate{})
			} else {
				r.sched.release(w, simFate{never: true})
			}
		}
		if len(ws) == 0 {
			t := time.NewTimer(time.Minute)
			select {
			case <-t.C:
			case <-r.sched.wake:
				t.Stop()
			}
		}
	}
}

// idle lets d pass with no enclave running (the person's actions still
// run).
func (r *simRun) idle(d time.Duration) {
	until := time.Now().Add(d)
	for time.Now().Before(until) {
		ws := r.sched.quiet()
		r.oracle.observe()
		for _, w := range ws {
			r.sched.release(w, simFate{})
		}
		if len(ws) == 0 {
			t := time.NewTimer(time.Until(until))
			select {
			case <-t.C:
			case <-r.sched.wake:
				t.Stop()
			}
		}
	}
}

// reconnect: the person connects the mailbox again (the grant mended).
func (r *simRun) reconnect() {
	id := r.mailbox
	rc := mailboxes.Reconnection{Subject: r.subject(), Scopes: r.grant().Scopes, Standing: func(context.Context) error { return nil }}
	if r.script.Kind == contracts.MailboxIMAP {
		rc.AppPassword = providers.NewSecret(simIMAPPass)
	} else {
		rc.RefreshToken = providers.NewSecret("1//sim-refresh-again")
	}
	r.personDo("reconnect", func(ctx context.Context) error {
		var err error
		for range 10 {
			if err = simAttempt(ctx, func(ctx context.Context) error {
				_, err := r.web().ReconnectProvider(ctx, simCaller(), id, rc)
				return err
			}); err == nil {
				return nil
			}
			time.Sleep(5 * time.Second)
		}
		return err
	})
}

// personDelete: the person deletes, here, the copies of message n.
func (r *simRun) personDelete(n int) {
	var ids []string
	for msg, it := range r.oracle.items {
		if !it.visible {
			continue
		}
		if oc := r.prov.occOf(it.occ); oc != nil && oc.n == n {
			ids = append(ids, msg)
		}
	}
	if len(ids) == 0 {
		return
	}
	slices.Sort(ids)
	id := r.mailbox
	r.personDo("delete", func(ctx context.Context) error {
		var err error
		for range 5 {
			err = simAttempt(ctx, func(ctx context.Context) error {
				box, err := r.web().Open(ctx, simCaller(), id, mailboxes.AccessDeleteMessages)
				if err != nil {
					return err
				}
				_, err = inbox.NewReaderAt(r.st, time.Now).Delete(ctx, box, ids)
				return err
			})
			if err == nil {
				return nil
			}
			time.Sleep(3 * time.Second)
		}
		return err
	})
}

func (r *simRun) subject() providers.Subject {
	switch r.script.Kind {
	case contracts.MailboxOutlook:
		return providers.Subject{Kind: contracts.MailboxOutlook, Tenant: "tid-sim", Object: "oid-sim"}
	case contracts.MailboxIMAP:
		return providers.Subject{Kind: contracts.MailboxIMAP, Host: simIMAPHost, ID: strings.ToLower(simIMAPUser)}
	}
	return providers.Subject{Kind: contracts.MailboxGmail, ID: "google-sub-sim"}
}

func (r *simRun) grant() mailboxes.Grant {
	switch r.script.Kind {
	case contracts.MailboxIMAP:
		return mailboxes.Grant{IMAP: &providers.IMAPAccount{Host: simIMAPHost, Username: simIMAPUser, AppPassword: providers.NewSecret(simIMAPPass)}, GrantedAt: time.Now()}
	case contracts.MailboxOutlook:
		return mailboxes.Grant{RefreshToken: providers.NewSecret("M.sim-refresh"), Scopes: []string{"mail.read"}, GrantedAt: time.Now()}
	}
	return mailboxes.Grant{RefreshToken: providers.NewSecret("1//sim-refresh"), Scopes: []string{"https://www.googleapis.com/auth/gmail.readonly"}, GrantedAt: time.Now()}
}

// connect makes the mailbox (the person's connect, with no faults: the
// life starts from a made mailbox).
func (r *simRun) connect() {
	n := mailboxes.NewProvider{
		Kind: r.script.Kind, Subject: r.subject(), HistoryDays: r.script.HistoryDays, Label: "Mail", Grant: r.grant(),
		Standing: func(context.Context) error { return nil },
	}
	if r.script.Kind == contracts.MailboxGmail {
		n.Baseline = func(context.Context) (uint64, error) {
			r.prov.mu.Lock()
			defer r.prov.mu.Unlock()
			return r.prov.seq, nil
		}
	}
	done := make(chan error, 1)
	r.personDo("connect", func(ctx context.Context) error {
		m, err := r.web().ConnectProvider(ctx, simCaller(), n)
		if err == nil {
			r.mailbox = m.ID
			if r.script.RetentionDays != 0 {
				days := r.script.RetentionDays
				_, err = r.web().Update(ctx, simCaller(), m.ID, contracts.MailboxUpdate{RetentionDays: &days})
			}
		}
		done <- err
		return err
	})
	for {
		ws := r.sched.quiet()
		select {
		case err := <-done:
			if err != nil {
				r.t.Fatalf("connect: %v", err)
			}
			return
		default:
		}
		for _, w := range ws {
			r.sched.release(w, simFate{})
		}
		if len(ws) == 0 {
			t := time.NewTimer(time.Second)
			select {
			case <-t.C:
			case <-r.sched.wake:
				t.Stop()
			}
		}
	}
}

// probe adds a message dated now to the included place and checks, after
// PollEvery, its jitter, a pass and a margin, that the person holds it,
// unless the mailbox is not polled for a reason the record names (ended,
// its grant broken).
func (r *simRun) probe() {
	if r.mailbox == "" || r.oracle.ended() || len(r.live()) == 0 {
		return
	}
	if r.script.Slow.Pace > 0 {
		// A slow life's faults last (store reads held to their deadline):
		// the probe begins once a poll has succeeded since the faults
		// stopped (Gmail 10746: a schedule with no failure counted was not
		// yet due), so the backoff a streak from before them earns is no
		// part of its bound (Gmail 3429: the first poll after the fleet
		// came back failed on a held read, and the streak waited an hour).
		// Its bound, from the record: a held lease taken over (LeaseFor),
		// the deep pass that reaches a due minute past ScanBack
		// (DeepEvery), a poll's interval and jitter, and past them the
		// backoff the life has earned (BackoffUntil, as the schedule says
		// at each look). Past it, no poll succeeding is a finding.
		healthy := false
		base := providersync.LeaseFor + providersync.DeepEvery + providersync.PollEvery + providersync.PollJitter
		// The schedule is read again after the last play (IMAP 17739: a
		// poll failing during it earned the next minute's backoff, which
		// the bound read before it did not see).
		for end := time.Now().Add(base); !r.oracle.stop(); {
			sc, err := r.live()[0].eng.ScheduleOf(context.Background(), r.mailbox)
			if err == nil && sc.Failures == 0 && !sc.LastOK.Before(r.faultsEnd) {
				healthy = true
				break
			}
			if err == nil {
				if earned := sc.BackoffUntil.Add(providersync.PollEvery + providersync.PollJitter); earned.After(end) {
					end = earned
				}
			}
			if !time.Now().Before(end) {
				break
			}
			r.play(time.Now().Add(providersync.PollEvery))
			if len(r.live()) == 0 {
				return
			}
		}
		if !healthy && r.grantBroken() {
			// Not polled for a reason the record names: it needs the
			// person's reauthorisation.
			r.oracle.gap("probe_grant_broken")
			return
		}
		if !healthy && !r.oracle.stop() {
			// No poll succeeded within its bound: a finding, never a probe
			// that waits in silence.
			r.stats["probe_never_healthy"]++
			r.oracle.fail("slow", "P3", "no poll succeeded within its bound after the faults stopped")
			return
		}
	}
	r.msgN = 100000
	s := simStep{Op: "add", N: r.msgN, S: map[contracts.MailboxKind]string{contracts.MailboxGmail: "inbox", contracts.MailboxOutlook: "inbox", contracts.MailboxIMAP: "INBOX"}[r.script.Kind]}
	r.apply(s)
	r.oracle.afterWorld()
	// The first poll after the probe, a pass and its step; and, for Graph,
	// that poll's rotation up to the inbox, which may begin with a walk of
	// every folder (an enclave whose walk went stale walks again, D30):
	// the folder count is the life's (6f, Outlook 65997: 118 folders at 1.5
	// seconds a call, a walk and the deltas before the inbox, copied at
	// 8 min 59 s against 8 min 30 s).
	bound := providersync.PollEvery + providersync.PollJitter + 3*time.Minute + r.probeRotation()
	if r.script.Slow.Pace > 0 {
		// A slow life's bound, computed from the life (slowProbe).
		bound = r.slowProbe()
		r.stats["probe_bound_min"] = int(bound / time.Minute)
	}
	held := func() bool {
		for _, it := range r.oracle.items {
			if oc := r.prov.occOf(it.occ); oc != nil && oc.n == r.msgN && it.visible {
				return true
			}
		}
		return false
	}
	began := time.Now()
	if r.script.Slow.Pace == 0 {
		r.play(began.Add(bound))
		if r.oracle.stop() {
			return
		}
	}
	for time.Since(began) < bound && !held() {
		next := time.Now().Add(providersync.PollEvery)
		if end := began.Add(bound); end.Before(next) {
			next = end
		}
		r.play(next)
		if r.oracle.stop() {
			// The life ended early on a finding: no bound to judge.
			return
		}
	}
	if held() {
		r.stats[fmt.Sprintf("probe_polls_%02d", int(time.Since(began)/providersync.PollEvery))]++
		return
	}
	if r.grantBroken() {
		r.oracle.gap("probe_grant_broken")
		return
	}
	if r.script.Slow.Pace == 0 && r.probeCut() {
		// The record's stated cost (the owner's ruling on Outlook 13770):
		// an import whose claim was written and then cut by its step's
		// deadline before its body waits ClaimStale and is taken over by
		// the next poll. Its bound: the first poll (PollEvery, its jitter,
		// a pass), the next one after it (PollEvery and its jitter, past
		// ClaimStale), that poll's rotation up to the probe's folder
		// (probeRotation), and that poll's step.
		rotation := r.probeRotation()
		r.stats["probe_rotation_s"] = int(rotation / time.Second)
		cutBound := 2*(providersync.PollEvery+providersync.PollJitter) + r.script.PassEvery + rotation + mailboxes.IngestDeadline
		for time.Since(began) < cutBound && !held() && !r.oracle.stop() {
			r.play(time.Now().Add(min(providersync.PollEvery, time.Until(began.Add(cutBound)))))
		}
		n := r.probeImports()
		r.stats[fmt.Sprintf("probe_imports_%d", n)]++
		if n > 2 {
			// The stated cost is one take-over: the first poll after
			// ClaimStale copies the import. A take-over cut again is no part
			// of it, however soon the copy came (X10: Outlook 54600 on
			// arm64, 56511 on amd64).
			r.oracle.fail("slow", "P3", "the probe's import, cut by its step's time, was taken over and cut again: its claim was written importing %d times before its copy", n)
			return
		}
		if held() {
			r.oracle.gap("probe_import_cut_by_time")
			r.stats["probe_cut_held_s"] = int(time.Since(began) / time.Second)
			return
		}
		bound = cutBound
	}
	r.oracle.fail("slow", "P3", "a message that arrived on a healthy mailbox two hours after the faults stopped was not copied within %s", bound)
}

// probeImports is how many times the probe's claim was written importing
// before its copy: its first claim, and each take-over.
func (r *simRun) probeImports() int {
	for _, v := range r.oracle.claims {
		if oc := r.prov.occOf(v.occ); oc != nil && oc.n == r.msgN {
			return v.importing
		}
	}
	return 0
}

// probeRotation is the most the poll that takes a cut import over spends
// before its rotation reaches the probe's folder, computed from the life
// (X10: Outlook 54600, 58650 and 58946, fifty to a hundred folders under
// the inbox, missed the cut bound by seconds). Only Graph paces a
// mailbox's calls (GraphMailboxPerMinute); Gmail has no folders to turn
// through, and an IMAP life's few folders at a healthy server's pace fit
// in the step the bound already gives. The poll's work before the folder
// is the record's stated two calls a folder the provider lists (its delta
// and its share of the walk and the listings) at that pace, and each step
// it spans leaves StepCutoff and a call unused. No further poll is
// granted: the record's stated cost copies a cut import at the first poll
// after ClaimStale, and a take-over that is cut again is no part of it.
func (r *simRun) probeRotation() time.Duration {
	if r.script.Kind != contracts.MailboxOutlook {
		return 0
	}
	r.prov.mu.Lock()
	folders := 0
	for _, f := range r.prov.gfold {
		if !f.gone {
			folders++
		}
	}
	r.prov.mu.Unlock()
	pace := time.Minute / providersync.GraphMailboxPerMinute
	work := time.Duration(2*folders) * pace
	room := mailboxes.IngestDeadline - providersync.StepCutoff - pace
	steps := (work + room - 1) / room
	return work + steps*(providersync.StepCutoff+pace)
}

// probeCut says the probe's own claim was written importing, holds no copy,
// and its import was cut by its step's time before its body: since its
// claim was written, no read of its body ended but on a deadline (the
// record of the provider's calls). An import stuck for any other reason (a
// body refused, failed or answered outside its shape) is no such cost.
func (r *simRun) probeCut() bool {
	for _, c := range r.oracle.allClaims() {
		oc := r.prov.occOf(simOccKey(c.Occurrence))
		if oc == nil || oc.n != r.msgN || c.State != mailboxes.ClaimImporting || c.Deleted {
			continue
		}
		for _, raw := range r.prov.rawsSince(c.Occurrence, c.ClaimedAt) {
			if raw.err == nil || !errors.Is(raw.err, context.DeadlineExceeded) && !errors.Is(raw.err, context.Canceled) {
				return false
			}
		}
		return true
	}
	return false
}

// unreadableReads is how many of a message's reads answer outside their
// shape before the engine stops waiting for it: below zero, every one.
func unreadableReads(n int) int {
	if n < 0 {
		return providersync.RawTriesMax
	}
	return min(n, providersync.RawTriesMax)
}

// grantBroken says the mailbox needs the person's reauthorisation because
// the world revoked its grant: it is not polled, for a reason the record
// names. A grant the engine broke on its own excuses nothing.
func (r *simRun) grantBroken() bool {
	b := r.oracle.readBox()
	if b == nil || !r.worldRevoked() {
		return false
	}
	g, err := r.oracle.mb.Grant(context.Background(), *b)
	return err != nil || g.State != mailboxes.GrantOK
}

// worldRevoked says the script's last word on the grant is a revocation
// (an IMAP password changed, an OAuth grant gone), not yet reconnected.
func (r *simRun) worldRevoked() bool {
	r.prov.mu.Lock()
	imap := r.prov.authFail
	r.prov.mu.Unlock()
	r.tokens.mu.Lock()
	oauth := r.tokens.gone
	r.tokens.mu.Unlock()
	return imap || oauth
}

// The work and room of a slow life (the fifth review of #310): its time
// rules are judged once the engine owes nothing, or at a limit computed from
// the life, never at a constant.
//
// A step has IngestDeadline less StepCutoff for calls at the life's pace (an
// IMAP step one fewer, its login); a poll has PollBudget of steps. Each poll
// pays an overhead: a listing of the folders and a live read of each, and
// the reconciliation's turn. What is left reads history at three calls a
// message (its claim's evidence, its body, its parent) and checks a claim at
// one. The limit is the polls that needs, times slowMargin; past
// slowNoRoom the pace leaves no room for history, which the run counts.
const (
	slowMargin = 3
	slowNoRoom = 30 * 24 * time.Hour
)

// slowRoom is a slow life's calls a poll, less a poll's overhead.
func (r *simRun) slowRoom(folders int) (room, perPoll int) {
	perStep := int((mailboxes.IngestDeadline - providersync.StepCutoff) / r.script.Slow.Pace)
	if r.script.Kind == contracts.MailboxIMAP {
		perStep--
	}
	perPoll = perStep * int(providersync.PollBudget/mailboxes.IngestDeadline)
	overhead := 2 + folders
	if r.script.Kind == contracts.MailboxGmail {
		overhead = 2
	}
	return perPoll - overhead, perPoll
}

// settleLimit is how long a slow life may take to settle.
func (r *simRun) settleLimit() time.Duration {
	r.prov.mu.Lock()
	msgs, folders := len(r.prov.msgs), len(r.prov.gfold)+len(r.prov.ifold)
	r.prov.mu.Unlock()
	claims := len(r.oracle.allClaims())
	room, _ := r.slowRoom(folders)
	if room < 1 {
		r.oracle.gap("slow_no_room")
		return slowNoRoom
	}
	work := 3*msgs + claims + 2*folders
	polls := (work + room - 1) / room
	limit := time.Duration(polls*slowMargin)*providersync.PollEvery + 6*time.Hour
	if limit > slowNoRoom {
		r.oracle.gap("slow_no_room")
		return slowNoRoom
	}
	return limit
}

// slowProbe is how long a slow life's probe may take: a rotation of the
// folders' live reads, the history still to read before it (a round of its
// folder lists every message: counted for every message the life holds, at
// three calls each), and its own import, over a poll's room.
func (r *simRun) slowProbe() time.Duration {
	r.prov.mu.Lock()
	folders := len(r.prov.gfold) + len(r.prov.ifold)
	msgs := len(r.prov.msgs)
	// A message whose reads answer outside their shape is read again only
	// once its claim is stale (RawTriesMax, "unreadable"): each read left
	// holds its stream a poll (Gmail 15222: two such messages ahead of the
	// probe in the history).
	retries := 0
	for _, m := range r.prov.msgs {
		retries += unreadableReads(m.unreadable)
	}
	for _, f := range r.prov.ifold {
		msgs += len(f.msgs)
		for _, m := range f.msgs {
			retries += unreadableReads(m.unreadable)
		}
	}
	r.prov.mu.Unlock()
	room, perPoll := r.slowRoom(folders)
	room = max(room, 1)
	polls := (folders + 3*msgs + 3 + room - 1) / room
	if r.script.Kind == contracts.MailboxGmail {
		// Gmail's history is read once a poll and its records one call
		// each, the messages still unread ahead of the probe included.
		polls = (msgs + 3 + perPoll - 1) / perPoll
	}
	return time.Duration((polls+retries)*slowMargin+1) * providersync.PollEvery
}
