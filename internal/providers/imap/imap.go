// Package imap is the IMAP adapter (ADR 0042, "IMAP", pull request 6): the
// closed list of hosts (hosts.go), the wrapped connection that bounds every
// answer before go-imap's decoder reads it (wire.go), the command writer
// that lets only read-only commands reach the wire (writer.go), and the
// providers.Source and providers.IMAPLogin over them.
//
// It translates and decides nothing: what it returns are the facts an IMAP
// host gave in the step's own session, bounded, never a password, a name or
// a host's text in an error or a log line (it logs nothing). It reaches a
// host only through the dial it is given, the provider egress's IMAP dialer
// (internal/providers/egress, which pull request 9 composes with it), and
// checks what that dial negotiated before it writes a byte.
package imap

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-sasl"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
)

// Dial reaches a listed host on 993 and answers the TLS connection once its
// handshake has ended, the host's name verified: the egress's
// IMAPDialer.Dial.
type Dial func(ctx context.Context, host string) (*tls.Conn, error)

// Config is what an Adapter is made with.
type Config struct {
	// Dial reaches a host; nil reaches none.
	Dial Dial
	// Hosts are the closed list the adapter offers from; nil is the
	// image's (Candidates), of which only the verified are offered. Tests
	// give played hosts.
	Hosts []Host
	// Timeout is each command's; zero is CommandTimeout.
	Timeout time.Duration
}

// Adapter is the IMAP providers.Adapter and providers.IMAPLogin. It is safe
// for concurrent use and holds nothing of any mailbox but which accounts
// have a session open.
type Adapter struct {
	dial    Dial
	hosts   []Host
	timeout time.Duration

	mu   sync.Mutex
	open map[string]*session // each account's session, while it lives
}

var (
	_ providers.Adapter   = (*Adapter)(nil)
	_ providers.IMAPLogin = (*Adapter)(nil)
)

// New is an adapter over cfg's dial and the verified hosts of its list.
func New(cfg Config) *Adapter {
	list := cfg.Hosts
	if list == nil {
		list = candidates
	}
	a := &Adapter{dial: cfg.Dial, timeout: cfg.Timeout, open: map[string]*session{}}
	if a.timeout <= 0 {
		a.timeout = CommandTimeout
	}
	seen := map[string]bool{}
	for _, h := range list {
		if h.verified() && !seen[h.ID] {
			seen[h.ID] = true
			a.hosts = append(a.hosts, h.clone())
		}
	}
	return a
}

// Kind is IMAP.
func (a *Adapter) Kind() contracts.MailboxKind { return contracts.MailboxIMAP }

// Capabilities are IMAP's: a UID absent from a completed search, a greater
// UIDVALIDITY and [NONEXISTENT] prove a message gone; positions carry
// HIGHESTMODSEQ (CondStore) only when every host offered has CONDSTORE in
// its matrix, and none is offered without evidence.
func (a *Adapter) Capabilities() providers.Capabilities {
	cond := len(a.hosts) > 0
	for _, h := range a.hosts {
		cond = cond && h.CondStore
	}
	return providers.Capabilities{NotFoundIsEvidence: true, CondStore: cond}
}

// Hosts are the verified hosts of the closed list, in the order the app
// offers them: empty until a release verifies one, which leaves IMAP not
// ready.
func (a *Adapter) Hosts() []providers.IMAPHost {
	out := make([]providers.IMAPHost, 0, len(a.hosts))
	for _, h := range a.hosts {
		out = append(out, h.offer())
	}
	return out
}

// host is the offered host with id.
func (a *Adapter) host(id string) (Host, bool) {
	for _, h := range a.hosts {
		if h.ID == id {
			return h, true
		}
	}
	return Host{}, false
}

// Login dials a's host, checks TLS, authenticates once and logs out
// (providers.IMAPLogin): nothing of a is kept, logged or answered.
func (a *Adapter) Login(ctx context.Context, acct providers.IMAPAccount, b providers.Budget) error {
	s, err := a.connect(ctx, acct, b)
	if err != nil {
		return err
	}
	s.logout(ctx)
	return nil
}

// Open starts a step's session: the dial, TLS and the login, then the
// mailbox read through the session until Close or ctx's end. One session
// an account at a time: a second is refused (ErrBusy) while one is open.
func (a *Adapter) Open(ctx context.Context, c providers.Credential, b providers.Budget) (providers.Source, error) {
	if c.Kind != contracts.MailboxIMAP {
		return nil, providers.ErrInvalid
	}
	key := c.IMAP.Host + "\x00" + strings.ToLower(c.IMAP.Username)
	// The account's slot is held from here, so two Opens never both dial;
	// a session whose step has ended holds it no more, whether or not its
	// own goroutine has closed it yet.
	held := &session{opening: ctx}
	a.mu.Lock()
	if prev := a.open[key]; prev != nil && prev.live() {
		a.mu.Unlock()
		return nil, providers.ErrBusy
	}
	a.open[key] = held
	a.mu.Unlock()
	release := func(s *session) func() {
		return func() {
			a.mu.Lock()
			if a.open[key] == s {
				delete(a.open, key)
			}
			a.mu.Unlock()
		}
	}
	// Opening the session, its dial, greeting and login, has one call's
	// bound (providers.CallTimeout, the sixth review's U1), so a step has
	// room for its session and one call more.
	octx, cancel := providers.CallContext(ctx, a.timeout)
	s, err := a.connect(octx, c.IMAP, b)
	timedOut := providers.TimedOut(octx)
	cancel()
	if err != nil {
		release(held)()
		if timedOut {
			return nil, providers.ErrTimeout
		}
		return nil, err
	}
	s.opening = ctx
	a.mu.Lock()
	if a.open[key] == held {
		a.open[key] = s
	}
	a.mu.Unlock()
	s.release = release(s)
	s.stop = context.AfterFunc(ctx, func() { s.end(ctx.Err()) })
	return s, nil
}

// connect opens a session to acct: the host offered, the dial, the
// handshake's state checked, the greeting, the capabilities and the login,
// each command charged before it is written.
func (a *Adapter) connect(ctx context.Context, acct providers.IMAPAccount, b providers.Budget) (*session, error) {
	h, ok := a.host(acct.Host)
	if !ok || !usernameShape(acct.Username) || !passwordShape(acct.AppPassword.Reveal()) || b == nil {
		return nil, providers.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if a.dial == nil {
		return nil, providers.ErrUnavailable
	}
	tc, err := a.dial(ctx, h.Name)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var f *providers.Failure
		if errors.As(err, &f) {
			return nil, f
		}
		return nil, providers.ErrUnavailable
	}
	if !handshakeOK(tc, h.Name) {
		_ = tc.Close()
		return nil, providers.ErrUnavailable
	}
	return a.start(ctx, tc, h, acct, b)
}

// start runs a session over a connection whose TLS is checked: the wire
// under go-imap's client, then the login.
func (a *Adapter) start(ctx context.Context, conn net.Conn, h Host, acct providers.IMAPAccount, b providers.Budget) (*session, error) {
	w := newWire(conn, a.timeout)
	s := &session{a: a, host: h, w: w, budget: b}
	// Charged before the client exists: when the greeting carries no
	// capabilities, go-imap's client asks for them as soon as it reads it,
	// from a goroutine of its own, and a permit given after the greeting may
	// come too late.
	if err := s.charge(ctx); err != nil {
		_ = conn.Close()
		return nil, err
	}
	s.c = imapclient.New(w, &imapclient.Options{})
	stop := context.AfterFunc(ctx, func() { _ = w.fail(ctx.Err()) })
	defer stop()
	if err := s.login(ctx, acct); err != nil {
		s.kill()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	return s, nil
}

// handshakeOK checks what the dial negotiated, before anything is
// written: TLS 1.2 or later, its handshake ended, a chain verified against
// the roots, the listed name as SNI and on the certificate (T34). The
// egress checks the same; the adapter does not take it on trust.
func handshakeOK(tc *tls.Conn, name string) bool { return stateOK(tc.ConnectionState(), name) }

func stateOK(cs tls.ConnectionState, name string) bool {
	return cs.HandshakeComplete && cs.Version >= tls.VersionTLS12 && cs.ServerName == name &&
		len(cs.VerifiedChains) > 0 && len(cs.PeerCertificates) > 0 && cs.PeerCertificates[0].VerifyHostname(name) == nil
}

// login reads the greeting and the capabilities and authenticates:
// AUTHENTICATE PLAIN, or LOGIN when the host does not offer AUTH=PLAIN;
// LOGINDISABLED without AUTH=PLAIN is ErrLoginDisabled.
func (s *session) login(ctx context.Context, acct providers.IMAPAccount) error {
	if err := s.c.WaitGreeting(); err != nil {
		return s.fault(ctx, err)
	}
	if s.c.State() != imap.ConnStateNotAuthenticated {
		return providers.ErrUnavailable // PREAUTH: a session not this account's login made
	}
	caps := s.c.Caps() // on the permit start charged
	s.w.revoke()
	if caps == nil {
		return s.fault(ctx, nil)
	}
	if !caps.Has(imap.CapIMAP4rev1) && !caps.Has(imap.CapIMAP4rev2) {
		return providers.ErrUnavailable
	}
	plain := caps.Has(imap.AuthCap(sasl.Plain))
	if !plain && caps.Has(imap.CapLoginDisabled) {
		return providers.ErrLoginDisabled
	}
	// The command, and the CAPABILITY go-imap's client sends after it when
	// the answer does not carry the capabilities.
	if err := s.charge(ctx); err != nil {
		return err
	}
	if err := s.budget.Charge(ctx, 1); err != nil {
		return err
	}
	s.w.grantCaps()
	var err error
	if plain {
		err = s.c.Authenticate(sasl.NewPlainClient("", acct.Username, acct.AppPassword.Reveal()))
	} else {
		err = s.c.Login(acct.Username, acct.AppPassword.Reveal()).Wait()
	}
	s.w.revoke()
	if err != nil {
		return s.authFault(ctx, err)
	}
	if s.w.sawAuthCaps() {
		s.caps = s.c.Caps()
	} else {
		if err := s.charge(ctx); err != nil {
			return err
		}
		s.caps, err = s.c.Capability().Wait()
		s.w.revoke()
		if err != nil {
			return s.fault(ctx, err)
		}
	}
	if s.caps == nil {
		return providers.ErrUnavailable
	}
	return nil
}

// authFault is an authentication's refusal: AUTHENTICATIONFAILED, and the
// codes that say the same (or none), are a failed login; UNAVAILABLE and
// any other answer a host that could not log in now.
func (s *session) authFault(ctx context.Context, err error) error {
	var ierr *imap.Error
	if errors.As(err, &ierr) && ierr.Type == imap.StatusResponseTypeNo && s.w.failed() == nil {
		switch ierr.Code {
		case "", imap.ResponseCodeAuthenticationFailed, imap.ResponseCodeAuthorizationFailed, imap.ResponseCodeExpired:
			return providers.ErrAuthenticationFailed
		}
		return providers.ErrUnavailable
	}
	return s.fault(ctx, err)
}

// usernameShape is a username as typed: valid UTF-8 without control
// characters, 1 to 320 bytes.
func usernameShape(v string) bool {
	return v != "" && len(v) <= 320 && utf8.ValidString(v) && !hasControl(v)
}

// passwordShape is an app password: printable, 1 to 256 bytes.
func passwordShape(v string) bool {
	return v != "" && len(v) <= 256 && utf8.ValidString(v) && !hasControl(v)
}

func hasControl(v string) bool {
	return slices.ContainsFunc([]rune(v), func(r rune) bool { return r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) })
}
