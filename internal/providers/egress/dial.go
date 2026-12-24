package egress

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"strconv"
	"sync/atomic"
	"time"
)

// Dial opens a connection to the host's allowlisted CONNECT proxy (vsock
// 8000 in the enclave: enclave.ProviderEgressDial). The egress sends its own
// CONNECT over it.
type Dial func(ctx context.Context) (net.Conn, error)

// Config is what the transport and the IMAP dialer are given.
type Config struct {
	// Dial reaches the proxy; nil refuses every connection.
	Dial Dial
	// Roots verify every destination's certificate; nil is the image's
	// roots (Go's fallback roots compiled into the enclave).
	Roots *x509.CertPool
	// Log receives each refusal's kind (`egress_refused`), never a host, a
	// path, a header or anything a peer sent; nil discards.
	Log *slog.Logger
}

// ConnectReplyMax bounds the proxy's answer to a CONNECT.
const ConnectReplyMax = 4 << 10

// CallTimeout bounds one call: the connection, the handshake, the request
// and the whole answer (ADR 0042, "Egress").
const CallTimeout = 30 * time.Second

// The egress's errors. None holds a host, a path or a byte a peer sent.
var (
	// ErrRefused is a request or a dial the policy does not allow, refused
	// before anything is connected.
	ErrRefused = errors.New("egress_refused")
	// ErrProxy is a proxy that did not open the tunnel: an answer that is
	// not 200, or one longer than ConnectReplyMax.
	ErrProxy = errors.New("egress: the proxy did not open the tunnel")
	// ErrProtocol is a destination that negotiated another HTTP version
	// than the policy's.
	ErrProtocol = errors.New("egress: the destination negotiated another protocol")
	// ErrRedirect is an answer of status 3xx, which is never followed.
	ErrRedirect = errors.New("egress: a redirect is not followed")
	// ErrEncoding is an answer with a content encoding, which is never asked.
	ErrEncoding = errors.New("egress: an encoded answer")
	// ErrTooLarge is an answer's body past its route's bound.
	ErrTooLarge = errors.New("egress: the answer is too large")
	// ErrCertificate is a destination that did not prove the policy's name
	// against the roots.
	ErrCertificate = errors.New("egress: the destination did not prove its name")
	// ErrCall is any other failure of a call, joined with its context's
	// cause when the call's deadline or its caller ended it.
	ErrCall = errors.New("egress: the call failed")
)

// sanitize is err as one of the errors above: what the standard library
// returns may quote what a peer sent (a malformed status line, a
// certificate's names), and a caller that logged it would log it.
func sanitize(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	switch {
	case ctx.Err() != nil:
		return errors.Join(ErrCall, context.Cause(ctx))
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded):
		return errors.Join(ErrCall, context.DeadlineExceeded)
	case errors.Is(err, context.Canceled):
		return errors.Join(ErrCall, context.Canceled)
	}
	for _, known := range []error{ErrRefused, ErrProxy, ErrProtocol, ErrTooLarge} {
		if errors.Is(err, known) {
			return known
		}
	}
	if cv := (*tls.CertificateVerificationError)(nil); errors.As(err, &cv) {
		return ErrCertificate
	}
	return ErrCall
}

// refusals counts and logs refusals by kind.
type refusals struct {
	log   *slog.Logger
	count atomic.Uint64
}

func newRefusals(log *slog.Logger) *refusals {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &refusals{log: log}
}

// refuse logs a refusal of a kind and returns its error.
func (r *refusals) refuse(kind string) error {
	n := r.count.Add(1)
	r.log.Warn("egress_refused", "kind", kind, "refused", n)
	return errors.Join(ErrRefused, errors.New("egress: "+kind))
}

// tunnel opens a TLS connection to host:port through the proxy: CONNECT,
// its answer read a byte at a time to its blank line, then the handshake
// with host as SNI and as the name verified against roots, and verify's
// check of what it negotiated inside it, so a peer that fails it never
// sees the handshake end; nothing else written before it ends. ctx bounds
// all of it.
func tunnel(ctx context.Context, dial Dial, roots *x509.CertPool, host string, port int, alpn []string, verify func(tls.ConnectionState) error) (*tls.Conn, error) {
	if dial == nil {
		return nil, ErrProxy
	}
	conn, err := dial(ctx)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	if d, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(d)
	}
	target := net.JoinHostPort(host, strconv.Itoa(port))
	_, err = io.WriteString(conn, "CONNECT "+target+" HTTP/1.1\r\nHost: "+target+"\r\n\r\n")
	if err == nil {
		err = connected(conn)
	}
	var tc *tls.Conn
	if err == nil {
		tc = tls.Client(conn, &tls.Config{
			ServerName:       host,
			RootCAs:          roots,
			MinVersion:       tls.VersionTLS12,
			NextProtos:       alpn,
			VerifyConnection: verify,
		})
		err = tc.HandshakeContext(ctx)
	}
	if !stop() {
		err = context.Cause(ctx)
	}
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return tc, nil
}

// connected reads the proxy's answer to a CONNECT a byte at a time, so
// nothing past its blank line is taken from the tunnel, to at most
// ConnectReplyMax bytes: nil when its status is 200.
func connected(r io.Reader) error {
	var answer []byte
	b := make([]byte, 1)
	for !bytes.HasSuffix(answer, []byte("\r\n\r\n")) {
		if len(answer) == ConnectReplyMax {
			return ErrProxy
		}
		if _, err := io.ReadFull(r, b); err != nil {
			return errors.Join(ErrProxy, err)
		}
		answer = append(answer, b[0])
	}
	if !bytes.HasPrefix(answer, []byte("HTTP/1.1 200 ")) && !bytes.HasPrefix(answer, []byte("HTTP/1.0 200 ")) {
		return ErrProxy
	}
	return nil
}

// IMAPDialer connects to the policy's IMAP hosts and nothing else.
type IMAPDialer struct {
	policy  *Policy
	cfg     Config
	refused *refusals
	timeout time.Duration
}

// IMAP returns the IMAP dialer of p.
func (p *Policy) IMAP(cfg Config) *IMAPDialer {
	return &IMAPDialer{policy: p, cfg: cfg, refused: newRefusals(cfg.Log), timeout: CallTimeout}
}

// Dial connects to host on 993 through the proxy and returns the TLS
// connection once its handshake has ended, host verified (ADR 0042, "The
// connection"): a host that is not one of the policy's IMAP hosts, exactly,
// is refused before anything is dialled. ctx bounds the dial, the CONNECT
// and the handshake, and CallTimeout at most; each command's deadline is
// the caller's.
func (d *IMAPDialer) Dial(ctx context.Context, host string) (*tls.Conn, error) {
	dest := d.policy.destination(host, IMAP)
	if dest == nil {
		return nil, d.refused.refuse("imap_host")
	}
	ctx, cancel := context.WithTimeout(ctx, d.timeout)
	defer cancel()
	tc, err := tunnel(ctx, d.cfg.Dial, d.cfg.Roots, dest.Host, dest.Port, nil, nil)
	if err != nil {
		return nil, sanitize(ctx, err)
	}
	return tc, nil
}
