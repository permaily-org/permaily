package imap_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/imap"
	"github.com/permaily-org/permaily/internal/providers/imap/imaptest"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
)

var (
	ctx   = context.Background()
	at    = time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	inbox = providers.Scope{Kind: contracts.MailboxIMAP, Folder: "INBOX"}
)

func scope(folder string) providers.Scope {
	return providers.Scope{Kind: contracts.MailboxIMAP, Folder: folder}
}

// openOn opens a session to s with adapter a.
func openOn(t *testing.T, a *imap.Adapter) (providers.Source, *providerstest.Budget) {
	t.Helper()
	b := &providerstest.Budget{}
	src, err := a.Open(ctx, imaptest.Credential(), b)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = src.Close() })
	return src, b
}

func openSource(t *testing.T, s *imaptest.Server) (providers.Source, *providerstest.Budget) {
	t.Helper()
	return openOn(t, s.Adapter(2*time.Second))
}

func baseline(t *testing.T, src providers.Source, sc providers.Scope) providers.Position {
	t.Helper()
	p, err := src.Baseline(ctx, sc)
	if err != nil {
		t.Fatalf("baseline: %v", err)
	}
	return p
}

// liveAll reads a folder's live stream from p to its head.
func liveAll(t *testing.T, src providers.Source, sc providers.Scope, p providers.Position) ([]providers.Change, providers.Position) {
	t.Helper()
	var all []providers.Change
	for range 100 {
		page, err := src.Live(ctx, providers.LiveRequest{Scope: sc, From: p, Limit: providers.IMAPSlice})
		if err != nil {
			t.Fatalf("live: %v", err)
		}
		for _, u := range page.Units {
			all = append(all, u.Changes...)
		}
		if page.Done {
			return all, page.Head
		}
		p = page.Next
	}
	t.Fatal("never done")
	return nil, p
}

// enumerateAll reads every page of an enumeration.
func enumerateAll(t *testing.T, src providers.Source, sc providers.Scope, from providers.Position, below uint32, limit int) []providers.Change {
	t.Helper()
	var all []providers.Change
	for range 1000 {
		page, err := src.Enumerate(ctx, providers.EnumerateRequest{Scope: sc, From: from, Below: below, Limit: limit})
		if err != nil {
			t.Fatalf("enumerate: %v", err)
		}
		for _, u := range page.Units {
			all = append(all, u.Changes...)
		}
		if page.Done {
			return all
		}
		from = page.Next
	}
	t.Fatal("never done")
	return nil
}

func evidence(t *testing.T, src providers.Source, sc providers.Scope, occs ...providers.Occurrence) []providers.Evidence {
	t.Helper()
	ev, err := src.Evidence(ctx, sc, occs)
	if err != nil {
		t.Fatalf("evidence: %v", err)
	}
	return ev
}

func names(cs []imaptest.Command) []string {
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = c.Name
	}
	return out
}

func occurrences(cs []providers.Change) []providers.Occurrence {
	out := make([]providers.Occurrence, len(cs))
	for i, c := range cs {
		out[i] = c.Occurrence
	}
	return out
}

// flags reads a message's flags with go-imap's client, after the test.
func flags(t *testing.T, s *imaptest.Server, o providers.Occurrence) []goimap.Flag {
	t.Helper()
	tc, err := s.Dial(ctx, imaptest.HostName)
	if err != nil {
		t.Fatal(err)
	}
	c := imapclient.New(tc, nil)
	defer c.Close()
	if err := c.Login(imaptest.Username, imaptest.Password).Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Select(o.Folder, &goimap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		t.Fatal(err)
	}
	msgs, err := c.Fetch(goimap.UIDSetNum(goimap.UID(o.UID)), &goimap.FetchOptions{UID: true, Flags: true}).Collect()
	if err != nil || len(msgs) != 1 {
		t.Fatalf("flags: %v %d", err, len(msgs))
	}
	return msgs[0].Flags
}

// T33: a full poll (folders, a baseline, the live stream, an enumeration,
// evidence and a body, for each included folder) writes only the
// allowlist's commands; no message's \Seen is set.
func TestT33AFullPollWritesOnlyAllowedCommands(t *testing.T) {
	for _, opts := range []imaptest.Options{{CondStore: true, SpecialUse: true, ListExtended: true}, {}} {
		s := imaptest.New(t, opts)
		old := s.Add(t, providerstest.Message(1), at)
		src, _ := openSource(t, s)
		l, err := src.Folders(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range l.Folders {
			if f.Class != providers.ClassIncluded {
				continue
			}
			sc := scope(f.ID)
			base := baseline(t, src, sc)
			if f.ID == "INBOX" {
				s.Add(t, providerstest.Message(2), at)
			}
			changes, _ := liveAll(t, src, sc, base)
			from := base
			from.UIDNext = 1
			listed := enumerateAll(t, src, sc, from, base.UIDNext, providers.IMAPSlice)
			all := append(occurrences(changes), occurrences(listed)...)
			if len(all) > 0 {
				evidence(t, src, sc, all...)
				for _, o := range all {
					if _, err := src.Raw(ctx, o, make([]byte, 1<<20)); err != nil {
						t.Fatal(err)
					}
				}
			}
		}
		if err := src.Close(); err != nil {
			t.Fatal(err)
		}
		allowed := []string{"CAPABILITY", "AUTHENTICATE", "LOGIN", "ENABLE", "LIST", "EXAMINE", "UID FETCH", "UID SEARCH", "NOOP", "LOGOUT"}
		cmds := s.Commands()
		for _, c := range cmds {
			if !slices.Contains(allowed, c.Name) {
				t.Errorf("%s in the poll's transcript", c.Line())
			}
			if c.Name == "UID FETCH" && strings.Contains(c.Args, "BODY") && !strings.Contains(c.Args, "BODY.PEEK[]") {
				t.Errorf("a body without PEEK: %s", c.Line())
			}
		}
		if !slices.Contains(names(cmds), "UID FETCH") || !slices.Contains(names(cmds), "UID SEARCH") || names(cmds)[len(cmds)-1] != "LOGOUT" {
			t.Fatalf("the poll: %q", names(cmds))
		}
		if fl := flags(t, s, old); slices.Contains(fl, goimap.FlagSeen) {
			t.Fatalf("\\Seen set: %v", fl)
		}
	}
}

// T34: a certificate for another name, a self-signed one, TLS 1.1 and a
// plain host offering STARTTLS on 993 are all refused, before a byte of
// IMAP is written: whether the dial checked them (as the egress does) or
// not, nothing of the login reaches the host, and no error holds the
// password.
func TestT34TLSIsRefusedBeforeTheLogin(t *testing.T) {
	lax := func(s *imaptest.Server) imap.Dial {
		return func(ctx context.Context, host string) (*tls.Conn, error) {
			return s.DialWith(ctx, host, &tls.Config{ServerName: host, InsecureSkipVerify: true, MinVersion: tls.VersionTLS10}) //nolint:gosec // G402: a dialer that checks nothing, which the adapter must not trust
		}
	}
	for _, tc := range []struct {
		name string
		edit func(t *testing.T, s *imaptest.Server) func(*tls.Config)
	}{
		{"another name", func(t *testing.T, s *imaptest.Server) func(*tls.Config) {
			cert := s.Leaf(t, "imap.other.test")
			return func(c *tls.Config) { c.Certificates = []tls.Certificate{cert} }
		}},
		{"self-signed", func(t *testing.T, s *imaptest.Server) func(*tls.Config) {
			cert := imaptest.SelfSigned(t, imaptest.HostName)
			return func(c *tls.Config) { c.Certificates = []tls.Certificate{cert} }
		}},
		{"TLS 1.1", func(t *testing.T, s *imaptest.Server) func(*tls.Config) {
			return func(c *tls.Config) { c.MinVersion, c.MaxVersion = tls.VersionTLS10, tls.VersionTLS11 }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := imaptest.New(t, imaptest.Options{})
			s.SetTLS(tc.edit(t, s))
			for dial, d := range map[string]imap.Dial{"the egress's": s.Dial, "a lax one": lax(s)} {
				a := imap.New(imap.Config{Dial: d, Hosts: []imap.Host{s.Host()}, Timeout: time.Second})
				err := a.Login(ctx, imaptest.Account(), &providerstest.Budget{})
				if !errors.Is(err, providers.ErrUnavailable) || strings.Contains(err.Error(), imaptest.Password) {
					t.Fatalf("%s dial: %v", dial, err)
				}
				if _, err := a.Open(ctx, imaptest.Credential(), &providerstest.Budget{}); !errors.Is(err, providers.ErrUnavailable) {
					t.Fatalf("%s dial, open: %v", dial, err)
				}
			}
			if cmds := s.Commands(); len(cmds) != 0 {
				t.Fatalf("the host was sent %q", names(cmds))
			}
		})
	}
	t.Run("STARTTLS on 993", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		var got bytes.Buffer
		var mu sync.Mutex
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = io.WriteString(conn, "* OK [CAPABILITY IMAP4rev1 STARTTLS LOGINDISABLED] plain\r\n")
			buf := make([]byte, 4096)
			for {
				n, err := conn.Read(buf)
				mu.Lock()
				got.Write(buf[:n])
				mu.Unlock()
				if err != nil {
					return
				}
			}
		}()
		s := imaptest.New(t, imaptest.Options{})
		dial := func(ctx context.Context, host string) (*tls.Conn, error) {
			conn, err := net.Dial("tcp", ln.Addr().String())
			if err != nil {
				return nil, err
			}
			tc := tls.Client(conn, &tls.Config{ServerName: host, RootCAs: s.Roots, MinVersion: tls.VersionTLS12})
			hctx, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			if err := tc.HandshakeContext(hctx); err != nil {
				_ = conn.Close()
				return nil, err
			}
			return tc, nil
		}
		a := imap.New(imap.Config{Dial: dial, Hosts: []imap.Host{s.Host()}, Timeout: time.Second})
		if err := a.Login(ctx, imaptest.Account(), &providerstest.Budget{}); !errors.Is(err, providers.ErrUnavailable) {
			t.Fatalf("a plain host: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if bytes.Contains(got.Bytes(), []byte("LOGIN")) || bytes.Contains(got.Bytes(), []byte(imaptest.Password)) || bytes.Contains(got.Bytes(), []byte("STARTTLS")) {
			t.Fatalf("the plain host was sent %q", got.Bytes())
		}
	})
}

// T36: a move between folders is a deletion and a new occurrence, nothing
// carried; two equal copies in one folder are two messages, and deleting
// one leaves the other; a UIDVALIDITY change makes every old occurrence
// gone and the folder's messages listed again under the new one, with
// their dates.
func TestT36MovesAndEqualCopies(t *testing.T) {
	s := imaptest.New(t, imaptest.Options{SpecialUse: true})
	src, _ := openSource(t, s)
	moved := s.Add(t, providerstest.Message(1), at)
	a := s.Add(t, providerstest.Message(2), at)
	b := s.Add(t, providerstest.Message(2), at)
	if a == b {
		t.Fatal("two copies, one occurrence")
	}
	to := s.Move(moved, "Archive")
	s.Delete(t, a)
	ev := evidence(t, src, inbox, moved, a, b)
	if ev[0].Fact != providers.FactNotFound || ev[0].Proof != providers.ProofAbsent || ev[1].Fact != providers.FactNotFound || ev[2].Fact != providers.FactPresent {
		t.Fatalf("%+v", ev)
	}
	if ev := evidence(t, src, scope("Archive"), to); ev[0].Fact != providers.FactPresent || ev[0].Class != providers.ClassIncluded {
		t.Fatalf("the moved copy: %+v", ev)
	}
	base := baseline(t, src, inbox)
	s.Recreate("INBOX")
	if _, err := src.Live(ctx, providers.LiveRequest{Scope: inbox, From: base, Limit: 50}); !errors.Is(err, providers.ErrReset) {
		t.Fatalf("live under the old UIDVALIDITY: %v", err)
	}
	if ev := evidence(t, src, inbox, b); ev[0].Fact != providers.FactNotFound || ev[0].Proof != providers.ProofGreaterValidity {
		t.Fatalf("an old occurrence: %+v", ev)
	}
	fresh := baseline(t, src, inbox)
	from := fresh
	from.UIDNext = 1
	listed := enumerateAll(t, src, inbox, from, fresh.UIDNext, 50)
	if len(listed) != 1 || listed[0].Occurrence.UIDValidity != fresh.UIDValidity || !listed[0].Date.Equal(at) {
		t.Fatalf("listed again: %+v", listed)
	}
}

// T37: each presence search completed with its tagged OK is evidence for
// its own UIDs only; one that failed is evidence for nothing, one that was
// cut ends the call with nothing; with and without CONDSTORE.
func TestT37PresenceIsEachSearchsOwn(t *testing.T) {
	for _, cond := range []bool{true, false} {
		s := imaptest.New(t, imaptest.Options{CondStore: cond, SpecialUse: true})
		kept := s.Add(t, providerstest.Message(1), at)
		gone := s.Add(t, providerstest.Message(2), at)
		s.Delete(t, gone)
		// 6,000 UIDs, two searches: kept and gone in the first, the rest
		// (never made) in the second.
		occs := []providers.Occurrence{kept, gone}
		for uid := uint32(100); len(occs) < 6000; uid++ {
			occs = append(occs, providers.Occurrence{Kind: contracts.MailboxIMAP, Folder: "INBOX", UIDValidity: kept.UIDValidity, UID: uid})
		}
		src, _ := openSource(t, s)
		ev := evidence(t, src, inbox, occs...)
		for i, e := range ev {
			want := providers.FactNotFound
			if i == 0 {
				want = providers.FactPresent
			}
			if e.Fact != want || e.Occurrence != occs[i] {
				t.Fatalf("condstore %v, %d: %+v", cond, i, e)
			}
		}
		searches := 0
		for _, c := range s.Commands() {
			if c.Name == "UID SEARCH" {
				searches++
				if len(c.Args) > 8200 {
					t.Fatalf("a search of %d bytes", len(c.Args))
				}
			}
		}
		if searches < 2 {
			t.Fatalf("%d searches", searches)
		}
		// Every search after the first answered NO: the first one's facts
		// stand, the others' UIDs have none.
		n := 0
		s.SetScript(func(c imaptest.Command) *imaptest.Reply {
			if c.Name == "UID SEARCH" {
				if n++; n >= 2 {
					return &imaptest.Reply{Raw: "{tag} NO try later\r\n"}
				}
			}
			return nil
		})
		ev = evidence(t, src, inbox, occs...)
		if ev[0].Fact != providers.FactPresent || ev[1].Fact != providers.FactNotFound {
			t.Fatalf("the first search's: %+v %+v", ev[0], ev[1])
		}
		var lastFound, firstNone uint32 = 0, 1 << 31
		for _, e := range ev[2:] {
			switch e.Fact {
			case providers.FactNotFound:
				lastFound = max(lastFound, e.Occurrence.UID)
			case providers.FactNone:
				firstNone = min(firstNone, e.Occurrence.UID)
			default:
				t.Fatalf("%+v", e)
			}
		}
		if lastFound == 0 || firstNone == 1<<31 || lastFound > firstNone {
			t.Fatalf("a failed search's UIDs: found up to %d, none from %d", lastFound, firstNone)
		}
		// Cut: the connection ends inside the second search.
		cut := 0
		s.SetScript(func(c imaptest.Command) *imaptest.Reply {
			if c.Name == "UID SEARCH" {
				if cut++; cut == 2 {
					return &imaptest.Reply{Raw: "* SEARCH 4", Close: true}
				}
			}
			return nil
		})
		if ev, err := src.Evidence(ctx, inbox, occs); err == nil || ev != nil {
			t.Fatalf("a cut search: %v", err)
		}
	}
}

// T38: without SPECIAL-USE the host's pinned names decide, compared after
// modified UTF-7 is decoded: a folder whose decoded name is pinned is
// excluded, with its children; one whose name is the encoded form is not.
func TestT38PinnedNamesAfterDecoding(t *testing.T) {
	s := imaptest.New(t, imaptest.Options{})
	s.AddFolder("Entwürfe", "")
	s.AddFolder("Entwürfe/Alt", "")
	s.AddFolder("Entw&APw-rfe", "")
	s.AddFolder("Spam", "")
	h := s.Host()
	h.Pinned[`\Drafts`] = []string{"Entwürfe"}
	h.Pinned[`\Junk`] = []string{"Spam"}
	src, _ := openOn(t, imap.New(imap.Config{Dial: s.Dial, Hosts: []imap.Host{h}, Timeout: 2 * time.Second}))
	l, err := src.Folders(ctx)
	if err != nil || !l.Complete {
		t.Fatalf("%+v %v", l, err)
	}
	for name, want := range map[string]providers.Class{
		"INBOX": providers.ClassIncluded, "Archive": providers.ClassIncluded, "Entwürfe": providers.ClassExcluded,
		"Entwürfe/Alt": providers.ClassExcluded, "Entw&APw-rfe": providers.ClassIncluded, "Spam": providers.ClassExcluded,
		"Junk": providers.ClassIncluded, "Trash": providers.ClassExcluded,
	} {
		if got := l.ClassOf(name); got != want {
			t.Errorf("%q: %v, want %v", name, got, want)
		}
	}
	// A host whose pinned names leave a role out reads no folder but INBOX.
	h.Pinned[`\Sent`] = nil
	src2, _ := openOn(t, imap.New(imap.Config{Dial: s.Dial, Hosts: []imap.Host{func() imap.Host { h.VerifiedOn = "2026-12-24"; h.SpecialUse = true; return h }()}, Timeout: 2 * time.Second}))
	l, err = src2.Folders(ctx)
	if err != nil || l.ClassOf("INBOX") != providers.ClassIncluded || l.ClassOf("Archive") != providers.ClassUnknown {
		t.Fatalf("roles that cannot be read: %+v %v", l, err)
	}
}

// T80: with 0 days, a message that arrives between connecting and the
// first poll is below the folder's first baseline: the enumeration below
// it lists it with its INTERNALDATE, for the admission rule; one after the
// baseline is in the live stream.
func TestT80BetweenConnectingAndTheFirstPoll(t *testing.T) {
	s := imaptest.New(t, imaptest.Options{SpecialUse: true})
	a := s.Adapter(2 * time.Second)
	if err := a.Login(ctx, imaptest.Account(), &providerstest.Budget{}); err != nil {
		t.Fatal(err)
	}
	early := s.Add(t, providerstest.Message(1), at)
	src, _ := openOn(t, a)
	base := baseline(t, src, inbox)
	late := s.Add(t, providerstest.Message(2), at)
	from := base
	from.UIDNext = 1
	listed := enumerateAll(t, src, inbox, from, base.UIDNext, 50)
	if len(listed) != 1 || listed[0].Occurrence != early || !listed[0].Date.Equal(at) || listed[0].Size != int64(len(providerstest.Message(1))) {
		t.Fatalf("below the baseline: %+v", listed)
	}
	live, _ := liveAll(t, src, inbox, base)
	if len(live) != 1 || live[0].Occurrence != late {
		t.Fatalf("the live stream: %+v", live)
	}
}

// T95: discovery past MaxFolders is incomplete; once under it, complete. A
// folder missing from a complete LIST proves nothing by itself: its
// occurrences are gone only on EXAMINE's own answer (T139).
func TestT95DiscoveryTruncatedThenComplete(t *testing.T) {
	s := imaptest.New(t, imaptest.Options{SpecialUse: true})
	for i := range providers.MaxFolders {
		s.AddFolder("F"+strconv.Itoa(i), "")
	}
	src, _ := openSource(t, s)
	l, err := src.Folders(ctx)
	if err != nil || l.Complete || len(l.Folders) != providers.MaxFolders {
		t.Fatalf("truncated: %d %v %v", len(l.Folders), l.Complete, err)
	}
	for i := range 10 {
		s.DeleteFolder("F" + strconv.Itoa(i))
	}
	o := s.AddTo("F50", providerstest.Message(1), at)
	if l, err = src.Folders(ctx); err != nil || !l.Complete {
		t.Fatalf("complete: %v %v", l.Complete, err)
	}
	s.DeleteFolder("F50")
	if l, _ = src.Folders(ctx); l.ClassOf("F50") != providers.ClassUnknown {
		t.Fatal("a folder missing from LIST is listed")
	}
	if ev := evidence(t, src, scope("F50"), o); ev[0].Fact != providers.FactNotFound || ev[0].Proof != providers.ProofNonexistent {
		t.Fatalf("EXAMINE's evidence: %+v", ev)
	}
}

// T96: no UID FETCH for an empty interval; a response for a UID outside
// the slice is refused.
func TestT96EmptyIntervalsAndUIDsOutsideTheSlice(t *testing.T) {
	s := imaptest.New(t, imaptest.Options{SpecialUse: true})
	src, _ := openSource(t, s)
	base := baseline(t, src, inbox)
	before := len(s.Commands())
	p, err := src.Live(ctx, providers.LiveRequest{Scope: inbox, From: base, Limit: 50})
	if err != nil || !p.Done || len(p.Units) != 0 {
		t.Fatalf("%+v %v", p, err)
	}
	if got := names(s.Commands()[before:]); !slices.Equal(got, []string{"EXAMINE"}) {
		t.Fatalf("an empty interval sent %q", got)
	}
	s.Add(t, providerstest.Message(1), at)
	s.SetScript(func(c imaptest.Command) *imaptest.Reply {
		if c.Name == "UID FETCH" {
			return &imaptest.Reply{Raw: "* 1 FETCH (UID 999 INTERNALDATE \"24-Dec-2026 10:00:00 +0000\" RFC822.SIZE 9)\r\n{tag} OK\r\n"}
		}
		return nil
	})
	if _, err := src.Live(ctx, providers.LiveRequest{Scope: inbox, From: base, Limit: 50}); !errors.Is(err, providers.ErrInvalid) {
		t.Fatalf("a UID outside the slice: %v", err)
	}
	if _, err := src.Baseline(ctx, inbox); err == nil {
		t.Fatal("the session went on after a refused answer")
	}
	_ = src.Close()
	src, _ = openSource(t, s)
	// A flag update the host sends of its own, outside the slice, is not a
	// message of it.
	s.SetScript(func(c imaptest.Command) *imaptest.Reply {
		if c.Name == "UID FETCH" {
			return &imaptest.Reply{Raw: "* 7 FETCH (UID 999 FLAGS (\\Seen))\r\n* 1 FETCH (UID " + strconv.Itoa(int(base.UIDNext)) + " INTERNALDATE \"24-Dec-2026 10:00:00 +0000\" RFC822.SIZE 9)\r\n{tag} OK\r\n"}
		}
		return nil
	})
	p, err = src.Live(ctx, providers.LiveRequest{Scope: inbox, From: base, Limit: 50})
	if err != nil || len(p.Units) != 1 || len(p.Units[0].Changes) != 1 || p.Units[0].Changes[0].Size != 9 {
		t.Fatalf("with a flag update: %+v %v", p, err)
	}
}

// T120: A expunged and an identical B appended in one poll: A gone, B a
// new occurrence, nothing of A carried to it.
func TestT120AnIdenticalMessageReplacesAnother(t *testing.T) {
	s := imaptest.New(t, imaptest.Options{SpecialUse: true})
	a := s.Add(t, providerstest.Message(1), at)
	src, _ := openSource(t, s)
	base := baseline(t, src, inbox)
	s.Delete(t, a)
	b := s.Add(t, providerstest.Message(1), at)
	live, _ := liveAll(t, src, inbox, base)
	if len(live) != 1 || live[0].Occurrence != b || b == a {
		t.Fatalf("%+v", live)
	}
	ev := evidence(t, src, inbox, a, b)
	if ev[0].Fact != providers.FactNotFound || ev[1].Fact != providers.FactPresent {
		t.Fatalf("%+v", ev)
	}
}

// T135, T156, T170, T179 (the adapter's half): an IMAP slice is the same
// unit when read again, in the same session or another, its identity
// "<uidvalidity>:<first>:<last>" and its canonical bytes unchanged; a
// change inside it changes its bytes, not its identity; a call cut by its
// context closes the session, and the next one reads the same unit. Every
// command is charged once before it is sent: a live page costs EXAMINE and
// the slice's size fetch (F = 2), a body after it one fetch (c = 1).
func TestT135T156T170T179UnitsReadAgainAndTheirCosts(t *testing.T) {
	s := imaptest.New(t, imaptest.Options{CondStore: true, SpecialUse: true})
	a := s.Adapter(2 * time.Second)
	src, b := openOn(t, a)
	base := baseline(t, src, inbox)
	first := s.Add(t, providerstest.Message(1), at)
	s.Add(t, providerstest.Message(2), at)
	read := func(src providers.Source) providers.Unit {
		p, err := src.Live(ctx, providers.LiveRequest{Scope: inbox, From: base, Limit: 50})
		if err != nil || len(p.Units) != 1 {
			t.Fatalf("%+v %v", p, err)
		}
		return p.Units[0]
	}
	u := read(src)
	want := strconv.FormatUint(uint64(base.UIDValidity), 10) + ":" + strconv.FormatUint(uint64(base.UIDNext), 10) + ":" + strconv.FormatUint(uint64(base.UIDNext+1), 10)
	if u.ID != want || len(u.Changes) != 2 {
		t.Fatalf("%+v, want %s", u, want)
	}
	if again := read(src); again.ID != u.ID || !bytes.Equal(again.Canonical(), u.Canonical()) {
		t.Fatal("read twice, two units")
	}
	// Costs: each command charged once, before it was sent.
	sent, charged := len(s.Commands()), b.Count()
	read(src)
	if got := names(s.Commands()[sent:]); !slices.Equal(got, []string{"EXAMINE", "UID FETCH"}) || b.Count()-charged != 2 {
		t.Fatalf("a live page: %q, %d charges", got, b.Count()-charged)
	}
	sent, charged = len(s.Commands()), b.Count()
	if _, err := src.Raw(ctx, first, make([]byte, 1<<16)); err != nil {
		t.Fatal(err)
	}
	if got := names(s.Commands()[sent:]); !slices.Equal(got, []string{"UID FETCH"}) || b.Count()-charged != 1 {
		t.Fatalf("a body after its page: %q, %d charges", got, b.Count()-charged)
	}
	if b.Count() < s.Requests() {
		t.Fatalf("%d commands, %d charges", s.Requests(), b.Count())
	}
	// A cut: the size fetch never answered, the call's context ends.
	s.SetScript(func(c imaptest.Command) *imaptest.Reply {
		if c.Name == "UID FETCH" {
			return &imaptest.Reply{Silent: true}
		}
		return nil
	})
	cut, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if _, err := src.Live(cut, providers.LiveRequest{Scope: inbox, From: base, Limit: 50}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a cut call: %v", err)
	}
	if _, err := src.Baseline(ctx, inbox); err == nil {
		t.Fatal("the session went on after a cut")
	}
	_ = src.Close()
	s.SetScript(nil)
	other, _ := openOn(t, a)
	if again := read(other); again.ID != u.ID || !bytes.Equal(again.Canonical(), u.Canonical()) {
		t.Fatal("another session read another unit")
	}
	s.Delete(t, first)
	if changed := read(other); changed.ID != u.ID || bytes.Equal(changed.Canonical(), u.Canonical()) {
		t.Fatal("a change inside the slice left its bytes")
	}
}

// T138: evidence by the folder and epoch an occurrence holds: a folder
// made again proves its old epoch gone (a greater UIDVALIDITY), a deleted
// one with [NONEXISTENT]; on a host without the code, nothing; a folder
// only baselined sends EXAMINE alone.
func TestT138EvidenceByFolderAndEpoch(t *testing.T) {
	s := imaptest.New(t, imaptest.Options{SpecialUse: true})
	s.AddFolder("Old", "")
	s.AddFolder("Gone", "")
	old := s.AddTo("Old", providerstest.Message(1), at)
	gone := s.AddTo("Gone", providerstest.Message(2), at)
	s.Recreate("Old")
	s.DeleteFolder("Gone")
	src, _ := openSource(t, s)
	if ev := evidence(t, src, scope("Old"), old); ev[0].Fact != providers.FactNotFound || ev[0].Proof != providers.ProofGreaterValidity {
		t.Fatalf("an old epoch: %+v", ev)
	}
	if ev := evidence(t, src, scope("Gone"), gone); ev[0].Fact != providers.FactNotFound || ev[0].Proof != providers.ProofNonexistent {
		t.Fatalf("a deleted folder: %+v", ev)
	}
	s.SetScript(func(c imaptest.Command) *imaptest.Reply {
		if c.Name == "EXAMINE" && strings.Contains(c.Args, "Gone") {
			return &imaptest.Reply{Raw: "{tag} NO No such mailbox\r\n"}
		}
		return nil
	})
	if ev := evidence(t, src, scope("Gone"), gone); ev[0].Fact != providers.FactNone {
		t.Fatalf("a host without [NONEXISTENT]: %+v", ev)
	}
	s.SetScript(nil)
	s.AddFolder("New", "")
	before := len(s.Commands())
	baseline(t, src, scope("New"))
	if got := names(s.Commands()[before:]); !slices.Equal(got, []string{"EXAMINE"}) {
		t.Fatalf("a new folder's baseline: %q", got)
	}
}

// T139: EXAMINE's answers as evidence: OK under the same UIDVALIDITY leaves
// the presence search to decide; NO without a code, BAD, BYE and a timeout
// prove nothing; a smaller UIDVALIDITY proves nothing, said
// uidvalidity_decreased.
func TestT139ExaminesAnswers(t *testing.T) {
	s := imaptest.New(t, imaptest.Options{SpecialUse: true})
	o := s.Add(t, providerstest.Message(1), at)
	a := s.Adapter(300 * time.Millisecond)
	src, _ := openOn(t, a)
	if ev := evidence(t, src, inbox, o); ev[0].Fact != providers.FactPresent {
		t.Fatalf("the same UIDVALIDITY: %+v", ev)
	}
	smaller := o
	smaller.UIDValidity = o.UIDValidity + 5
	if ev := evidence(t, src, inbox, smaller); ev[0].Fact != providers.FactNone || ev[0].Proof != providers.ReasonValidityDecreased {
		t.Fatalf("a smaller UIDVALIDITY: %+v", ev)
	}
	_ = src.Close()
	for name, reply := range map[string]*imaptest.Reply{
		"NO without a code": {Raw: "{tag} NO later\r\n"},
		"BAD":               {Raw: "{tag} BAD what\r\n"},
		"BYE":               {Raw: "* BYE going\r\n", Close: true},
		"a timeout":         {Silent: true},
	} {
		src, _ := openOn(t, a)
		s.SetScript(func(c imaptest.Command) *imaptest.Reply {
			if c.Name == "EXAMINE" {
				return reply
			}
			return nil
		})
		ev, err := src.Evidence(ctx, inbox, []providers.Occurrence{o})
		for _, e := range ev {
			if e.Fact == providers.FactNotFound {
				t.Fatalf("%s: %+v", name, e)
			}
		}
		if err == nil && (len(ev) != 1 || ev[0].Fact != providers.FactNone) {
			t.Fatalf("%s: %+v", name, ev)
		}
		s.SetScript(nil)
		_ = src.Close()
	}
}

// T143: a message appended above the baseline with an old INTERNALDATE is
// in the live stream, its date as given.
func TestT143AnOldDateAboveTheBaseline(t *testing.T) {
	s := imaptest.New(t, imaptest.Options{SpecialUse: true})
	src, _ := openSource(t, s)
	base := baseline(t, src, inbox)
	lastYear := at.AddDate(-1, 0, 0)
	o := s.Add(t, providerstest.Message(1), lastYear)
	live, _ := liveAll(t, src, inbox, base)
	if len(live) != 1 || live[0].Occurrence != o || !live[0].Date.Equal(lastYear) || live[0].Kind != providers.ChangeAdded {
		t.Fatalf("%+v", live)
	}
}

// T152 (the adapter's half): 200 folders listed complete; slow answers,
// each under its command's timeout, make a poll as long as they add up to,
// and only a command past its own timeout ends the session.
func TestT152SlowAnswersAndTwoHundredFolders(t *testing.T) {
	s := imaptest.New(t, imaptest.Options{SpecialUse: true})
	for i := range providers.MaxFolders - 6 {
		s.AddFolder("F"+strconv.Itoa(i), "")
	}
	src, _ := openOn(t, s.Adapter(250*time.Millisecond))
	l, err := src.Folders(ctx)
	if err != nil || !l.Complete || len(l.Folders) != providers.MaxFolders {
		t.Fatalf("%d %v %v", len(l.Folders), l.Complete, err)
	}
	slow := 100 * time.Millisecond
	s.SetScript(func(c imaptest.Command) *imaptest.Reply {
		time.Sleep(slow)
		return nil
	})
	start := time.Now()
	for i := range 6 {
		baseline(t, src, scope("F"+strconv.Itoa(i)))
	}
	if time.Since(start) < 6*slow {
		t.Fatal("not slow")
	}
	slow = 400 * time.Millisecond
	if _, err := src.Baseline(ctx, inbox); !errors.Is(err, providers.ErrTimeout) {
		t.Fatalf("past the command's timeout: %v", err)
	}
}

// T162, T175 (the adapter's half): an excluded folder stays where it is
// across polls; a folder discovery no longer lists but the host holds is
// decided by its presence search, one deleted by [NONEXISTENT], and its
// baseline is ErrNotFound.
func TestT162T175FoldersAcrossPolls(t *testing.T) {
	s := imaptest.New(t, imaptest.Options{SpecialUse: true})
	s.AddFolder("Away", "")
	o := s.AddTo("Away", providerstest.Message(1), at)
	a := s.Adapter(2 * time.Second)
	for range 10 {
		src, _ := openOn(t, a)
		l, err := src.Folders(ctx)
		if err != nil || l.ClassOf("Junk") != providers.ClassExcluded || l.ClassOf("Trash") != providers.ClassExcluded {
			t.Fatalf("%+v %v", l, err)
		}
		_ = src.Close()
	}
	src, _ := openOn(t, a)
	if ev := evidence(t, src, scope("Away"), o); ev[0].Fact != providers.FactPresent {
		t.Fatalf("%+v", ev)
	}
	s.DeleteFolder("Away")
	if ev := evidence(t, src, scope("Away"), o); ev[0].Proof != providers.ProofNonexistent {
		t.Fatalf("%+v", ev)
	}
	if _, err := src.Baseline(ctx, scope("Away")); !errors.Is(err, providers.ErrNotFound) {
		t.Fatalf("a deleted folder's baseline: %v", err)
	}
}

// T206: the played host's CONDSTORE layer against the spike's RFC 7162
// fixtures, through go-imap's own client: EXAMINE ... (CONDSTORE) answers
// HIGHESTMODSEQ; UID FETCH ... (UID FLAGS MODSEQ) (CHANGEDSINCE n) lists
// only what changed after n, each with its MODSEQ; a flag change raises
// both; \Seen is unchanged under EXAMINE; the bare server answers BAD to
// both, and the adapter takes a host without CONDSTORE's path.
func TestT206TheCondStoreLayer(t *testing.T) {
	s := imaptest.New(t, imaptest.Options{CondStore: true})
	var occs []providers.Occurrence
	for i := range 8 {
		occs = append(occs, s.Add(t, providerstest.Message(i), at))
	}
	// RFC 7162, section 3.1.4.1: UIDs 4, 6 and 8 changed since 12345.
	mod := map[uint32]uint64{}
	for _, o := range occs {
		mod[o.UID] = 100
	}
	mod[occs[3].UID], mod[occs[5].UID], mod[occs[7].UID] = 65402, 75403, 29738
	s.SetModSeq("INBOX", 715194045007, mod)
	c := client(t, s)
	data, err := c.Select("INBOX", &goimap.SelectOptions{ReadOnly: true, CondStore: true}).Wait()
	if err != nil || data.HighestModSeq != 715194045007 {
		t.Fatalf("EXAMINE (CONDSTORE): %+v %v", data, err)
	}
	var all goimap.UIDSet
	all.AddRange(1, 0)
	msgs, err := c.Fetch(all, &goimap.FetchOptions{UID: true, Flags: true, ModSeq: true, ChangedSince: 12345}).Collect()
	if err != nil || len(msgs) != 3 {
		t.Fatalf("CHANGEDSINCE: %d %v", len(msgs), err)
	}
	for _, m := range msgs {
		if mod[uint32(m.UID)] != m.ModSeq {
			t.Fatalf("UID %d: MODSEQ %d", m.UID, m.ModSeq)
		}
	}
	s.SetFlags(occs[0], goimap.FlagFlagged)
	m0, highest := s.ModSeq(occs[0])
	if m0 != 715194045008 || highest != 715194045008 {
		t.Fatalf("a flag change: %d %d", m0, highest)
	}
	if data, _ := c.Select("INBOX", &goimap.SelectOptions{ReadOnly: true, CondStore: true}).Wait(); data.HighestModSeq != highest {
		t.Fatalf("HIGHESTMODSEQ after: %d", data.HighestModSeq)
	}
	msgs, _ = c.Fetch(all, &goimap.FetchOptions{UID: true, ModSeq: true, ChangedSince: 715194045007}).Collect()
	if len(msgs) != 1 || msgs[0].UID != goimap.UID(occs[0].UID) {
		t.Fatalf("since the flag change: %+v", msgs)
	}
	if _, err := c.Fetch(goimap.UIDSetNum(goimap.UID(occs[1].UID)), &goimap.FetchOptions{UID: true, BodySection: []*goimap.FetchItemBodySection{{Peek: true}}}).Collect(); err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	if slices.Contains(flags(t, s, occs[1]), goimap.FlagSeen) {
		t.Fatal("\\Seen set under EXAMINE")
	}
	// The adapter over the layer: HIGHESTMODSEQ in its positions.
	src, _ := openSource(t, s)
	if p := baseline(t, src, inbox); p.ModSeq != highest {
		t.Fatalf("the adapter's baseline: %+v", p)
	}

	// The bare in-memory server: BAD to both, and the adapter never asks.
	bare := imaptest.New(t, imaptest.Options{})
	bare.Add(t, providerstest.Message(1), at)
	c = client(t, bare)
	if _, err := c.Select("INBOX", &goimap.SelectOptions{ReadOnly: true, CondStore: true}).Wait(); !isBAD(err) {
		t.Fatalf("EXAMINE (CONDSTORE) on the bare server: %v", err)
	}
	if _, err := c.Select("INBOX", &goimap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Fetch(all, &goimap.FetchOptions{UID: true, Flags: true, ChangedSince: 1}).Collect(); !isBAD(err) {
		t.Fatalf("CHANGEDSINCE on the bare server: %v", err)
	}
	_ = c.Close()
	before := len(bare.Commands())
	src, _ = openSource(t, bare)
	if p := baseline(t, src, inbox); p.ModSeq != 0 {
		t.Fatalf("a host without CONDSTORE: %+v", p)
	}
	for _, c := range bare.Commands()[before:] {
		if strings.Contains(c.Args, "CONDSTORE") || strings.Contains(c.Args, "CHANGEDSINCE") {
			t.Fatalf("asked of a host without CONDSTORE: %s", c.Line())
		}
	}
}

func isBAD(err error) bool {
	var ierr *goimap.Error
	return errors.As(err, &ierr) && ierr.Type == goimap.StatusResponseTypeBad
}

// T206: a body fetched without PEEK fails the test that sent it.
func TestT206ABodyWithoutPeekFailsTheTest(t *testing.T) {
	rec := &recorder{TB: t}
	s := imaptest.New(rec, imaptest.Options{})
	o := s.Add(t, providerstest.Message(1), at)
	c := client(t, s)
	if _, err := c.Select("INBOX", &goimap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		t.Fatal(err)
	}
	_, _ = c.Fetch(goimap.UIDSetNum(goimap.UID(o.UID)), &goimap.FetchOptions{BodySection: []*goimap.FetchItemBodySection{{}}}).Collect()
	_ = c.Close()
	if rec.failures() == 0 {
		t.Fatal("a body without PEEK passed")
	}
}

// recorder keeps a played host's failures instead of failing the test.
type recorder struct {
	testing.TB
	mu   sync.Mutex
	errs []string
}

func (r *recorder) Errorf(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.errs = append(r.errs, format)
}

func (r *recorder) failures() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.errs)
}

// client is go-imap's client, logged in to s.
func client(t *testing.T, s *imaptest.Server) *imapclient.Client {
	t.Helper()
	tc, err := s.Dial(ctx, imaptest.HostName)
	if err != nil {
		t.Fatal(err)
	}
	c := imapclient.New(tc, nil)
	t.Cleanup(func() { _ = c.Close() })
	if err := c.Login(imaptest.Username, imaptest.Password).Wait(); err != nil {
		t.Fatal(err)
	}
	return c
}

// One session an account at a time, held within its step: a second is
// refused while one is open, and the step's context ending closes it and
// frees the account.
func TestOneSessionAnAccountWithinItsStep(t *testing.T) {
	s := imaptest.New(t, imaptest.Options{SpecialUse: true})
	a := s.Adapter(2 * time.Second)
	step, end := context.WithCancel(ctx)
	src, err := a.Open(step, imaptest.Credential(), &providerstest.Budget{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Open(ctx, imaptest.Credential(), &providerstest.Budget{}); !errors.Is(err, providers.ErrBusy) {
		t.Fatalf("a second session: %v", err)
	}
	end()
	if _, err := src.Baseline(ctx, inbox); !errors.Is(err, context.Canceled) {
		t.Fatalf("after the step's end: %v", err)
	}
	// The context's end closes the session in its own goroutine.
	var next providers.Source
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if next, err = a.Open(ctx, imaptest.Credential(), &providerstest.Budget{}); err == nil || time.Now().After(deadline) {
			break
		}
	}
	if err != nil {
		t.Fatalf("the next step: %v", err)
	}
	_ = next.Close()
	_ = src.Close()
	if now, most := s.Sessions(); most > 2 || now > 1 {
		t.Fatalf("%d sessions open, %d at most", now, most)
	}
}

// Findings 2 to 4 against the played host: an IMAP4rev2 host's ESEARCH,
// its empty form when every UID asked is gone; a host that answers a
// search with its tagged OK alone; and one that tells of a flag before a
// message's size and date.
func TestPlayedHostileAnswers(t *testing.T) {
	s := imaptest.New(t, imaptest.Options{SpecialUse: true, ESearch: true, FlagUpdates: true})
	kept := s.Add(t, providerstest.Message(1), at)
	gone := s.Add(t, providerstest.Message(2), at)
	gone2 := s.Add(t, providerstest.Message(3), at)
	s.Delete(t, gone)
	s.Delete(t, gone2)
	src, _ := openSource(t, s)
	ev := evidence(t, src, inbox, kept, gone)
	if ev[0].Fact != providers.FactPresent || ev[1].Fact != providers.FactNotFound || ev[1].Proof != providers.ProofAbsent {
		t.Fatalf("ESEARCH: %+v", ev)
	}
	ev = evidence(t, src, inbox, gone, gone2)
	if ev[0].Fact != providers.FactNotFound || ev[1].Fact != providers.FactNotFound {
		t.Fatalf("an empty ESEARCH: %+v", ev)
	}
	restore := s.Unanswer(t)
	ev, err := src.Evidence(ctx, inbox, []providers.Occurrence{kept, gone})
	if err != nil || ev[0].Fact != providers.FactNone || ev[1].Fact != providers.FactNone {
		t.Fatalf("a search without its result: %+v %v", ev, err)
	}
	from := baseline(t, src, inbox)
	from.UIDNext = 1
	if p, err := src.Enumerate(ctx, providers.EnumerateRequest{Scope: inbox, From: from, Limit: 50}); !errors.Is(err, providers.ErrUnavailable) {
		t.Fatalf("an enumeration past a search without its result: %+v %v", p, err)
	}
	restore()
	p, err := src.Enumerate(ctx, providers.EnumerateRequest{Scope: inbox, From: from, Limit: 50})
	if err != nil || len(p.Units) != 1 || len(p.Units[0].Changes) != 1 {
		t.Fatalf("%+v %v", p, err)
	}
	if c := p.Units[0].Changes[0]; c.Occurrence != kept || c.Size != int64(len(providerstest.Message(1))) || !c.Date.Equal(at) {
		t.Fatalf("a size and a date after a flag update: %+v", c)
	}
}
