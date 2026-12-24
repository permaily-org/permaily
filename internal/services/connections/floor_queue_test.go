package connections

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/services/accountrules"
	"github.com/permaily-org/permaily/internal/services/receipts"
	"github.com/permaily-org/permaily/internal/services/webhooks"
	"github.com/permaily-org/permaily/internal/services/webhooks/webhookstest"
	"github.com/permaily-org/permaily/internal/store"
	"github.com/permaily-org/permaily/internal/webhook"
)

// The reading half of ADR 0042's floor (pull request 1): the real queue
// (services/webhooks, played a pass at a time) over the real connections
// service, its mailboxes and their sources played by the world's fakes. A
// "Gmail" or "Outlook" mailbox here is one whose opening the fake refuses
// source_closed after a rollback, or whose messages' claims the fake's
// Sources answers: what services/mailboxes and inbox give from pull request
// 1b. Interleavings are played with barriers in the worker's own calls
// (cutConns), never with sleeps.

// errTransient is a read that failed for now.
var errTransient = errors.New("the storage did not answer")

// calls records every webhook call; script answers instead of the vendor
// while it lasts (OutcomeSent otherwise).
type calls struct {
	mu     sync.Mutex
	script []webhook.Outcome
	got    []webhook.Call
}

func (c *calls) Send(_ context.Context, call webhook.Call) webhook.Outcome {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.got = append(c.got, call)
	if len(c.script) > 0 {
		o := c.script[0]
		c.script = c.script[1:]
		return o
	}
	return webhook.OutcomeSent
}

func (c *calls) all() []webhook.Call {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.got)
}

// cutConns is the queue's connections with barriers in the worker's calls:
// afterRecheck runs once Recheck has answered and before Admit's read,
// beforeStart once Admit's check has passed and before the call starts.
type cutConns struct {
	webhooks.Connections
	mu           sync.Mutex
	afterRecheck func()
	beforeStart  func()
	pendings     int
	rechecks     int
}

func (h *cutConns) Pending(ctx context.Context, c string, after webhooks.Progress) (*webhooks.Evaluation, error) {
	h.mu.Lock()
	h.pendings++
	h.mu.Unlock()
	return h.Connections.Pending(ctx, c, after)
}

// inCheck marks the context of a source check (Recheck, Admit) for the
// world's Sources.
type inCheck struct{}

func (h *cutConns) Recheck(ctx context.Context, c string, m webhooks.Match) (bool, error) {
	h.mu.Lock()
	h.rechecks++
	h.mu.Unlock()
	ok, err := h.Connections.Recheck(context.WithValue(ctx, inCheck{}, true), c, m)
	h.mu.Lock()
	f := h.afterRecheck
	h.mu.Unlock()
	if f != nil {
		f()
	}
	return ok, err
}

func (h *cutConns) Admit(ctx context.Context, c string, m *webhooks.Match) (*webhooks.Subscription, webhooks.Permit, error) {
	s, p, err := h.Connections.Admit(context.WithValue(ctx, inCheck{}, true), c, m)
	h.mu.Lock()
	f := h.beforeStart
	h.mu.Unlock()
	if p != nil && f != nil {
		p = &startHook{Permit: p, before: f}
	}
	return s, p, err
}

func (h *cutConns) set(after, before func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.afterRecheck, h.beforeStart = after, before
}

func (h *cutConns) counts() (pendings, rechecks int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.pendings, h.rechecks
}

type startHook struct {
	webhooks.Permit
	before func()
}

func (p *startHook) Start(ctx context.Context) (context.Context, error) {
	p.before()
	return p.Permit.Start(ctx)
}

// once runs f the first time it is called.
func once(f func()) func() { return sync.OnceFunc(f) }

// queueWorld is the webhooks' world with the real queue.
type queueWorld struct {
	*hookWorld
	e     *hookEnclave
	queue *webhooks.Service
	conns *cutConns
	calls *calls
}

func newQueueWorld(t *testing.T, opts ...func(*Config)) *queueWorld {
	t.Helper()
	w := &queueWorld{hookWorld: newHookWorld(t), conns: &cutConns{}, calls: &calls{}}
	w.queue = w.newQueue()
	a := &store.Anchored{Records: w.mem, Commits: w.commits, Strict: true, Now: w.clock.now}
	ar, err := accountrules.New(accountrules.Config{Records: a, Keys: w.keys, Receipts: w.rcpt, Mailboxes: w.mbx, Now: w.clock.now})
	if err != nil {
		t.Fatal(err)
	}
	cfg := w.config(a)
	cfg.Webhooks = w.queue
	cfg.Source = &unreadable{w: w.hookWorld, Source: ar}
	for _, o := range opts {
		o(&cfg)
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	w.e = &hookEnclave{s: s, rules: ar}
	w.conns.Connections = s.WebhookConnections()
	return w
}

// newQueue is the queue of one enclave over the world: a restart makes
// another over the same table.
func (w *queueWorld) newQueue() *webhooks.Service {
	w.t.Helper()
	q, err := webhooks.New(webhooks.Config{Entries: w.mem, Keys: w.keys, Connections: w.conns, Sender: w.calls, Now: w.clock.now})
	if err != nil {
		w.t.Fatal(err)
	}
	return q
}

// at is the minute m after the hour the world's connection was made in
// (minute 60 is the next hour's first).
func (w *queueWorld) at(minute int) time.Time {
	return start.Truncate(time.Hour).Add(2*time.Hour + time.Duration(minute)*time.Minute)
}

// to moves the clock to t.
func (w *queueWorld) to(t time.Time) { w.clock.add(t.Sub(w.clock.now())) }

// tripConn is a connection the world made: its identifier, its two
// mailboxes, and its device's request and tokens.
type tripConn struct {
	id  string
	mbx []string
	ask *ask
	tok *TokenAnswer
}

// connection makes trip-app's connection of new mail at 12:00 (minute 60).
func (w *queueWorld) connection(r contracts.WebhookRequest) tripConn {
	w.t.Helper()
	w.to(w.at(60))
	account := w.account()
	c, a, tok := w.connectTok(w.e, account, &r)
	w.mbx.mu.Lock()
	defer w.mbx.mu.Unlock()
	return tripConn{id: c, mbx: slices.Clone(w.mbx.catalogue[account]), ask: a, tok: tok}
}

func (w *queueWorld) newMail() tripConn {
	return w.connection(contracts.WebhookRequest{URL: hookURL, NewMail: true})
}

// deliver stores a message that leaves in mailbox i of c at minute, and
// hints the queue.
func (w *queueWorld) deliver(c tripConn, i, minute int) webhooks.Cursor {
	w.t.Helper()
	at := w.at(minute)
	w.to(at)
	m := w.hookWorld.deliver(w.e, c.id, i, at, webhookstest.ArrivalLeaves)
	w.queue.Arrived(m.Mailbox, at)
	return m
}

// pass plays one pass of the queue, then lets a second go by.
func (w *queueWorld) pass() {
	w.queue.Pass(context.Background())
	w.clock.add(time.Second)
}

// passes plays n passes.
func (w *queueWorld) passes(n int) {
	for range n {
		w.pass()
	}
}

// within plays a pass every step for d.
func (w *queueWorld) within(step, d time.Duration) {
	for end := w.clock.now().Add(d); w.clock.now().Before(end); {
		w.queue.Pass(context.Background())
		w.clock.add(step)
	}
}

// remove deletes a message's item (inbox's Delete, after its mark), and
// answers it as it was.
func (w *queueWorld) remove(m webhooks.Cursor) mail {
	w.mbx.mu.Lock()
	defer w.mbx.mu.Unlock()
	var was mail
	w.mbx.msgs[m.Mailbox] = slices.DeleteFunc(w.mbx.msgs[m.Mailbox], func(ml mail) bool {
		if ml.ID == m.Message {
			was = ml
			return true
		}
		return false
	})
	return was
}

// disconnect ends a mailbox: it no longer opens (ErrNotFound).
func (w *queueWorld) disconnect(mbx string) {
	w.mbx.mu.Lock()
	defer w.mbx.mu.Unlock()
	w.mbx.gone[mbx] = true
}

// rollback is a dormant release: the provider mailbox mbx opens for no
// connection (source_closed, every use closed).
func (w *queueWorld) rollback(mbx string) {
	w.mbx.mu.Lock()
	defer w.mbx.mu.Unlock()
	if w.mbx.closed == nil {
		w.mbx.closed = map[string]bool{}
	}
	w.mbx.closed[mbx] = true
}

// failRead fails the discloser's read of one message (nil: it answers).
func (w *queueWorld) failRead(id string, err error) {
	w.disc.mu.Lock()
	defer w.disc.mu.Unlock()
	if w.disc.failMsg == nil {
		w.disc.failMsg = map[string]error{}
	}
	if err == nil {
		delete(w.disc.failMsg, id)
		return
	}
	w.disc.failMsg[id] = err
}

// sent is a call's notice, opened.
type sent struct {
	ID      string
	Body    []byte
	Since   time.Time
	WriteBy time.Time
}

func (w *queueWorld) sent() []sent {
	w.t.Helper()
	var out []sent
	for _, c := range w.calls.all() {
		var n contracts.WebhookNotice
		if err := json.Unmarshal(c.Body, &n); err != nil {
			w.t.Fatalf("a body sent does not open: %v", err)
		}
		if n.ID != c.ID {
			w.t.Fatalf("a body names %s, its call %s", n.ID, c.ID)
		}
		out = append(out, sent{ID: c.ID, Body: c.Body, Since: n.Since, WriteBy: c.WriteBy})
	}
	return out
}

// times is how often the identifier id was sent.
func times(all []sent, id string) int {
	n := 0
	for _, s := range all {
		if s.ID == id {
			n++
		}
	}
	return n
}

// frozenFailed delivers a match at 12:01 in mailbox 0 (the Gmail or
// Outlook one, when the test says) and one at 12:04 in mailbox 1, makes
// their notice (frozen at its first attempt from both, since 12:01) and
// answers that call fail: the notice.
func (w *queueWorld) frozenFailed(c tripConn, fail webhook.Outcome) (a, b webhooks.Cursor, first sent) {
	w.t.Helper()
	a = w.deliver(c, 0, 61)
	b = w.deliver(c, 1, 64)
	w.calls.mu.Lock()
	w.calls.script = []webhook.Outcome{fail}
	w.calls.mu.Unlock()
	w.pass()
	got := w.sent()
	if len(got) != 1 || !got[0].Since.Equal(w.at(61)) {
		w.t.Fatalf("the first attempt: %+v", got)
	}
	return a, b, got[0]
}

// retry moves to the failed notice's retry and plays it, and the passes
// after it.
func (w *queueWorld) retry() {
	w.clock.add(webhook.Wait(1))
	w.passes(3)
}

// remade checks that the frozen notice first was discarded and one new
// notice was sent, since the minute want: a new identifier, the old body
// sent once (its failed attempt) and never again.
func (w *queueWorld) remade(first sent, want time.Time) {
	w.t.Helper()
	got := w.sent()
	if n := times(got, first.ID); n != 1 {
		w.t.Fatalf("the frozen body was sent %d times", n)
	}
	var next []sent
	for _, s := range got {
		if s.ID != first.ID {
			next = append(next, s)
		}
	}
	if len(next) != 1 {
		w.t.Fatalf("%d new notices: %+v", len(next), next)
	}
	if !next[0].Since.Equal(want) {
		w.t.Fatalf("the new notice is since %v, want %v", next[0].Since, want)
	}
}

// deferred plays the minute after a source check failed: nothing is sent
// and no source is checked again before the minute; after it is cleared,
// the frozen notice itself (its identifier and bytes) is sent.
func (w *queueWorld) deferred(first sent, clear func()) {
	w.t.Helper()
	w.clock.add(webhook.Wait(1))
	w.pass()
	_, rechecks := w.conns.counts()
	w.within(5*time.Second, 50*time.Second)
	if got := w.sent(); len(got) != 1 {
		w.t.Fatalf("sent while a source could not be checked: %+v", got)
	}
	if _, r := w.conns.counts(); r != rechecks {
		w.t.Fatalf("checked again within the minute: %d rechecks, then %d", rechecks, r)
	}
	clear()
	w.within(5*time.Second, 15*time.Second)
	got := w.sent()
	if len(got) != 2 || got[1].ID != first.ID || !bytes.Equal(got[1].Body, first.Body) {
		w.t.Fatalf("not the frozen notice: %+v", got)
	}
}

// T159 (ADR 0042, H5): a frozen notice whose sources no longer all open is
// never sent as frozen. An open image freezes a notice from a Gmail match
// at 12:01 and a forwarded match at 12:04 and fails its send; a rollback
// to a dormant image; the Gmail mailbox disconnected and swept; the retry
// discards it, and a new notice with a new identifier and since 12:04 is
// made from the forwarded message only. The same with only forwarded
// matches, one of whose messages the person deleted before the retry: a
// new notice from the other, or none when both are.
func TestT159AFrozenNoticeWhoseSourceIsGoneIsRemade(t *testing.T) {
	t.Run("the gmail mailbox disconnected after a rollback", func(t *testing.T) {
		w := newQueueWorld(t)
		c := w.newMail()
		_, _, first := w.frozenFailed(c, webhook.OutcomeStatus)
		w.rollback(c.mbx[0])
		w.disconnect(c.mbx[0])
		w.retry()
		w.remade(first, w.at(64))
	})
	t.Run("a forwarded message the person deleted", func(t *testing.T) {
		w := newQueueWorld(t)
		c := w.newMail()
		a, _, first := w.frozenFailed(c, webhook.OutcomeStatus)
		w.remove(a)
		w.retry()
		w.remade(first, w.at(64))
	})
	t.Run("both deleted: none", func(t *testing.T) {
		w := newQueueWorld(t)
		c := w.newMail()
		a, b, first := w.frozenFailed(c, webhook.OutcomeStatus)
		w.mbx.setSource("gone", a.Message, true)
		w.remove(b)
		w.retry()
		if got := w.sent(); len(got) != 1 || got[0].ID != first.ID {
			t.Fatalf("a notice of deleted mail: %+v", got)
		}
	})
}

// T142 (ADR 0042, G8): a notice frozen with a Gmail match and a forwarded
// one, in both orders, after a rollback to a dormant release (the Gmail
// mailbox refused source_closed): the recheck fails, the frozen notice is
// discarded, and a new one with a new identifier is made from the
// forwarded message only, its since from that message; the mixed
// connection's forwarded notices go on; and a history message whose
// arrival hint was lost is selected neither by the arrival scan nor by the
// late sweep.
func TestT142AClosedSourceRemakesTheNoticeFromAllowedMail(t *testing.T) {
	for _, gmail := range []int{0, 1} {
		t.Run([]string{"gmail at 12:01", "gmail at 12:04"}[gmail], func(t *testing.T) {
			w := newQueueWorld(t)
			c := w.newMail()
			_, _, first := w.frozenFailed(c, webhook.OutcomeStatus)
			w.rollback(c.mbx[gmail])
			w.retry()
			want := w.at(64)
			if gmail == 1 {
				want = w.at(61)
			}
			w.remade(first, want)
			// The mixed connection's forwarded notices go on, and the closed
			// mailbox's new mail is never told.
			w.deliver(c, gmail, 70)
			w.deliver(c, 1-gmail, 71)
			w.passes(2)
			got := w.sent()
			if len(got) != 3 || !got[2].Since.Equal(w.at(71)) {
				t.Fatalf("the forwarded notice after: %+v", got)
			}
		})
	}
	t.Run("history is never selected", func(t *testing.T) {
		w := newQueueWorld(t)
		c := w.newMail()
		// Its hint lost: no Arrived, the late sweep and the scan alone.
		w.to(w.at(61))
		h := w.hookWorld.deliver(w.e, c.id, 0, w.at(61), webhookstest.ArrivalLeaves)
		w.mbx.setSource("history", h.Message, true)
		w.to(w.at(62))
		live := w.hookWorld.deliver(w.e, c.id, 1, w.at(62), webhookstest.ArrivalLeaves)
		w.queue.Arrived(c.mbx[1], w.at(62))
		w.passes(2)
		got := w.sent()
		if len(got) != 1 || !got[0].Since.Equal(w.at(62)) {
			t.Fatalf("history selected: %+v", got)
		}
		ctx := context.Background()
		e, err := w.e.s.Pending(ctx, c.id, webhooks.Progress{Cursor: webhooks.Cursor{Received: w.at(60)}})
		if err != nil {
			t.Fatal(err)
		}
		if e.Match == nil || slices.Contains(e.Match.Messages, h) || !slices.Contains(e.Match.Messages, live) {
			t.Fatalf("the scan selects %+v", e.Match)
		}
		if e.Through.Cursor.Compare(live) < 0 {
			t.Fatal("the cursor did not pass the history it skipped")
		}
		// The late sweep: the cursor past it, the history not in Recent.
		e, err = w.e.s.Pending(ctx, c.id, webhooks.Progress{Cursor: live, Recent: []webhooks.Cursor{live}})
		if err != nil {
			t.Fatal(err)
		}
		if e.Match != nil {
			t.Fatalf("the late sweep selects %+v", e.Match)
		}
	})
}

// T172 (ADR 0042, I3): the review's admission cut. A notice frozen from a
// Gmail match at 12:01 and a forwarded one at 12:04, both permitted; its
// send fails; at the retry a barrier after Recheck passes and before
// Admit's read, where the Gmail mailbox's disconnect commits (and,
// separately, the person's delete of the 12:01 message): Admit answers the
// match changed, the frozen notice is discarded and a new one, since
// 12:04, is made. A barrier after Admit's check and before the send, with
// the same change there: the old body goes within the permit's five
// seconds, an attempt already admitted.
func TestT172AdmissionChecksEverySourceAgain(t *testing.T) {
	changes := map[string]func(w *queueWorld, c tripConn, a webhooks.Cursor){
		"the gmail mailbox disconnected": func(w *queueWorld, c tripConn, _ webhooks.Cursor) { w.disconnect(c.mbx[0]) },
		"the 12:01 message deleted": func(w *queueWorld, _ tripConn, a webhooks.Cursor) {
			w.mbx.setSource("gone", a.Message, true)
			w.remove(a)
		},
	}
	for name, change := range changes {
		t.Run(name+" before admission", func(t *testing.T) {
			w := newQueueWorld(t)
			c := w.newMail()
			a, _, first := w.frozenFailed(c, webhook.OutcomeStatus)
			w.conns.set(once(func() { change(w, c, a) }), nil)
			w.retry()
			w.remade(first, w.at(64))
		})
		t.Run(name+" after admission", func(t *testing.T) {
			w := newQueueWorld(t)
			c := w.newMail()
			a, _, first := w.frozenFailed(c, webhook.OutcomeStatus)
			w.conns.set(nil, once(func() { change(w, c, a) }))
			w.clock.add(webhook.Wait(1))
			now := w.clock.now()
			w.pass()
			got := w.sent()
			if len(got) != 2 || got[1].ID != first.ID || !bytes.Equal(got[1].Body, first.Body) {
				t.Fatalf("the admitted attempt: %+v", got)
			}
			if got[1].WriteBy.After(now.Add(5 * time.Second)) {
				t.Fatal("not within the permit's five seconds")
			}
		})
	}
}

// T173 (ADR 0042, I5): two forwarded contributors; the vendor takes the
// first call and its acknowledgement is lost; at the retry the first opens
// and reading the second answers a transient error, in Recheck and,
// separately, in Admit's check: nothing is sent, the frozen identifier and
// body are kept; once the backend recovers, the original identifier and
// bytes are sent. A confirmed missing second message instead: a new
// notice. With the real Recheck and Admit over two sources.
func TestT173ATransientSourceKeepsTheFrozenNotice(t *testing.T) {
	for _, where := range []string{"recheck", "admit"} {
		t.Run(where, func(t *testing.T) {
			w := newQueueWorld(t)
			c := w.newMail()
			_, b, first := w.frozenFailed(c, webhook.OutcomeNoAnswer)
			if where == "recheck" {
				w.failRead(b.Message, errTransient)
			} else {
				w.conns.set(once(func() { w.failRead(b.Message, errTransient) }), nil)
			}
			w.deferred(first, func() { w.failRead(b.Message, nil) })
		})
	}
	t.Run("a confirmed missing message", func(t *testing.T) {
		w := newQueueWorld(t)
		c := w.newMail()
		_, b, first := w.frozenFailed(c, webhook.OutcomeNoAnswer)
		w.remove(b)
		w.retry()
		w.remade(first, w.at(61))
	})
}

// T177 (ADR 0042, J1): the review's delete cut. At the retry the
// preliminary Recheck passes; the person's delete of the 12:01 message
// commits its mark and is cut before the item is deleted; the retry
// resumes before Admit's read: the check reads the mark and answers the
// match changed; nothing of the 12:01 message is sent; the evaluation
// passes the marked message over and a new notice since 12:04 is sent. The
// same with a late item written under the surviving mark, and after the
// sweep's pass (the item gone). A mark read answering a transient error:
// nothing sent, the frozen notice kept, deferred. For a forwarded source
// and a provider one in turn (mailbox 0 is the Gmail one).
func TestT177ADeletionIsSeenFromItsMark(t *testing.T) {
	cuts := map[string]func(w *queueWorld, a webhooks.Cursor){
		"the mark, the item still there": func(w *queueWorld, a webhooks.Cursor) { w.mbx.setSource("gone", a.Message, true) },
		"a late item under the mark": func(w *queueWorld, a webhooks.Cursor) {
			w.mbx.setSource("gone", a.Message, true)
			w.mbx.add(w.remove(a)) // a takeover's PutItem after the delete (H1)
		},
		"after the sweep's pass": func(w *queueWorld, a webhooks.Cursor) { w.remove(a) },
	}
	for _, kind := range []string{"forwarded", "provider"} {
		for name, cut := range cuts {
			t.Run(kind+": "+name, func(t *testing.T) {
				w := newQueueWorld(t)
				c := w.newMail()
				a, _, first := w.frozenFailed(c, webhook.OutcomeStatus)
				w.conns.set(once(func() { cut(w, a) }), nil)
				w.retry()
				w.remade(first, w.at(64))
				for _, s := range w.sent()[1:] {
					if bytes.Contains(s.Body, []byte(a.Message)) {
						t.Fatal("something of the deleted message was sent")
					}
				}
			})
		}
		t.Run(kind+": a mark read that fails", func(t *testing.T) {
			w := newQueueWorld(t)
			c := w.newMail()
			a, _, first := w.frozenFailed(c, webhook.OutcomeStatus)
			w.conns.set(once(func() { w.mbx.failSource("gone", a.Message, errTransient) }), nil)
			w.deferred(first, func() { w.mbx.failSource("gone", a.Message, nil) })
		})
	}
}

// T186 (ADR 0042, K3): the review's mirrored-delete cut. A notice frozen
// from an Outlook match at 12:01 and a forwarded one at 12:04; at the
// retry the preliminary Recheck passes; the 12:01 message's claim is
// written deleting (by the hourly away pass, a live removal or a
// reconciliation alike: all commit at that write) and cut before inbox's
// Delete: no mark, the item opens, the claim reads deleting: the match
// changed, and a new notice since 12:04 is sent. The same after gone and a
// takeover by a restored copy under a new identifier. A claim read
// answering a transient error: deferred.
func TestT186AMirroredDeletionIsSeenFromItsClaim(t *testing.T) {
	for _, name := range []string{"deleting, before inbox's delete", "gone, then taken over by a restored copy"} {
		t.Run(name, func(t *testing.T) {
			w := newQueueWorld(t)
			c := w.newMail()
			a, _, first := w.frozenFailed(c, webhook.OutcomeStatus)
			w.conns.set(once(func() { w.mbx.setSource("mirrored", a.Message, true) }), nil)
			w.retry()
			w.remade(first, w.at(64))
		})
	}
	t.Run("a claim read that fails", func(t *testing.T) {
		w := newQueueWorld(t)
		c := w.newMail()
		a, _, first := w.frozenFailed(c, webhook.OutcomeStatus)
		w.conns.set(once(func() { w.mbx.failSource("mirrored", a.Message, errTransient) }), nil)
		w.deferred(first, func() { w.mbx.failSource("mirrored", a.Message, nil) })
	})
}

// T193 (ADR 0042, L2, pinning choice 53): T186's cut with the table
// answering the claim's earlier authentic stored value at the barrier: the
// check admits, and what is sent is exactly the frozen body (its
// identifier, since 12:01, nothing of the message); at the barrier a
// vendor's fetch of the 12:01 message under the connection's current
// authority returns what the discloser allows of the still-present copy,
// with its receipt; once the mark is written, the same replay is refused
// by it; once the item is deleted, the fetch returns nothing of it. If the
// owner requires choice 53's alternative, this test expects zero sends of
// the frozen body instead.
func TestT193AReplayedClaimAdmitsOnlyTheFrozenBody(t *testing.T) {
	ctx := context.Background()
	t.Run("the replay admits the frozen body", func(t *testing.T) {
		w := newQueueWorld(t)
		c := w.newMail()
		a, _, first := w.frozenFailed(c, webhook.OutcomeStatus)
		var fetched *contracts.VendorMessage
		// At the barrier the claim committed deleting is answered as its
		// earlier stored value (Mirrored false), inbox's Delete paused.
		w.conns.set(once(func() {
			g := w.grant(w.e.s, c.ask, c.tok.AccessToken)
			m, rel, err := w.e.s.Read(ctx, g, a.Mailbox+"."+a.Message)
			if err != nil {
				t.Errorf("the fetch at the barrier: %v", err)
				return
			}
			rel.Finish(true)
			fetched = m
		}), nil)
		w.clock.add(webhook.Wait(1))
		w.pass()
		got := w.sent()
		if len(got) != 2 || got[1].ID != first.ID || !bytes.Equal(got[1].Body, first.Body) || !got[1].Since.Equal(w.at(61)) {
			t.Fatalf("the replay admitted something else: %+v", got)
		}
		if bytes.Contains(got[1].Body, []byte("your trip")) || bytes.Contains(got[1].Body, []byte(a.Message)) {
			t.Fatal("the body holds the message")
		}
		if fetched == nil || fetched.Subject == nil || *fetched.Subject != "your trip" {
			t.Fatalf("the fetch at the barrier: %+v", fetched)
		}
		if n := len(w.rcpt.of(receipts.KindRead)); n != 1 {
			t.Fatalf("%d read receipts", n)
		}
		// After the item is deleted, the fetch returns nothing of it.
		w.mbx.setSource("gone", a.Message, true)
		w.remove(a)
		g := w.grant(w.e.s, c.ask, c.tok.AccessToken)
		if _, _, err := w.e.s.Read(ctx, g, a.Mailbox+"."+a.Message); !errors.Is(err, contracts.ErrNotFound) {
			t.Fatalf("the fetch after the delete: %v", err)
		}
	})
	t.Run("the mark refuses the same replay", func(t *testing.T) {
		w := newQueueWorld(t)
		c := w.newMail()
		a, _, first := w.frozenFailed(c, webhook.OutcomeStatus)
		w.conns.set(once(func() { w.mbx.setSource("gone", a.Message, true) }), nil)
		w.retry()
		w.remade(first, w.at(64))
	})
}

// T182 (ADR 0042, J6, K9): admission against the clock. A frozen notice of
// 16 contributors spread over five mailboxes (an account's limit), store
// reads delayed so the check ends just before, exactly at, and just after
// one second before WriteBy: before, the call is made with what is left;
// at and after, no permit, nothing sent, the notice due a minute later in
// the due index with the same identifier and body. A source answering a
// transient error at every check: one check a minute, never more, until
// GiveUpAfter, then given up; cleared, the original identifier and bytes
// sent. A candidate not yet frozen meeting the same: rewound, due a minute
// later.
func TestT182AdmissionAgainstTheClock(t *testing.T) {
	sixteen := func(t *testing.T) (*queueWorld, tripConn, sent, []webhooks.Cursor) {
		w := newQueueWorld(t)
		c := w.newMail()
		account := w.accountOf(w.e, c.id)
		// Five mailboxes: three more in the account and the connection.
		w.mbx.mu.Lock()
		for i := range 3 {
			w.mbx.catalogue[account] = append(w.mbx.catalogue[account], name("mbx", 1000+i))
		}
		all := slices.Clone(w.mbx.catalogue[account])
		w.mbx.mu.Unlock()
		d, at, err := w.e.s.readConn(context.Background(), c.id)
		if err != nil {
			t.Fatal(err)
		}
		d.Mailboxes = all
		if err := w.e.s.writeConn(context.Background(), d, at, false); err != nil {
			t.Fatal(err)
		}
		w.clock.add(oauthFresh + time.Second)
		c.mbx = all
		var msgs []webhooks.Cursor
		for i := range 16 {
			msgs = append(msgs, w.deliver(c, i%5, 61+i/4))
		}
		w.calls.mu.Lock()
		w.calls.script = []webhook.Outcome{webhook.OutcomeStatus}
		w.calls.mu.Unlock()
		w.pass()
		got := w.sent()
		if len(got) != 1 {
			t.Fatalf("the first attempt: %+v", got)
		}
		return w, c, got[0], msgs
	}
	// slow makes the mark and claim reads of Admit's check (32 of them)
	// take total together, on the played clock.
	slow := func(w *queueWorld, total time.Duration) {
		per := total / 32
		w.mbx.mu.Lock()
		w.mbx.sourceHook = func(_ context.Context, what, _, _ string) error {
			if what != "history" {
				w.clock.add(per)
			}
			return nil
		}
		w.mbx.mu.Unlock()
	}
	for name, total := range map[string]time.Duration{
		"just before": 4*time.Second - 32*time.Millisecond, "exactly at": 4 * time.Second, "just after": 4*time.Second + 32*time.Millisecond,
	} {
		t.Run(name, func(t *testing.T) {
			w, _, first, _ := sixteen(t)
			w.conns.set(once(func() { slow(w, total) }), nil)
			w.clock.add(webhook.Wait(1))
			from := w.clock.now()
			w.queue.Pass(context.Background())
			w.mbx.mu.Lock()
			w.mbx.sourceHook = nil
			w.mbx.mu.Unlock()
			got := w.sent()
			if name == "just before" {
				if len(got) != 2 || got[1].ID != first.ID {
					t.Fatalf("not sent before the deadline: %+v", got)
				}
				if !got[1].WriteBy.Equal(from.Add(oauthFresh)) {
					t.Fatalf("WriteBy %v, want %v", got[1].WriteBy, from.Add(oauthFresh))
				}
				return
			}
			if len(got) != 1 {
				t.Fatalf("sent past the check's deadline: %+v", got)
			}
			// Due a minute after the check, not at once.
			due := w.dueAt(w.e, w.clock.now().Add(webhook.Wait(1)))
			if !due {
				t.Fatal("not due a minute later")
			}
			if w.dueAt(w.e, w.clock.now()) {
				t.Fatal("due at once")
			}
			w.within(5*time.Second, 70*time.Second)
			got = w.sent()
			if len(got) != 2 || got[1].ID != first.ID || !bytes.Equal(got[1].Body, first.Body) {
				t.Fatalf("not the frozen notice a minute later: %+v", got)
			}
		})
	}
	t.Run("a source failing at every check", func(t *testing.T) {
		w, _, first, msgs := sixteen(t)
		w.mbx.failSource("mirrored", msgs[1].Message, errTransient)
		w.clock.add(webhook.Wait(1))
		_, r0 := w.conns.counts()
		w.within(10*time.Second, 10*time.Minute)
		_, r1 := w.conns.counts()
		if n := r1 - r0; n < 9 || n > 11 {
			t.Fatalf("%d checks in ten minutes", n)
		}
		if len(w.sent()) != 1 {
			t.Fatal("sent while a source failed")
		}
		// Up to its GiveUpAfter, then given up.
		w.to(w.at(64).Add(webhook.GiveUpAfter - time.Minute))
		w.within(10*time.Second, 3*time.Minute)
		if len(w.sent()) != 1 || w.queue.Status().Skipped[string(webhooks.SkipGivenUp)] != 1 {
			t.Fatalf("not given up: %v", w.queue.Status().Skipped)
		}
		_ = first
	})
	t.Run("a source failing, then cleared", func(t *testing.T) {
		w, _, first, msgs := sixteen(t)
		w.mbx.failSource("mirrored", msgs[1].Message, errTransient)
		w.deferred(first, func() { w.mbx.failSource("mirrored", msgs[1].Message, nil) })
	})
	t.Run("a candidate not yet frozen", func(t *testing.T) {
		w := newQueueWorld(t)
		c := w.newMail()
		a := w.deliver(c, 0, 61)
		w.mbx.failSource("gone", a.Message, nil)
		w.conns.set(once(func() { w.mbx.failSource("mirrored", a.Message, errTransient) }), nil)
		w.pass()
		if len(w.sent()) != 0 {
			t.Fatal("sent")
		}
		if !w.dueAt(w.e, w.clock.now().Add(time.Minute)) || w.dueAt(w.e, w.clock.now()) {
			t.Fatal("not due a minute later")
		}
	})
}

// ADR 0042 (J6), what goes today still goes: Admit's check counts from the
// read that admits the attempt, and a connection read up to
// ConnectionFresh old is a cached one (a vendor's read a few seconds
// before the retry). A forwarded-only notice whose cached read would leave
// the check less than its time is read again, not deferred a minute: the
// retry sends the frozen notice at once, within a permit counted from the
// read made then.
func TestAdmitReadsAgainWhenItsCachedReadLeavesTooLittle(t *testing.T) {
	w := newQueueWorld(t)
	c := w.newMail()
	_, _, first := w.frozenFailed(c, webhook.OutcomeStatus)
	w.clock.add(webhook.Wait(1) - 4500*time.Millisecond)
	if _, err := w.e.s.Subscription(context.Background(), c.id); err != nil {
		t.Fatal(err)
	}
	w.clock.add(4500 * time.Millisecond)
	now := w.clock.now()
	w.queue.Pass(context.Background())
	got := w.sent()
	if len(got) != 2 || got[1].ID != first.ID || !bytes.Equal(got[1].Body, first.Body) {
		t.Fatalf("the retry was not sent at once: %+v", got)
	}
	if !got[1].WriteBy.Equal(now.Add(oauthFresh)) {
		t.Fatalf("WriteBy %v, want %v: not counted from a read made now", got[1].WriteBy, now.Add(oauthFresh))
	}
}

// ADR 0042 (J6, K9): a check opens each mailbox of a match once, whether
// the opening succeeds or not. Four contributors share a mailbox whose
// opening fails for now: Recheck and Admit each try it once (not once per
// contributor, each try holding the check), still open the other mailbox,
// and answer ErrSourceUnavailable; with the other mailbox's message
// deleted, each finds that confirmed change.
func TestACheckOpensEachMailboxOnceEvenWhenItFails(t *testing.T) {
	ctx := context.Background()
	w := newQueueWorld(t)
	c := w.newMail()
	var msgs []webhooks.Cursor
	for i := range 4 {
		msgs = append(msgs, w.deliver(c, 0, 61+i))
	}
	other := w.deliver(c, 1, 65)
	msgs = append(msgs, other)
	sub, err := w.e.s.Subscription(ctx, c.id)
	if err != nil {
		t.Fatal(err)
	}
	m := webhooks.Match{Basis: sub.Basis, From: webhooks.Progress{Cursor: webhooks.Cursor{Received: w.at(60)}}, Messages: msgs}
	w.mbx.mu.Lock()
	w.mbx.failOpen = map[string]error{c.mbx[0]: errTransient}
	w.mbx.mu.Unlock()
	tries := func(t *testing.T, check func()) {
		t.Helper()
		w.mbx.mu.Lock()
		w.mbx.tries = nil
		w.mbx.mu.Unlock()
		check()
		w.mbx.mu.Lock()
		defer w.mbx.mu.Unlock()
		if w.mbx.tries[c.mbx[0]] != 1 || w.mbx.tries[c.mbx[1]] != 1 {
			t.Fatalf("openings by mailbox: %v", w.mbx.tries)
		}
	}
	tries(t, func() {
		if ok, err := w.e.s.Recheck(ctx, c.id, m); ok || !errors.Is(err, webhooks.ErrSourceUnavailable) {
			t.Fatalf("Recheck: %v %v", ok, err)
		}
	})
	tries(t, func() {
		if _, p, err := w.e.s.Admit(ctx, c.id, &m); p != nil || !errors.Is(err, webhooks.ErrSourceUnavailable) {
			t.Fatalf("Admit: %v %v", p, err)
		}
	})
	w.remove(other)
	tries(t, func() {
		if ok, err := w.e.s.Recheck(ctx, c.id, m); ok || err != nil {
			t.Fatalf("Recheck with a confirmed change: %v %v", ok, err)
		}
	})
	tries(t, func() {
		if s, p, err := w.e.s.Admit(ctx, c.id, &m); p != nil || err != nil || s.Calls || s.Why != webhooks.SkipChanged {
			t.Fatalf("Admit with a confirmed change: %+v %v %v", s, p, err)
		}
	})
}

// dueAt says whether some connection is due in t's minute (the due
// index).
func (w *queueWorld) dueAt(_ *hookEnclave, t time.Time) bool {
	w.t.Helper()
	got, err := w.mem.ListEntries(context.Background(), webhooks.PartitionDue+t.UTC().Format("200601021504"), "", "", 100)
	if err != nil {
		w.t.Fatal(err)
	}
	return len(got) > 0
}

// T191 (ADR 0042, K9): pre-freeze pacing. An unfrozen match on a page with
// more arrivals (so the turn is already due now) whose source check
// answers a transient error: the rewind writes HoldUntil a minute later
// and the due minute written is that minute; a due hint at once, and
// separately an enclave restart, run a turn that evaluates nothing and
// checks no source; a scheduled run due meanwhile is sent at its time; at
// the minute the match is made again and checked once; with the error
// persisting, one check a minute until it clears.
func TestT191AMatchNotFrozenWaitsItsMinute(t *testing.T) {
	// setup delivers more than a page at minute and fails every source
	// check of its first message (not the evaluation's reads of it).
	setup := func(t *testing.T, r contracts.WebhookRequest, minute int) (*queueWorld, tripConn, *bool) {
		w := newQueueWorld(t)
		c := w.connection(r)
		w.to(w.at(minute))
		var first webhooks.Cursor
		for i := range webhook.ArrivalPage + 5 {
			m := w.hookWorld.deliver(w.e, c.id, 0, w.at(minute).Add(time.Duration(i)*time.Millisecond), webhookstest.ArrivalLeaves)
			if i == 0 {
				first = m
			}
		}
		failing := true
		w.mbx.mu.Lock()
		w.mbx.sourceHook = func(ctx context.Context, what, _, id string) error {
			if what == "mirrored" && id == first.Message && ctx.Value(inCheck{}) != nil && failing {
				return errTransient
			}
			return nil
		}
		w.mbx.mu.Unlock()
		w.clock.add(30 * time.Second)
		w.queue.Arrived(c.mbx[0], w.at(minute))
		w.queue.Pass(context.Background())
		return w, c, &failing
	}
	t.Run("hints and restarts", func(t *testing.T) {
		w, c, failing := setup(t, contracts.WebhookRequest{URL: hookURL, NewMail: true}, 61)
		p0, r0 := w.conns.counts()
		if r0 != 1 {
			t.Fatalf("%d checks", r0)
		}
		hold := w.clock.now().Add(time.Minute)
		if !w.dueAt(w.e, hold) || w.dueAt(w.e, w.clock.now()) {
			t.Fatal("the rewind is not due at its minute")
		}
		// A due hint at once, then a restart.
		w.queue.Arrived(c.mbx[0], w.clock.now())
		w.pass()
		w.queue = w.newQueue()
		w.pass()
		w.within(5*time.Second, 40*time.Second)
		if p, r := w.conns.counts(); p != p0 || r != r0 {
			t.Fatalf("evaluated or checked before the minute: %d/%d evaluations, %d/%d checks", p, p0, r, r0)
		}
		// At the minute: made again and checked once; then one a minute.
		w.to(hold)
		w.passes(3)
		if _, r := w.conns.counts(); r != r0+1 {
			t.Fatalf("%d checks at the minute", r-r0)
		}
		w.within(5*time.Second, 3*time.Minute)
		if _, r := w.conns.counts(); r-r0 < 3 || r-r0 > 5 {
			t.Fatalf("%d checks in four minutes", r-r0)
		}
		if len(w.sent()) != 0 {
			t.Fatal("sent while its source could not be checked")
		}
		*failing = false
		w.within(5*time.Second, 2*time.Minute)
		if len(w.sent()) == 0 {
			t.Fatal("not sent once cleared")
		}
	})
	t.Run("a scheduled run keeps its time", func(t *testing.T) {
		// 14:15 in Madrid is 13:15 UTC in November: due inside the hold
		// that a check at 13:14:30 sets.
		w, _, _ := setup(t, contracts.WebhookRequest{URL: hookURL, NewMail: true, Schedule: &contracts.WebhookSchedule{Every: contracts.EveryDay, At: "14:15"}}, 74)
		p0, r0 := w.conns.counts()
		w.within(5*time.Second, 50*time.Second)
		var runs int
		for _, c := range w.calls.all() {
			if strings.Contains(string(c.Body), string(contracts.NoticeScheduleDue)) {
				runs++
			}
		}
		if runs != 1 {
			t.Fatalf("%d scheduled runs sent during the hold", runs)
		}
		if p, r := w.conns.counts(); p != p0 || r != r0 {
			t.Fatal("the scheduled run evaluated or checked the held match")
		}
	})
}
