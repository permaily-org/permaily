// Package msgauth checks DKIM signatures of incoming mail. DNS lookups go over
// DNS-over-HTTPS from inside the enclave (through the egress proxy, TLS end to
// end), so the untrusted parent instance cannot forge the answers.
package msgauth

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/emersion/go-msgauth/dkim"

	"github.com/permaily-org/permaily/internal/inbox"
)

// MaxSignatures bounds the work per message.
const MaxSignatures = 5

// LookupTXT resolves TXT records.
type LookupTXT func(ctx context.Context, name string) ([]string, error)

// DKIM returns an inbox.Authenticator that verifies DKIM signatures of
// forwarded mail. It hands go-msgauth the message as a bytes.Reader, so a
// body canonicalizer receives what go-msgauth's reader buffered after the
// header and then the rest of the body in one write, as it always has (ADR
// 0042, "Memory", J4 and L7): forwarded mail is not held to Preflight's
// bounds, and smaller writes would make a canonicalizer rescan an unbounded
// held run at each one.
func DKIM(lookup LookupTXT) inbox.Authenticator {
	return func(ctx context.Context, raw []byte) []inbox.AuthResult {
		return verify(ctx, lookup, bytes.NewReader(raw))
	}
}

// ImportAuthenticator verifies the DKIM signatures of a provider import.
type ImportAuthenticator func(ctx context.Context, raw []byte) ([]inbox.AuthResult, error)

// ImportDKIM returns the authenticator of provider imports (ADR 0042,
// "Sync": "Memory", where "Two changes to internal/msgauth, from pull
// request 1" are stated, and "Too complex"; choices 43, 49 and 51).
//
// Its contract with the provider ingress (Import):
//
//   - It runs Preflight on raw before go-msgauth reads a byte. A message
//     that passes a bound returns no results and an error that matches
//     ErrTooComplex (a *TooComplexError): Import counts it as too_complex
//     and does not store it. Import still runs Preflight itself before its
//     parser, and when DKIM is not approved.
//   - Otherwise it returns the same results DKIM would over the same bytes
//     and a nil error. go-msgauth reads the body through a reader that does
//     not offer io.WriterTo, so each body canonicalizer receives writes of
//     at most 4 KiB, on the single-signature path and through the pipes of
//     the multi-signature one, and never a copy of the whole body.
//   - A DNS-over-HTTPS reply refused by its bounds (DoH.LookupTXT) is a
//     temporary failure: that signature's Result is go-msgauth's
//     "fail: dkim: key unavailable: ..." and the error behind it matches
//     ErrResolverTemporary. Import stores the message with that result.
//   - At most MaxSignatures signatures are verified, the rest ignored.
//
// Import calls it within the raw class's reservation (16 MiB for DKIM,
// "Memory"); TestDKIMStageWithinItsAllowance measures it.
func ImportDKIM(lookup LookupTXT) ImportAuthenticator {
	return func(ctx context.Context, raw []byte) ([]inbox.AuthResult, error) {
		if err := Preflight(raw); err != nil {
			return nil, err
		}
		return verify(ctx, lookup, readerOnly{bytes.NewReader(raw)}), nil
	}
}

// readerOnly hides every method of its reader but Read, io.WriterTo above
// all: bufio.Reader.WriteTo would otherwise hand a canonicalizer the rest of
// the body in one write, which it copies whole.
type readerOnly struct{ r io.Reader }

func (r readerOnly) Read(p []byte) (int, error) { return r.r.Read(p) }

func verify(ctx context.Context, lookup LookupTXT, r io.Reader) []inbox.AuthResult {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	verifications, err := dkim.VerifyWithOptions(r, &dkim.VerifyOptions{
		LookupTXT:        func(name string) ([]string, error) { return lookup(ctx, name) },
		MaxVerifications: MaxSignatures,
	})
	if err != nil && !errors.Is(err, dkim.ErrTooManySignatures) {
		return []inbox.AuthResult{{Method: "dkim", Result: "fail: " + err.Error()}}
	}
	out := make([]inbox.AuthResult, 0, len(verifications))
	for _, v := range verifications {
		r := inbox.AuthResult{Method: "dkim", Domain: strings.ToLower(v.Domain), Result: "pass"}
		for _, k := range v.HeaderKeys {
			r.Headers = append(r.Headers, strings.ToLower(strings.TrimSpace(k)))
		}
		if v.Err != nil {
			r.Result = "fail: " + v.Err.Error()
			// go-msgauth refuses a signature with l= (it signs only part
			// of the body); the check of Gmail's confirmation is told so.
			r.BodyLimited = strings.Contains(v.Err.Error(), "body length")
		}
		out = append(out, r)
	}
	return out
}
