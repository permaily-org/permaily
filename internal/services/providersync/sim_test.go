package providersync_test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/cryptotest"
	"testing/synctest"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/services/providersync"
)

// The simulation (docs/testing.md, "The simulation"): seeded lives of whole
// provider mailboxes, two enclaves over one store that fails, answers late
// or loses a write's answer, judged by an oracle derived from ADR 0042.
//
//	go test ./internal/services/providersync -run TestSim          # the short run, fixed seeds
//	PROVIDERSYNC_SIM_SEEDS=2000 PROVIDERSYNC_SIM_PROCS=16 \
//	  go test ./internal/services/providersync -run TestSimLong -timeout 2h
//	PROVIDERSYNC_SIM_SEED=123 PROVIDERSYNC_SIM_KIND=imap go test ... -run TestSimOne -v   # one seed, its trace, shrunk
//
// A seed's whole run is in one testing/synctest bubble and one
// cryptotest.SetGlobalRandom stream, so it is the same every time; the
// long run gets its parallelism from processes, since both are global to
// a test.

// simResult is what a run found.
type simResult struct {
	kind     contracts.MailboxKind
	slow     bool
	findings []simFinding
	gaps     map[string]int
	stats    map[string]int
	trace    uint64
	steps    int
	ties     int
	log      []string
	record   []string
	seam     []string
}

func (r *simResult) failed() bool { return len(r.unknown()) > 0 }

// unknown are the findings no known defect accounts for.
func (r *simResult) unknown() []simFinding {
	var out []simFinding
	for _, f := range r.findings {
		if simKnown(r.slow, f) == "" {
			out = append(out, f)
		}
	}
	return out
}

// simKnown names the defect a finding is a symptom of, when it is one the
// record lists and has not fixed yet, so the run reports it as known.
func simKnown(bool, simFinding) string {
	// None: D1 to D24 are fixed, each pinned with want "".
	return ""
}

// firstRule is the rule of the first finding.
func (r *simResult) firstRule() string {
	if len(r.findings) == 0 {
		return ""
	}
	return r.findings[0].Rule
}

// runSim plays one life and judges it.
func runSim(t *testing.T, sc *simScript, keep bool) *simResult {
	t.Helper()
	cryptotest.SetGlobalRandom(t, sc.Seed)
	// A life holds tens of claims: walked a claim a page, a walk spans
	// steps as a large mailbox's does (R4).
	t.Cleanup(providersync.SetTallyPage(1))
	res := &simResult{kind: sc.Kind, slow: sc.Slow.Pace > 0}
	synctest.Test(t, func(t *testing.T) {
		r := newSimRun(t, sc.clone())
		r.sched.keep = keep
		r.gnames = map[string]string{}
		for _, s := range r.script.History {
			r.apply(s)
		}
		r.oracle.afterWorld()
		r.startEnclave("A")
		r.startEnclave("B")
		r.connect()
		r.script.Start = time.Now()
		r.faultsOn, r.faultsStart = true, time.Now()
		last := time.Duration(0)
		for _, s := range r.script.Steps {
			last = max(last, s.At)
		}
		r.playFaults(r.script.Start.Add(last + time.Minute))
		r.faultsOn, r.faultsEnd = false, time.Now()
		r.overLimitTold()
		if !r.oracle.stop() {
			// Two hours in, every backoff has passed: a message arriving
			// now on a healthy mailbox is copied within a poll (ADR 0042,
			// "Bounds": PollEvery plus one pass).
			r.play(time.Now().Add(2 * time.Hour))
			if r.script.Slow.Pace > 0 && len(r.live()) == 0 {
				// A slow life is probed and settled with an engine running:
				// one with every enclave down would only run out its limit,
				// and copy what it owes after its retention.
				r.gen++
				r.startEnclave(fmt.Sprintf("A%d", r.gen))
			}
			r.probe()
			if r.script.Slow.Pace > 0 {
				// A slow life settles until the engine owes nothing, or
				// until the limit computed from the life (settleLimit).
				limit := r.settleLimit()
				end := time.Now().Add(limit)
				polls := 0
				// Settled: nothing owed, and an hour with no write of a claim
				// or a copy (the hourly passes included).
				w, quietSince := r.oracle.writes, time.Now()
				for time.Now().Before(end) && !r.oracle.stop() {
					r.play(time.Now().Add(providersync.PollEvery))
					polls++
					if r.oracle.writes != w {
						w, quietSince = r.oracle.writes, time.Now()
						continue
					}
					walked, at := r.walkedSinceFolders()
					if walked && at.After(quietSince) {
						quietSince = at
					}
					if walked && time.Since(quietSince) >= time.Hour && r.oracle.wouldSettle() && !r.oracle.foldsOwe() {
						break
					}
				}
				r.stats[fmt.Sprintf("settle_polls_%04d", polls)]++
				if !time.Now().Before(end) {
					// Out of room: the hour after (quiet) says which writes
					// kept it from a quiet hour, and a folder still owing
					// its enumeration or its round is owed.
					r.stats["settle_limit_reached"]++
					if r.oracle.foldsOwe() && !r.grantBroken() {
						r.stats["settle_folds_owed"]++
						r.oracle.fail("owed", "P2", "a folder still owes its enumeration or its round at the settle limit")
					}
				}
			} else {
				r.play(time.Now().Add(r.script.Settle - 2*time.Hour))
			}
			for len(r.live()) == 0 {
				r.gen++
				r.startEnclave(fmt.Sprintf("A%d", r.gen))
				r.play(time.Now().Add(r.script.Settle))
			}
		}
		if until := r.oracle.walkOwedUntil(); !r.oracle.stop() && until.After(time.Now()) && len(r.live()) > 0 {
			// Claims the walk owes (no copy, none due): played on to the
			// bound by which it ends them (6k).
			r.stats["walk_owed_played"]++
			r.play(until.Add(time.Minute))
		}
		if !r.oracle.stop() {
			r.oracle.settled()
			r.oracle.recording = true
			r.play(time.Now().Add(time.Hour))
			r.oracle.recording = false
			r.oracle.quiet(r.oracle.recorded)
		}
		r.shutdown()
		r.prov.mu.Lock()
		res.seam = slices.Clone(r.prov.seamErrors)
		r.prov.mu.Unlock()
		for _, s := range res.seam {
			r.oracle.fail("seam", "P3", "%s", s)
		}
		// The trace is the life's, taken before the dump that follows it:
		// two plays of one failing life print one trace (the ninth review).
		trace := r.sched.trace
		if keep {
			for _, k := range slices.Sorted(maps.Keys(r.oracle.claims)) {
				v := r.oracle.claims[k]
				r.sched.record = append(r.sched.record, fmt.Sprintf("claim %s is %s (%s)", k, r.oracle.name(v.occ), v.state))
			}
		}
		if len(r.oracle.findings) > 0 && r.mailbox != "" && !r.ended {
			r.logf("state: %s", r.oracle.diag())
		}
		// How often one Graph folder's round began from its first page
		// after the faults stopped (6g: Outlook 67628).
		r.prov.mu.Lock()
		for _, at := range r.prov.roundsFrom {
			n := 0
			for _, t := range at {
				if !r.faultsEnd.IsZero() && t.After(r.faultsEnd) {
					n++
				}
			}
			r.stats["rounds_from_start_max"] = max(r.stats["rounds_from_start_max"], n)
		}
		r.prov.mu.Unlock()
		// The engines' own counts of places left unsettled by a step's time
		// (6g: a place read again from nothing at every step).
		for _, en := range r.enclaves {
			r.stats["engine_place_unsettled"] += int(en.eng.Counts()["place_unsettled"])
			r.stats["engine_round_restarted"] += int(en.eng.Counts()["round_restarted"])
		}
		res.findings, res.gaps, res.stats = r.oracle.findings, r.oracle.gaps, r.stats
		res.trace, res.steps, res.ties, res.log, res.record = trace, r.sched.steps, r.sched.ties, r.log, r.sched.record
		for k, v := range r.oracle.personErrs {
			res.stats["person_err "+k] = v
		}
	})
	return res
}

// playFaults plays until until, turning the faults off once FaultsFor has
// passed.
func (r *simRun) playFaults(until time.Time) {
	off := r.script.Start.Add(r.script.FaultsFor)
	if off.Before(until) {
		r.play(off)
		r.faultsOn = false
		r.overLimitTold()
	}
	r.play(until)
}

var simKinds = []contracts.MailboxKind{contracts.MailboxGmail, contracts.MailboxOutlook, contracts.MailboxIMAP}

// simReport is a failing run's account.
func simReport(sc *simScript, res *simResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "seed %d (%s): %d findings\n", sc.Seed, sc.Kind, len(res.findings))
	for _, f := range res.findings {
		known := simKnown(sc.Slow.Pace > 0, f)
		if known != "" {
			known = " (known: " + known + ")"
		}
		fmt.Fprintf(&b, "  %s%s\n", f, known)
	}
	return b.String()
}

// TestSim is the short run: fixed seeds of each kind, a few seconds.
func TestSim(t *testing.T) {
	seeds, size := 6, 24
	if raceOn {
		seeds, size = 1, 16
	}
	for _, kind := range simKinds {
		for i := range seeds {
			seed := uint64(1000*(1+slices.Index(simKinds, kind)) + i)
			t.Run(fmt.Sprintf("%s/%d", kind, seed), func(t *testing.T) {
				sc := generate(seed, kind, size)
				if raceOn {
					// Under -race the played hours cost most: a shorter
					// settle, still past the probe and an hourly pass.
					sc.Settle = 3 * time.Hour
				}
				res := runSim(t, sc, false)
				if res.failed() {
					t.Error(simReport(sc, res))
				} else if len(res.findings) > 0 {
					t.Log(simReport(sc, res))
				}
			})
		}
	}
}

// TestSimDeterministic: one seed played twice decides the same calls in
// the same order.
func TestSimDeterministic(t *testing.T) {
	if raceOn {
		t.Skip("the short run under -race covers the same code; this one is about the seed")
	}
	for _, kind := range simKinds {
		sc := generate(7, kind, 24)
		a := runSim(t, sc, false)
		b := runSim(t, sc, false)
		// Every kind replays exactly: the engine no longer reads its
		// fold# entries in map order (sumFolds went with the counts'
		// ruling), and an enclave's repair and sweep are told apart from
		// its polls (withRole).
		if a.trace != b.trace || a.steps != b.steps {
			t.Errorf("%s: two plays of one seed differ: %x after %d decisions, %x after %d", kind, a.trace, a.steps, b.trace, b.steps)
		}
	}
}

// TestSimOne plays one seed given by the environment, prints its trace,
// and shrinks it when it fails.
func TestSimOne(t *testing.T) {
	seedS := os.Getenv("PROVIDERSYNC_SIM_SEED")
	if seedS == "" {
		t.Skip("PROVIDERSYNC_SIM_SEED names the seed")
	}
	seed, err := strconv.ParseUint(seedS, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	kind := contracts.MailboxKind(os.Getenv("PROVIDERSYNC_SIM_KIND"))
	size := envInt("PROVIDERSYNC_SIM_SIZE", 24)
	sc := generate(seed, kind, size)
	if js := os.Getenv("PROVIDERSYNC_SIM_SCRIPT"); js != "" {
		// A script written by hand, as JSON of simScript.
		sc = &simScript{}
		if err := json.Unmarshal([]byte(js), sc); err != nil {
			t.Fatal(err)
		}
		sc.Seed = seed
	}
	if p := envInt("PROVIDERSYNC_SIM_PACE_MS", 0); p > 0 && sc.Slow.Pace > 0 {
		// The same life at another pace of the provider's calls (6g).
		sc.Slow.Pace = time.Duration(p) * time.Millisecond
	}
	res := runSim(t, sc, os.Getenv("PROVIDERSYNC_SIM_TRACE") != "")
	t.Logf("trace %x, %d decisions, %d ties, stats %v, gaps %v", res.trace, res.steps, res.ties, res.stats, res.gaps)
	for _, l := range res.log {
		t.Log(l)
	}
	for _, l := range res.record {
		t.Log(l)
	}
	if len(res.findings) == 0 {
		return
	}
	t.Log(simReport(sc, res))
	if os.Getenv("PROVIDERSYNC_SIM_SHRINK") != "" {
		small := shrink(t, sc, res.firstRule())
		t.Logf("shrunk to %d steps:\n%s", len(small.Steps)+len(small.History), small.Go())
	}
	t.Fail()
}

func envInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return v
	}
	return def
}

// TestSimLong is the long run: PROVIDERSYNC_SIM_SEEDS seeds of each kind
// (from PROVIDERSYNC_SIM_FROM), over PROVIDERSYNC_SIM_PROCS processes, each
// failing seed reported with its first finding. A process is this test
// binary run again on a share of the seeds (PROVIDERSYNC_SIM_SHARE).
func TestSimLong(t *testing.T) {
	n := envInt("PROVIDERSYNC_SIM_SEEDS", 0)
	if n == 0 {
		t.Skip("PROVIDERSYNC_SIM_SEEDS sets the long run's seeds")
	}
	from := envInt("PROVIDERSYNC_SIM_FROM", 1)
	size := envInt("PROVIDERSYNC_SIM_SIZE", 30)
	kinds := simKinds
	if k := os.Getenv("PROVIDERSYNC_SIM_KIND"); k != "" {
		kinds = []contracts.MailboxKind{contracts.MailboxKind(k)}
	}
	limit := time.Duration(envInt("PROVIDERSYNC_SIM_LIFE_MINUTES", 10)) * time.Minute
	if share := os.Getenv("PROVIDERSYNC_SIM_SHARE"); share != "" {
		i, _ := strconv.Atoi(strings.Split(share, "/")[0])
		m, _ := strconv.Atoi(strings.Split(share, "/")[1])
		for seed := from; seed < from+n; seed++ {
			if seed%m != i {
				continue
			}
			for _, kind := range kinds {
				sc := generate(uint64(seed), kind, size)
				start := time.Now()
				// A life that outruns its wall-clock limit is a hang: named
				// with its seed, its kind and every goroutine's stack, in
				// minutes, not at the run's end.
				watch := time.AfterFunc(limit, func() {
					buf := make([]byte, 64<<20)
					n := runtime.Stack(buf, true)
					fmt.Printf("SIM seed=%d kind=%s FAIL hang: the life ran past %s\n", seed, kind, limit)
					for _, l := range strings.Split(string(buf[:n]), "\n") {
						fmt.Printf("SIM   stack %s\n", l)
					}
					os.Exit(2)
				})
				res := runSim(t, sc, false)
				watch.Stop()
				status := "ok"
				switch u := res.unknown(); {
				case len(u) > 0:
					status = "FAIL " + u[0].String()
				case len(res.findings) > 0:
					status = "KNOWN " + simKnown(res.slow, res.findings[0]) + " " + res.findings[0].String()
				}
				gaps := make([]string, 0, len(res.gaps))
				for k, v := range res.gaps {
					gaps = append(gaps, fmt.Sprintf("%s=%d", k, v))
				}
				slices.Sort(gaps)
				if b := res.stats["probe_bound_min"]; b > 0 {
					// A slow life's probe bound, in minutes (the owner asks
					// for its largest value over a run).
					gaps = append(gaps, fmt.Sprintf("probe_bound_min=%d", b))
				}
				fmt.Printf("SIM seed=%d kind=%s decisions=%d trace=%x took=%s gaps=[%s] %s\n", seed, kind, res.steps, res.trace, time.Since(start).Round(time.Millisecond), strings.Join(gaps, ","), status)
				for _, f := range res.findings {
					fmt.Printf("SIM   finding seed=%d kind=%s known=%s %s\n", seed, kind, simKnown(res.slow, f), f)
				}
			}
		}
		return
	}
	procs := envInt("PROVIDERSYNC_SIM_PROCS", 4)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	fails := 0
	for i := range procs {
		wg.Go(func() {
			cmd := exec.Command(self, "-test.run=^TestSimLong$", "-test.timeout=0")
			cmd.Env = append(os.Environ(), fmt.Sprintf("PROVIDERSYNC_SIM_SHARE=%d/%d", i, procs))
			// Each life's line as it ends, not the share's at its end.
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Error(err)
				return
			}
			cmd.Stderr = cmd.Stdout
			if err := cmd.Start(); err != nil {
				t.Error(err)
				return
			}
			lines := bufio.NewScanner(out)
			lines.Buffer(make([]byte, 1<<20), 1<<20)
			for lines.Scan() {
				l := lines.Text()
				if !strings.HasPrefix(l, "SIM ") {
					continue
				}
				mu.Lock()
				fmt.Println(l)
				if strings.Contains(l, " FAIL ") {
					fails++
				}
				mu.Unlock()
			}
			if err := cmd.Wait(); err != nil {
				mu.Lock()
				fmt.Printf("SIM share %d/%d FAIL ended: %v\n", i, procs, err)
				fails++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if fails > 0 {
		t.Errorf("%d failing seeds", fails)
	}
}

// shrink reduces a failing script to fewer steps that still fail by the
// same rule: whole steps removed (ddmin), then the faults one by one.
func shrink(t *testing.T, sc *simScript, rule string) *simScript {
	fails := func(c *simScript) bool {
		// Two plays: a few seeds are not wholly commanded by the seed
		// (docs/testing.md), so a candidate counts when either fails.
		for range 2 {
			res := runSim(t, c, false)
			for _, f := range res.findings {
				if f.Rule == rule {
					return true
				}
			}
		}
		return false
	}
	cur := sc.clone()
	for _, field := range []func(*simScript) *[]simStep{func(s *simScript) *[]simStep { return &s.Steps }, func(s *simScript) *[]simStep { return &s.History }} {
		chunk := max(1, len(*field(cur))/2)
		for chunk >= 1 {
			removed := false
			for i := 0; i < len(*field(cur)); {
				c := cur.clone()
				steps := field(c)
				end := min(i+chunk, len(*steps))
				*steps = slices.Delete(*steps, i, end)
				if fails(c) {
					cur, removed = c, true
					continue
				}
				i += chunk
			}
			if !removed {
				chunk /= 2
			}
		}
	}
	for _, zero := range []func(*simFaultRates){
		func(f *simFaultRates) { f.StoreFail = 0 }, func(f *simFaultRates) { f.StoreLost = 0 }, func(f *simFaultRates) { f.StoreSlow = 0 },
		func(f *simFaultRates) { f.StoreNever = 0 }, func(f *simFaultRates) { f.ProvThrottle = 0 }, func(f *simFaultRates) { f.ProvFail = 0 },
		func(f *simFaultRates) { f.ProvSlow = 0 }, func(f *simFaultRates) { f.ProvNever = 0 }, func(f *simFaultRates) { f.ProvPage = 0 },
		func(f *simFaultRates) { f.ProvNone = 0 },
	} {
		c := cur.clone()
		zero(&c.Faults)
		if fails(c) {
			cur = c
		}
	}
	return cur
}

// TestSimScript prints a seed's generated script (debugging aid).
func TestSimScript(t *testing.T) {
	seedS := os.Getenv("PROVIDERSYNC_SIM_SEED")
	if seedS == "" || os.Getenv("PROVIDERSYNC_SIM_PRINT") == "" {
		t.Skip("PROVIDERSYNC_SIM_SEED and PROVIDERSYNC_SIM_PRINT")
	}
	seed, _ := strconv.ParseUint(seedS, 10, 64)
	t.Log(generate(seed, contracts.MailboxKind(os.Getenv("PROVIDERSYNC_SIM_KIND")), envInt("PROVIDERSYNC_SIM_SIZE", 24)).Go())
}

// walkedSinceFolders says a Graph life's folders were walked whole since its
// last folder step, and when: the first walk that began after it and was
// completed (a quiet hour counts from there: what the walk finds is acted
// on in the steps after it). A
// walk's share is once a poll (H2): at a slow pace a walk takes hours (6k,
// Outlook 102430: 26 folders at 21 s a call, two hours a walk, f1/sub
// purged at 02:21 and found gone at 07:01), and the folder's absence and
// its reconciliation are owed work, not writes in a settled hour.
func (r *simRun) walkedSinceFolders() (bool, time.Time) {
	if r.script.Kind != contracts.MailboxOutlook || r.oracle.folderStep.IsZero() {
		return true, time.Time{}
	}
	r.prov.mu.Lock()
	defer r.prov.mu.Unlock()
	for _, w := range r.prov.walksDone {
		if w.began.After(r.oracle.folderStep) {
			return true, w.done
		}
	}
	return false, time.Time{}
}
