// Package imaptest is a played IMAP host for the IMAP adapter's tests (ADR
// 0042, "The client and its bounds"): go-imap v2's in-memory server
// (imapmemserver) behind go-imap's server, reached over TLS with a
// certificate of a test CA for the host's name, with a layer of its own on
// the wire (layer.go) that adds CONDSTORE, which the in-memory server lacks
// at v2.0.0-beta.9 (the spike's finding 6), plays scripted misbehaviour,
// keeps a transcript of the commands it was sent, and fails the test on any
// command that could change the mailbox, a body fetched without PEEK among
// them. Without CONDSTORE in its Options, the layer passes CONDSTORE's
// commands to the bare in-memory server, which answers them BAD: the model
// of a host without it (T206).
//
// A Server is one account at one host, and a providerstest.Mailbox of its
// INBOX. Tests only (depguard no-fakes-in-production).
package imaptest

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"log"
	"math/big"
	"net"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	pimap "github.com/permaily-org/permaily/internal/providers/imap"
	"github.com/permaily-org/permaily/internal/providers/providerstest"
)

// The played account.
const (
	HostID   = "played"
	HostName = "imap.played.test"
	Username = "me@played.test"
	Password = "played app password"
)

// Options shape a played host.
type Options struct {
	// CondStore: the layer answers CONDSTORE (EXAMINE's parameter,
	// HIGHESTMODSEQ, MODSEQ, CHANGEDSINCE) and advertises it.
	CondStore bool
	// SpecialUse: LIST answers the folders' RFC 6154 attributes and the
	// host advertises SPECIAL-USE. Without it, the folders are listed
	// without them, as a host that relies on pinned names.
	SpecialUse bool
	// ListExtended advertises LIST-EXTENDED.
	ListExtended bool
	// NoAuthPlain leaves AUTH=PLAIN out, so a client logs in with LOGIN;
	// LoginDisabled advertises LOGINDISABLED.
	NoAuthPlain, LoginDisabled bool
	// Greeting, when set, replaces the server's greeting line.
	Greeting string
	// ESearch answers UID SEARCH as an IMAP4rev2 host does (RFC 9051,
	// section 6.4.4): "* ESEARCH (TAG "<tag>") UID ALL <set>", and with no
	// ALL when nothing matched.
	ESearch bool
	// FlagUpdates puts a flag update of each message ("* 1 FETCH (UID 15
	// FLAGS ())") before its response to a fetch of sizes and dates, as a
	// host that tells of another client's change does.
	FlagUpdates bool
}

// Command is one command the host was sent.
type Command struct {
	Tag string
	// Name is upper case: "EXAMINE", "UID FETCH".
	Name string
	// Args are as sent; LOGIN's and AUTHENTICATE's are left out.
	Args string
}

// Line is a command's line as sent, without its tag ("UID FETCH 1:3
// (UID)"); LOGIN's and AUTHENTICATE's arguments left out.
func (c Command) Line() string {
	if c.Args == "" {
		return c.Name
	}
	return c.Name + " " + c.Args
}

// Reply is a script's answer to a command, instead of the server's.
type Reply struct {
	// Raw is written as is, "{tag}" replaced by the command's tag.
	Raw string
	// Close closes the connection after Raw.
	Close bool
	// Silent sends nothing and never answers (Raw ignored): a command
	// left without an answer.
	Silent bool
}

type message struct {
	raw  []byte
	date time.Time
}

type folder struct {
	roles    []imap.MailboxAttr
	validity uint32
	msgs     map[imap.UID]*message
	modseq   map[imap.UID]uint64
	highest  uint64
}

// Server is a played IMAP host with one account.
type Server struct {
	tb   testing.TB
	opts Options

	// Roots verify the host's certificate.
	Roots *x509.CertPool
	cert  tls.Certificate
	ca    *x509.Certificate
	caKey *ecdsa.PrivateKey

	ln   net.Listener
	srv  *imapserver.Server
	user *imapmemserver.User

	mu         sync.Mutex
	unanswered bool
	contradict bool
	script     func(Command) *Reply
	editTLS    func(*tls.Config)
	folders    map[string]*folder
	commands   []Command
	sessions   int
	most       int
}

// New starts a played host with INBOX, Archive (\Archive), Junk, Trash,
// Sent and Drafts.
func New(tb testing.TB, opts Options) *Server {
	tb.Helper()
	s := &Server{tb: tb, opts: opts, folders: map[string]*folder{}}
	s.ca, s.caKey = newCA(tb)
	s.Roots = x509.NewCertPool()
	s.Roots.AddCert(s.ca)
	s.cert = s.Leaf(tb, HostName)
	s.user = imapmemserver.NewUser(Username, Password)
	caps := imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapSASLIR: {}, imap.CapLiteralMinus: {}, imap.CapUnselect: {}}
	if !opts.NoAuthPlain {
		caps[imap.AuthCap("PLAIN")] = struct{}{}
	}
	if opts.LoginDisabled {
		caps[imap.CapLoginDisabled] = struct{}{}
	}
	if opts.CondStore {
		caps[imap.CapCondStore] = struct{}{}
	}
	if opts.SpecialUse {
		caps[imap.CapSpecialUse] = struct{}{}
	}
	if opts.ListExtended {
		caps[imap.CapListExtended] = struct{}{}
	}
	s.srv = imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return &session{s: s}, nil, nil
		},
		Caps:         caps,
		InsecureAuth: true, // TLS is the layer's, below the server
		Logger:       log.New(io.Discard, "", 0),
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	s.ln = ln
	go func() { _ = s.srv.Serve(&listener{Listener: ln, s: s}) }()
	tb.Cleanup(func() { _ = s.srv.Close() })
	for _, f := range []struct {
		name string
		role imap.MailboxAttr
	}{{"INBOX", ""}, {"Archive", imap.MailboxAttrArchive}, {"Junk", imap.MailboxAttrJunk}, {"Trash", imap.MailboxAttrTrash}, {"Sent", imap.MailboxAttrSent}, {"Drafts", imap.MailboxAttrDrafts}} {
		s.AddFolder(f.name, f.role)
	}
	return s
}

// SetScript makes script the host's: asked of every command the host is
// sent, a non-nil Reply its answer instead of the server's; nil, none.
func (s *Server) SetScript(script func(Command) *Reply) {
	s.mu.Lock()
	s.script = script
	s.mu.Unlock()
}

func (s *Server) scripted() func(Command) *Reply {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.script
}

// Unanswer makes the host complete each UID SEARCH with its tagged OK and
// no result, SEARCH or ESEARCH, until restore is called: an answer that is
// never evidence (providerstest.Unanswering).
func (s *Server) Unanswer(testing.TB) (restore func()) {
	s.mu.Lock()
	s.unanswered = true
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		s.unanswered = false
		s.mu.Unlock()
	}
}

// Contradict makes the host answer each UID SEARCH with a result that says
// two things, until restore is called: an ESEARCH whose second ALL names
// only the UIDs asked that the first left out (two SEARCH results without
// Options.ESearch), which go-imap's client would read as the second alone
// (providerstest.Contradicting).
func (s *Server) Contradict(testing.TB) (restore func()) {
	s.mu.Lock()
	s.contradict = true
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		s.contradict = false
		s.mu.Unlock()
	}
}

// SetTLS edits the host's TLS configuration for the connections after it.
func (s *Server) SetTLS(edit func(*tls.Config)) {
	s.mu.Lock()
	s.editTLS = edit
	s.mu.Unlock()
}

// Host is the played host as the adapter's closed list holds it: verified,
// with the matrix's cells as the options say, and the played folders' names
// pinned for a host without SPECIAL-USE.
func (s *Server) Host() pimap.Host {
	return pimap.Host{ //nolint:gosec // G101: the played host's data, no credential
		ID: HostID, Brand: "Played", Name: HostName, FailureDomain: "played", AppPassword: "required",
		AppPasswords: "https://played.test/app-passwords", VerifiedOn: "2026-12-24",
		SpecialUse: s.opts.SpecialUse, CondStore: s.opts.CondStore, Nonexistent: true, StableUIDValidity: true, Sessions: 2,
		Pinned: map[string][]string{`\Junk`: {"Junk"}, `\Trash`: {"Trash"}, `\Sent`: {"Sent"}, `\Drafts`: {"Drafts"}},
	}
}

// Account is the played account's login.
func Account() providers.IMAPAccount {
	return providers.IMAPAccount{Host: HostID, Username: Username, AppPassword: providers.NewSecret(Password)}
}

// Credential is the played account's credential.
func Credential() providers.Credential {
	return providers.Credential{Kind: contracts.MailboxIMAP, IMAP: Account()}
}

// Dial reaches the played host as the egress's IMAP dialer reaches a listed
// one: TCP, then TLS 1.2 or later with the name as SNI, verified against
// Roots. Any other name is refused.
func (s *Server) Dial(ctx context.Context, host string) (*tls.Conn, error) {
	return s.DialWith(ctx, host, &tls.Config{ServerName: host, RootCAs: s.Roots, MinVersion: tls.VersionTLS12})
}

// DialWith dials with cfg as the client's TLS configuration: a dialer that
// checks less than the egress does.
func (s *Server) DialWith(ctx context.Context, host string, cfg *tls.Config) (*tls.Conn, error) {
	if host != HostName {
		return nil, errors.New("imaptest: not the played host")
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", s.ln.Addr().String())
	if err != nil {
		return nil, err
	}
	tc := tls.Client(conn, cfg)
	if err := tc.HandshakeContext(ctx); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return tc, nil
}

// Adapter is an adapter that reaches this host, its only one, with each
// command's timeout.
func (s *Server) Adapter(timeout time.Duration) *pimap.Adapter {
	return pimap.New(pimap.Config{Dial: s.Dial, Hosts: []pimap.Host{s.Host()}, Timeout: timeout})
}

// Addr is the host's listening address.
func (s *Server) Addr() string { return s.ln.Addr().String() }

// ---- The mailbox ----

func (s *Server) memSession() *imapmemserver.UserSession {
	return imapmemserver.NewUserSession(s.user)
}

// AddFolder makes a folder with an RFC 6154 role ("" for none).
func (s *Server) AddFolder(name string, role imap.MailboxAttr) {
	if err := s.user.Create(name, nil); err != nil {
		s.tb.Fatalf("imaptest: create: %v", err)
	}
	data, err := s.memSession().Select(name, &imap.SelectOptions{ReadOnly: true})
	if err != nil {
		s.tb.Fatal(err)
	}
	f := &folder{validity: data.UIDValidity, msgs: map[imap.UID]*message{}, modseq: map[imap.UID]uint64{}, highest: 1}
	if role != "" {
		f.roles = []imap.MailboxAttr{role}
	}
	s.mu.Lock()
	s.folders[name] = f
	s.mu.Unlock()
}

// SetRoles gives a folder its special-use roles from now on (none: an
// ordinary folder), as LIST answers them.
func (s *Server) SetRoles(name string, roles ...imap.MailboxAttr) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f := s.folders[name]; f != nil {
		f.roles = slices.Clone(roles)
	}
}

// DeleteFolder deletes a folder: EXAMINE of it answers NO [NONEXISTENT].
func (s *Server) DeleteFolder(name string) {
	if err := s.user.Delete(name); err != nil {
		s.tb.Fatal(err)
	}
	s.mu.Lock()
	delete(s.folders, name)
	s.mu.Unlock()
}

// Recreate deletes a folder and makes it again under the same name with
// its messages: a greater UIDVALIDITY, its messages renumbered.
func (s *Server) Recreate(name string) {
	s.mu.Lock()
	f := s.folders[name]
	s.mu.Unlock()
	if f == nil {
		s.tb.Fatalf("imaptest: no folder %q", name)
	}
	uids := make([]imap.UID, 0, len(f.msgs))
	for u := range f.msgs {
		uids = append(uids, u)
	}
	slices.Sort(uids)
	s.DeleteFolder(name)
	role := imap.MailboxAttr("")
	if len(f.roles) > 0 {
		role = f.roles[0]
	}
	s.AddFolder(name, role)
	for _, u := range uids {
		s.AddTo(name, f.msgs[u].raw, f.msgs[u].date)
	}
}

// AddTo appends a message to a folder, dated date.
func (s *Server) AddTo(name string, raw []byte, date time.Time) providers.Occurrence {
	data, err := s.user.Append(name, literal{bytes.NewReader(raw), int64(len(raw))}, &imap.AppendOptions{Time: date})
	if err != nil {
		s.tb.Fatalf("imaptest: append: %v", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.folders[name]
	f.msgs[data.UID] = &message{raw: slices.Clone(raw), date: date}
	f.highest++
	f.modseq[data.UID] = f.highest
	return providers.Occurrence{Kind: contracts.MailboxIMAP, Folder: name, UIDValidity: data.UIDValidity, UID: uint32(data.UID)}
}

type literal struct {
	*bytes.Reader
	size int64
}

func (l literal) Size() int64 { return l.size }

// Expunge removes a message for good.
func (s *Server) Expunge(o providers.Occurrence) {
	sess := s.memSession()
	defer sess.Close()
	if _, err := sess.Select(o.Folder, nil); err != nil {
		s.tb.Fatal(err)
	}
	set := imap.UIDSetNum(imap.UID(o.UID))
	if err := sess.Store(nil, set, &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagDeleted}}, nil); err != nil {
		s.tb.Fatal(err)
	}
	if err := sess.Expunge(nil, &set); err != nil {
		s.tb.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.folders[o.Folder]
	delete(f.msgs, imap.UID(o.UID))
	delete(f.modseq, imap.UID(o.UID))
	f.highest++
}

// SetFlags replaces a message's flags, as another client of the account
// would: its MODSEQ and the folder's HIGHESTMODSEQ go up.
func (s *Server) SetFlags(o providers.Occurrence, flags ...imap.Flag) {
	sess := s.memSession()
	defer sess.Close()
	if _, err := sess.Select(o.Folder, nil); err != nil {
		s.tb.Fatal(err)
	}
	if err := sess.Store(nil, imap.UIDSetNum(imap.UID(o.UID)), &imap.StoreFlags{Op: imap.StoreFlagsSet, Silent: true, Flags: flags}, nil); err != nil {
		s.tb.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.folders[o.Folder]
	f.highest++
	f.modseq[imap.UID(o.UID)] = f.highest
}

// SetModSeq sets a message's MODSEQ and a folder's HIGHESTMODSEQ as a
// fixture gives them (RFC 7162's examples).
func (s *Server) SetModSeq(name string, highest uint64, modseq map[uint32]uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.folders[name]
	f.highest = highest
	for u, m := range modseq {
		f.modseq[imap.UID(u)] = m
	}
}

// ModSeq is a message's MODSEQ and its folder's HIGHESTMODSEQ.
func (s *Server) ModSeq(o providers.Occurrence) (uint64, uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.folders[o.Folder]
	return f.modseq[imap.UID(o.UID)], f.highest
}

// Commands are the commands the host was sent, in order.
func (s *Server) Commands() []Command {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.commands)
}

// Sessions is how many connections are open now, and Most the most at once.
func (s *Server) Sessions() (now, most int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions, s.most
}

// ---- providerstest.Mailbox ----

var (
	_ providerstest.Mailbox       = (*Server)(nil)
	_ providerstest.Unanswering   = (*Server)(nil)
	_ providerstest.Contradicting = (*Server)(nil)
)

// Scope is INBOX.
func (s *Server) Scope() providers.Scope {
	return providers.Scope{Kind: contracts.MailboxIMAP, Folder: "INBOX"}
}

// Add appends raw to INBOX.
func (s *Server) Add(_ testing.TB, raw []byte, date time.Time) providers.Occurrence {
	return s.AddTo("INBOX", raw, date)
}

// AddExcluded appends raw to Junk.
func (s *Server) AddExcluded(_ testing.TB, raw []byte, date time.Time) providers.Occurrence {
	return s.AddTo("Junk", raw, date)
}

// Delete expunges a message.
func (s *Server) Delete(_ testing.TB, o providers.Occurrence) { s.Expunge(o) }

// Exclude moves a message to Junk: a new occurrence.
func (s *Server) Exclude(_ testing.TB, o providers.Occurrence) providers.Occurrence {
	return s.Move(o, "Junk")
}

// Move moves a message to another folder: expunged from one, a new UID in
// the other.
func (s *Server) Move(o providers.Occurrence, to string) providers.Occurrence {
	s.mu.Lock()
	m := s.folders[o.Folder].msgs[imap.UID(o.UID)]
	s.mu.Unlock()
	moved := s.AddTo(to, m.raw, m.date)
	s.Expunge(o)
	return moved
}

// LosePosition makes every folder again: a greater UIDVALIDITY each.
func (s *Server) LosePosition(testing.TB) {
	s.mu.Lock()
	names := make([]string, 0, len(s.folders))
	for n := range s.folders {
		names = append(names, n)
	}
	s.mu.Unlock()
	sort.Strings(names)
	for _, n := range names {
		s.Recreate(n)
	}
}

// Requests counts the commands the host was sent.
func (s *Server) Requests() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.commands)
}

// ---- go-imap's server session ----

// session is the in-memory server's session, with LIST answered from the
// played folders and their roles, and a SELECT that would write refused.
type session struct {
	s *Server
	imapserver.Session
}

func (ss *session) Login(username, password string) error {
	if username != Username || password != Password {
		return imapserver.ErrAuthFailed
	}
	ss.Session = imapmemserver.NewUserSession(ss.s.user)
	return nil
}

func (ss *session) Close() error {
	if ss.Session != nil {
		return ss.Session.Close()
	}
	return nil
}

func (ss *session) Select(name string, opts *imap.SelectOptions) (*imap.SelectData, error) {
	if opts == nil || !opts.ReadOnly {
		ss.s.tb.Errorf("imaptest: SELECT %q, which may write", name)
	}
	return ss.Session.Select(name, opts)
}

// List answers every played folder, with its roles when the host has
// SPECIAL-USE.
func (ss *session) List(w *imapserver.ListWriter, _ string, patterns []string, _ *imap.ListOptions) error {
	ss.s.mu.Lock()
	names := make([]string, 0, len(ss.s.folders))
	for n := range ss.s.folders {
		names = append(names, n)
	}
	sort.Strings(names)
	data := make([]imap.ListData, 0, len(names))
	for _, n := range names {
		d := imap.ListData{Mailbox: n, Delim: '/'}
		if ss.s.opts.SpecialUse {
			d.Attrs = slices.Clone(ss.s.folders[n].roles)
		}
		data = append(data, d)
	}
	ss.s.mu.Unlock()
	if len(patterns) != 1 || patterns[0] != "*" {
		ss.s.tb.Errorf("imaptest: LIST %q", patterns)
	}
	for i := range data {
		if err := w.WriteList(&data[i]); err != nil {
			return err
		}
	}
	return nil
}

// ---- TLS ----

func newCA(tb testing.TB) (*x509.Certificate, *ecdsa.PrivateKey) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		tb.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "imaptest CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		tb.Fatal(err)
	}
	ca, err := x509.ParseCertificate(der)
	if err != nil {
		tb.Fatal(err)
	}
	return ca, key
}

// Leaf is a certificate for name from the host's CA.
func (s *Server) Leaf(tb testing.TB, name string) tls.Certificate {
	return leaf(tb, name, s.ca, s.caKey)
}

// SelfSigned is a certificate for name that no root vouches for.
func SelfSigned(tb testing.TB, name string) tls.Certificate {
	ca, key := newCA(tb)
	return leaf(tb, name, ca, key)
}

func leaf(tb testing.TB, name string, ca *x509.Certificate, caKey *ecdsa.PrivateKey) tls.Certificate {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		tb.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name}, DNSNames: []string{name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		tb.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// tlsConfig is the host's TLS configuration.
func (s *Server) tlsConfig() *tls.Config {
	cfg := &tls.Config{Certificates: []tls.Certificate{s.cert}, MinVersion: tls.VersionTLS12}
	s.mu.Lock()
	edit := s.editTLS
	s.mu.Unlock()
	if edit != nil {
		edit(cfg)
	}
	return cfg
}

// listener hands go-imap's server each connection after its TLS handshake,
// through the layer.
type listener struct {
	net.Listener
	s *Server
}

func (l *listener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		tc := tls.Server(conn, l.s.tlsConfig())
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err = tc.HandshakeContext(ctx)
		cancel()
		if err != nil {
			_ = conn.Close()
			continue
		}
		return newLayer(l.s, tc), nil
	}
}

func (s *Server) record(c Command) {
	s.mu.Lock()
	s.commands = append(s.commands, c)
	s.mu.Unlock()
}

// names a write command.
func writes(name, args string) bool {
	switch name {
	case "CAPABILITY", "LOGIN", "AUTHENTICATE", "ENABLE", "LIST", "EXAMINE", "NOOP", "LOGOUT", "UID SEARCH", "SEARCH":
		return false
	case "UID FETCH", "FETCH":
		up := strings.ToUpper(args)
		return strings.Contains(strings.ReplaceAll(up, "BODY.PEEK[", ""), "BODY[") || strings.Contains(up, "RFC822 ") ||
			strings.Contains(up, "RFC822)") || strings.Contains(up, "RFC822.TEXT")
	}
	return true
}
