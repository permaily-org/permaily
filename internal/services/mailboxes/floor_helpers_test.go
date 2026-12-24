package mailboxes_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/inbox"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
	"github.com/permaily-org/permaily/internal/services/providersync"
	"github.com/permaily-org/permaily/internal/store"
)

// The floor's tests (ADR 0042, pull request 1): provider mailboxes made by
// an open image, kept, stored into and mirrored by the mailboxes service,
// over store.Memory with its cuts (Interrupt and the records' hooks).

// schedules is the poller's schedule as a fake of providersync's: one entry
// per mailbox at its real partition, so the sweep's and the list's writes
// of it are the store's to see.
type schedules struct {
	mem *store.Memory
	mu  sync.Mutex
	// fail, when set, fails every Schedule.
	fail error
}

func (s *schedules) Schedule(ctx context.Context, mailbox string, kind contracts.MailboxKind) error {
	s.mu.Lock()
	fail := s.fail
	s.mu.Unlock()
	if fail != nil {
		return fail
	}
	err := s.mem.PutEntry(ctx, &store.Entry{Partition: providersync.SchedulePartition(mailbox), Key: mailbox, Value: []byte(kind)})
	if errors.Is(err, store.ErrExists) {
		return nil
	}
	return err
}

func (s *schedules) Unschedule(ctx context.Context, mailbox string) error {
	err := s.mem.DeleteEntry(ctx, providersync.SchedulePartition(mailbox), mailbox)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
}

func (s *schedules) has(mailbox string) bool {
	_, err := s.mem.GetEntry(context.Background(), providersync.SchedulePartition(mailbox), mailbox)
	return err == nil
}

// open is an image that opened providers: Gmail and IMAP, Outlook as said,
// the uses given.
func open(u providers.Uses, outlook bool) providers.Config { return openImage(u, outlook) }

// floor is a world whose enclaves have a schedule, and the helpers of the
// floor's tests.
type floor struct {
	*world
	sched *schedules
}

func newFloor(t *testing.T, cfg providers.Config) *floor {
	w := newWorld(t)
	w.providers = cfg
	return &floor{world: w, sched: &schedules{mem: w.mem}}
}

// enclave is an enclave of the floor's image, with the schedule.
func (f *floor) enclave() *enclave {
	f.t.Helper()
	e := f.world.enclaveWith(func(c *mailboxes.Config) { c.Scheduler = f.sched })
	return e
}

// dormant is an enclave of a dormant image over the same store (a rollback).
func (f *floor) dormant() *enclave {
	f.t.Helper()
	saved := f.providers
	f.providers = providers.Config{}
	defer func() { f.providers = saved }()
	return f.enclave()
}

func grantOf(s providers.Subject) mailboxes.Grant {
	at := start
	switch s.Kind {
	case contracts.MailboxIMAP:
		return mailboxes.Grant{IMAP: &providers.IMAPAccount{Host: s.Host, Username: s.ID, AppPassword: providers.NewSecret("abcd efgh ijkl mnop")}, GrantedAt: at}
	case contracts.MailboxOutlook:
		return mailboxes.Grant{RefreshToken: providers.NewSecret("M.C5_BAY.0.U.-refresh"), Scopes: []string{"mail.read"}, GrantedAt: at}
	}
	return mailboxes.Grant{RefreshToken: providers.NewSecret("1//0refresh"), Scopes: []string{"https://www.googleapis.com/auth/gmail.readonly"}, GrantedAt: at}
}

func signedIn(context.Context) error { return nil }

// newProvider is what the connect routes give ConnectProvider once the
// trip's checks passed.
func newProvider(s providers.Subject) mailboxes.NewProvider {
	n := mailboxes.NewProvider{Kind: s.Kind, Subject: s, Display: "me@example.com", HistoryDays: 30, Label: "Mail", Grant: grantOf(s), Standing: signedIn}
	if s.Kind == contracts.MailboxGmail {
		n.Baseline = func(context.Context) (uint64, error) { return 4242, nil }
	}
	return n
}

func (e *enclave) connect(t *testing.T, c mailboxes.Caller, s providers.Subject) contracts.Mailbox {
	t.Helper()
	m, err := e.ConnectProvider(ctx, c, newProvider(s))
	if err != nil {
		t.Fatalf("connect %s: %v", s.Kind, err)
	}
	return m
}

func (e *enclave) box(t *testing.T, id string) mailboxes.ProviderBox {
	t.Helper()
	b, err := e.Importer().OpenProvider(ctx, id)
	if err != nil {
		t.Fatalf("open provider: %v", err)
	}
	return b
}

func gmailMsg(id string) providers.Occurrence {
	return providers.Occurrence{Kind: contracts.MailboxGmail, ID: id}
}

// imported claims o and stores raw under it, origin live, nonce "n1".
func (e *enclave) imported(t *testing.T, b mailboxes.ProviderBox, o providers.Occurrence, raw []byte) *mailboxes.ProviderClaim {
	t.Helper()
	c, err := e.Importer().Claim(ctx, b, o)
	if err != nil || !c.MayImport() {
		t.Fatalf("claim: %+v %v", c, err)
	}
	if err := e.Importer().Import(ctx, b, c, mailboxes.ImportMessage{Raw: raw, Origin: mailboxes.OriginLive, CheckedIn: "n1"}); err != nil {
		t.Fatalf("import: %v", err)
	}
	return c
}

// partition is every entry of a mailbox's partition, by key.
func (w *world) partition(id string) map[string]store.Entry {
	out := map[string]store.Entry{}
	for _, e := range w.mem.AllEntries() {
		if e.Partition == inbox.Partition(id) {
			out[e.Key] = e
		}
	}
	return out
}

func keysWith(m map[string]store.Entry, prefix string) int {
	n := 0
	for k := range m {
		if strings.HasPrefix(k, prefix) {
			n++
		}
	}
	return n
}

// sweptFully runs the sweep past SweepGrace until the mailbox's disconnect
// entry is gone.
func (f *floor) sweptFully(t *testing.T, e *enclave) {
	t.Helper()
	f.clock.add(mailboxes.SweepGrace + time.Second)
	for range 4 {
		if err := e.Sweep(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

// failing makes the store answer err for every request of step on a key
// starting with key, from now on; the returned function ends it.
func (w *world) failing(step store.Step, key string, err error) func() {
	w.setInterrupt(func(_ context.Context, s store.Step, _, k string) error {
		if s == step && strings.HasPrefix(k, key) {
			return err
		}
		return nil
	})
	return func() { w.setInterrupt(nil) }
}
