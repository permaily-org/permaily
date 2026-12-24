package attestation_test

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha512"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"

	"github.com/permaily-org/permaily/pkg/attestation"
	"github.com/permaily-org/permaily/pkg/attestation/attestationtest"
)

// The tests in this file build attestation documents field by field, with
// a chain of their own, so that each check of Verify can be broken alone:
// every case changes one thing of a document that verifies, and names the
// check that must refuse it, by its sentinel error and by the words of its
// message, so that a later check that happens to refuse the same document
// does not hide a missing one.

// testChain is a root and an intermediate that issue leaves.
type testChain struct {
	root, inter       *x509.Certificate
	rootKey, interKey *ecdsa.PrivateKey
}

func p384(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func issueCert(t *testing.T, parent *x509.Certificate, parentKey crypto.Signer, pub any, cn string, isCA bool, from, to time.Time) *x509.Certificate {
	t.Helper()
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 64))
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             from,
		NotAfter:              to,
		BasicConstraintsValid: true,
		IsCA:                  isCA,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
	}
	if parent == nil {
		parent = tmpl
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, parentKey)
	if err != nil {
		t.Fatal(err)
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func newTestChain(t *testing.T, now time.Time) *testChain {
	t.Helper()
	rootKey, interKey := p384(t), p384(t)
	root := issueCert(t, nil, rootKey, &rootKey.PublicKey, "refusals-root", true, now.Add(-48*time.Hour), now.Add(48*time.Hour))
	inter := issueCert(t, root, rootKey, &interKey.PublicKey, "refusals-intermediate", true, now.Add(-48*time.Hour), now.Add(48*time.Hour))
	return &testChain{root: root, inter: inter, rootKey: rootKey, interKey: interKey}
}

// leaf issues a leaf for pub under the intermediate, valid from..to.
func (c *testChain) leaf(t *testing.T, pub any, from, to time.Time) *x509.Certificate {
	t.Helper()
	return issueCert(t, c.inter, c.interKey, pub, "refusals-enclave", false, from, to)
}

// docSpec is everything that goes into a document. sign turns it into the
// bytes Verify reads.
type docSpec struct {
	protected []byte
	payload   map[string]any
	// payloadRaw replaces the encoded payload when set.
	payloadRaw []byte
	// key signs the Sig_structure: an ECDSA key of any curve, r and s each
	// written in 48 bytes.
	key *ecdsa.PrivateKey
	// signedProtected, when set, is the protected header that is signed
	// in place of protected.
	signedProtected []byte
	// signature edits the signature after signing.
	signature func([]byte) []byte
}

func mustCBOR(t *testing.T, v any) []byte {
	t.Helper()
	b, err := cbor.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (d docSpec) sign(t *testing.T) []byte {
	t.Helper()
	payload := d.payloadRaw
	if payload == nil {
		payload = mustCBOR(t, d.payload)
	}
	signed := d.protected
	if d.signedProtected != nil {
		signed = d.signedProtected
	}
	tbs, err := attestation.SigStructure(signed, payload)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha512.Sum384(tbs)
	r, s, err := ecdsa.Sign(rand.Reader, d.key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	sig := make([]byte, 96)
	r.FillBytes(sig[:48])
	s.FillBytes(sig[48:])
	if d.signature != nil {
		sig = d.signature(sig)
	}
	return mustCBOR(t, []any{d.protected, map[any]any{}, payload, sig})
}

type refusalWorld struct {
	now      time.Time
	chain    *testChain
	leafKey  *ecdsa.PrivateKey
	leaf     *x509.Certificate
	nonce    []byte
	userData []byte
	pcrs     map[uint][]byte
}

func newRefusalWorld(t *testing.T) *refusalWorld {
	t.Helper()
	now := time.Now().Truncate(time.Millisecond)
	c := newTestChain(t, now)
	key := p384(t)
	return &refusalWorld{
		now:      now,
		chain:    c,
		leafKey:  key,
		leaf:     c.leaf(t, &key.PublicKey, now.Add(-time.Hour), now.Add(time.Hour)),
		nonce:    bytes.Repeat([]byte{0x11}, 32),
		userData: bytes.Repeat([]byte{0x22}, 32),
		pcrs:     attestationtest.PCRs(0x33),
	}
}

// good is a document that verifies with opts.
func (w *refusalWorld) good(t *testing.T) docSpec {
	t.Helper()
	return docSpec{
		protected: mustCBOR(t, map[int]int{1: -35}),
		payload: map[string]any{
			"module_id":   "i-refusals-enc0000000000000",
			"digest":      "SHA384",
			"timestamp":   uint64(w.now.UnixMilli()),
			"pcrs":        w.pcrs,
			"certificate": w.leaf.Raw,
			"cabundle":    [][]byte{w.chain.root.Raw, w.chain.inter.Raw},
			"public_key":  []byte("enclave public key"),
			"user_data":   w.userData,
			"nonce":       w.nonce,
		},
		key: w.leafKey,
	}
}

func (w *refusalWorld) opts() attestation.Options {
	return attestation.Options{Root: w.chain.root, Now: w.now, Nonce: w.nonce, UserData: w.userData, ExpectedPCRs: w.pcrs}
}

func TestVerifyAcceptsTheDocumentTheRefusalsStartFrom(t *testing.T) {
	w := newRefusalWorld(t)
	doc, err := attestation.Verify(w.good(t).sign(t), w.opts())
	if err != nil {
		t.Fatal(err)
	}
	if doc.ModuleID != "i-refusals-enc0000000000000" || !doc.Timestamp.Equal(w.now) ||
		!bytes.Equal(doc.Nonce, w.nonce) || !bytes.Equal(doc.UserData, w.userData) ||
		!bytes.Equal(doc.PublicKey, []byte("enclave public key")) || !bytes.Equal(doc.Certificate.Raw, w.leaf.Raw) ||
		len(doc.CABundle) != 2 || !bytes.Equal(doc.CABundle[1].Raw, w.chain.inter.Raw) || !bytes.Equal(doc.PCRs[2], w.pcrs[2]) {
		t.Fatalf("document %+v", doc)
	}
}

// Every check of Verify refuses a document that differs from one it
// accepts in the one thing the check is about.
func TestVerifyRefusesEachBrokenPart(t *testing.T) {
	w := newRefusalWorld(t)
	other := newTestChain(t, w.now)
	otherKey := p384(t)
	p256, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	edPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	// A second intermediate under the same root, which is not in the bundle.
	strayKey := p384(t)
	stray := issueCert(t, w.chain.root, w.chain.rootKey, &strayKey.PublicKey, "stray-intermediate", true, w.now.Add(-48*time.Hour), w.now.Add(48*time.Hour))
	strayLeaf := issueCert(t, stray, strayKey, &w.leafKey.PublicKey, "stray-enclave", false, w.now.Add(-time.Hour), w.now.Add(time.Hour))

	cases := []struct {
		name string
		doc  func(d *docSpec)
		raw  func(t *testing.T) []byte
		opts func(o *attestation.Options)
		want error
		text string
	}{
		// CBOR and COSE.
		{name: "not a COSE_Sign1 array", raw: func(t *testing.T) []byte { return mustCBOR(t, map[string]int{"document": 1}) }, want: attestation.ErrMalformed, text: "COSE_Sign1"},
		{name: "COSE_Sign1 of three members", raw: func(t *testing.T) []byte {
			return mustCBOR(t, []any{mustCBOR(t, map[int]int{1: -35}), map[any]any{}, []byte{}})
		}, want: attestation.ErrMalformed, text: "COSE_Sign1"},
		{name: "truncated CBOR", raw: func(t *testing.T) []byte {
			b := w.good(t).sign(t)
			return b[:len(b)-1]
		}, want: attestation.ErrMalformed, text: "COSE_Sign1"},
		{name: "protected header is not a map", doc: func(d *docSpec) { d.protected = mustCBOR(t, "ES384") }, want: attestation.ErrMalformed, text: "protected header"},
		{name: "protected header is not CBOR", doc: func(d *docSpec) { d.protected = []byte{0xff} }, want: attestation.ErrMalformed, text: "protected header"},
		{name: "algorithm ES256", doc: func(d *docSpec) { d.protected = mustCBOR(t, map[int]int{1: -7}) }, want: attestation.ErrMalformed, text: "unsupported algorithm -7"},
		{name: "no algorithm", doc: func(d *docSpec) { d.protected = mustCBOR(t, map[int]int{}) }, want: attestation.ErrMalformed, text: "unsupported algorithm 0"},
		{name: "payload is not a map", doc: func(d *docSpec) { d.payloadRaw = mustCBOR(t, []int{1, 2}) }, want: attestation.ErrMalformed, text: "payload"},
		{name: "payload field of the wrong type", doc: func(d *docSpec) { d.payload["timestamp"] = "now" }, want: attestation.ErrMalformed, text: "payload"},

		// Mandatory fields.
		{name: "digest SHA256", doc: func(d *docSpec) { d.payload["digest"] = "SHA256" }, want: attestation.ErrMalformed, text: "missing mandatory fields"},
		{name: "no digest", doc: func(d *docSpec) { delete(d.payload, "digest") }, want: attestation.ErrMalformed, text: "missing mandatory fields"},
		{name: "no module_id", doc: func(d *docSpec) { d.payload["module_id"] = "" }, want: attestation.ErrMalformed, text: "missing mandatory fields"},
		{name: "timestamp zero", doc: func(d *docSpec) { d.payload["timestamp"] = uint64(0) }, want: attestation.ErrMalformed, text: "missing mandatory fields"},
		{name: "no certificate", doc: func(d *docSpec) { d.payload["certificate"] = []byte{} }, want: attestation.ErrMalformed, text: "missing mandatory fields"},
		{name: "empty cabundle", doc: func(d *docSpec) { d.payload["cabundle"] = [][]byte{} }, want: attestation.ErrMalformed, text: "missing mandatory fields"},

		// Certificates that do not parse.
		{name: "certificate is not DER", doc: func(d *docSpec) { d.payload["certificate"] = []byte("not a certificate") }, want: attestation.ErrMalformed, text: "certificate:"},
		{name: "cabundle member is not DER", doc: func(d *docSpec) {
			d.payload["cabundle"] = [][]byte{w.chain.root.Raw, []byte("not a certificate")}
		}, want: attestation.ErrMalformed, text: "cabundle[1]"},

		// The signature.
		{name: "signing key is Ed25519", doc: func(d *docSpec) {
			d.payload["certificate"] = w.chain.leaf(t, edPub, w.now.Add(-time.Hour), w.now.Add(time.Hour)).Raw
		}, want: attestation.ErrSignature, text: "not ECDSA P-384"},
		{name: "signing key is P-256 and signs validly", doc: func(d *docSpec) {
			d.payload["certificate"] = w.chain.leaf(t, &p256.PublicKey, w.now.Add(-time.Hour), w.now.Add(time.Hour)).Raw
			d.key = p256
		}, want: attestation.ErrSignature, text: "not ECDSA P-384"},
		{name: "signature of 97 bytes with the same r and s", doc: func(d *docSpec) {
			d.signature = func(sig []byte) []byte { return append(append(bytes.Clone(sig[:48]), 0), sig[48:]...) }
		}, want: attestation.ErrSignature, text: "signature length 97"},
		{name: "signature of 95 bytes", doc: func(d *docSpec) {
			d.signature = func(sig []byte) []byte { return sig[:95] }
		}, want: attestation.ErrSignature, text: "signature length 95"},
		{name: "no signature", doc: func(d *docSpec) {
			d.signature = func([]byte) []byte { return nil }
		}, want: attestation.ErrSignature, text: "signature length 0"},
		{name: "signed by a key that is not the certificate's", doc: func(d *docSpec) { d.key = otherKey }, want: attestation.ErrSignature},
		{name: "signature does not cover this protected header", doc: func(d *docSpec) {
			d.protected = mustCBOR(t, map[int]int{1: -35, 3: 0})
			d.signedProtected = mustCBOR(t, map[int]int{1: -35})
		}, want: attestation.ErrSignature},
		{name: "s flipped", doc: func(d *docSpec) {
			d.signature = func(sig []byte) []byte { sig[95] ^= 1; return sig }
		}, want: attestation.ErrSignature},

		// The timestamp.
		{name: "timestamp past int64", doc: func(d *docSpec) { d.payload["timestamp"] = uint64(1) << 63 }, want: attestation.ErrMalformed, text: "timestamp out of range"},
		{name: "timestamp in the future", doc: func(d *docSpec) { d.payload["timestamp"] = uint64(w.now.Add(6 * time.Minute).UnixMilli()) }, want: attestation.ErrStale},
		{name: "older than MaxAge", doc: func(d *docSpec) { d.payload["timestamp"] = uint64(w.now.Add(-2 * time.Minute).UnixMilli()) }, opts: func(o *attestation.Options) { o.MaxAge = time.Minute }, want: attestation.ErrStale},

		// The chain.
		{name: "cabundle starts with another root", doc: func(d *docSpec) {
			d.payload["cabundle"] = [][]byte{other.root.Raw, w.chain.inter.Raw}
		}, want: attestation.ErrChain, text: "does not start with the trusted root"},
		{name: "cabundle starts with the intermediate", doc: func(d *docSpec) {
			d.payload["cabundle"] = [][]byte{w.chain.inter.Raw, w.chain.root.Raw}
		}, want: attestation.ErrChain, text: "does not start with the trusted root"},
		{name: "leaf issued by an intermediate not in the bundle", doc: func(d *docSpec) {
			d.payload["certificate"] = strayLeaf.Raw
		}, want: attestation.ErrChain, text: "x509"},
		{name: "intermediate of another root", doc: func(d *docSpec) {
			d.payload["cabundle"] = [][]byte{w.chain.root.Raw, other.inter.Raw}
		}, want: attestation.ErrChain, text: "x509"},
		{name: "leaf expired at the document's time", doc: func(d *docSpec) {
			d.payload["certificate"] = w.chain.leaf(t, &w.leafKey.PublicKey, w.now.Add(-3*time.Hour), w.now.Add(-2*time.Hour)).Raw
		}, want: attestation.ErrChain, text: "expired"},
		{name: "leaf not yet valid at the document's time", doc: func(d *docSpec) {
			d.payload["certificate"] = w.chain.leaf(t, &w.leafKey.PublicKey, w.now.Add(time.Hour), w.now.Add(2*time.Hour)).Raw
		}, want: attestation.ErrChain, text: "expired"},

		// Nonce, user data and PCRs.
		{name: "nonce asked, none in the document", doc: func(d *docSpec) { delete(d.payload, "nonce") }, want: attestation.ErrNonce},
		{name: "nonce one byte short", doc: func(d *docSpec) { d.payload["nonce"] = w.nonce[:31] }, want: attestation.ErrNonce},
		{name: "user data asked, none in the document", doc: func(d *docSpec) { delete(d.payload, "user_data") }, want: attestation.ErrUserData},
		{name: "PCR2 missing", doc: func(d *docSpec) {
			d.payload["pcrs"] = map[uint][]byte{0: w.pcrs[0], 1: w.pcrs[1]}
		}, opts: func(o *attestation.Options) { o.ExpectedPCRs = nil }, want: attestation.ErrMalformed, text: "PCR2 missing or wrong length"},
		{name: "PCR1 of SHA-256 length", doc: func(d *docSpec) {
			d.payload["pcrs"] = map[uint][]byte{0: w.pcrs[0], 1: w.pcrs[1][:32], 2: w.pcrs[2]}
		}, opts: func(o *attestation.Options) { o.ExpectedPCRs = nil }, want: attestation.ErrMalformed, text: "PCR1 missing or wrong length"},
		{name: "PCR2 alone zero", doc: func(d *docSpec) {
			d.payload["pcrs"] = map[uint][]byte{0: w.pcrs[0], 1: w.pcrs[1], 2: make([]byte, 48)}
		}, opts: func(o *attestation.Options) { o.ExpectedPCRs = nil }, want: attestation.ErrDebugMode},
		{name: "expected PCR the document lacks", opts: func(o *attestation.Options) {
			o.ExpectedPCRs = map[uint][]byte{8: bytes.Repeat([]byte{0x44}, 48)}
		}, want: attestation.ErrPCRMismatch, text: "PCR8"},
		{name: "one expected PCR differs", opts: func(o *attestation.Options) {
			o.ExpectedPCRs = map[uint][]byte{0: w.pcrs[0], 1: w.pcrs[1], 2: bytes.Repeat([]byte{0x34}, 48)}
		}, want: attestation.ErrPCRMismatch, text: "PCR2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var raw []byte
			if tc.raw != nil {
				raw = tc.raw(t)
			} else {
				d := w.good(t)
				if tc.doc != nil {
					tc.doc(&d)
				}
				raw = d.sign(t)
			}
			o := w.opts()
			if tc.opts != nil {
				tc.opts(&o)
			}
			doc, err := attestation.Verify(raw, o)
			if !errors.Is(err, tc.want) || doc != nil {
				t.Fatalf("Verify = %v, %v; want %v", doc, err, tc.want)
			}
			if !strings.Contains(err.Error(), tc.text) {
				t.Fatalf("Verify = %v; want the words %q", err, tc.text)
			}
		})
	}
}

// The chain is judged at the document's time, not at the verifier's: a
// document from a leaf that has since expired verifies when it is checked
// against its own time, and is refused when it is too old for the window.
func TestVerifyJudgesTheChainAtTheDocumentsTime(t *testing.T) {
	w := newRefusalWorld(t)
	then := w.now.Add(-150 * time.Minute)
	d := w.good(t)
	d.payload["certificate"] = w.chain.leaf(t, &w.leafKey.PublicKey, w.now.Add(-3*time.Hour), w.now.Add(-2*time.Hour)).Raw
	d.payload["timestamp"] = uint64(then.UnixMilli())
	raw := d.sign(t)
	o := w.opts()
	o.Now = then.Add(time.Minute)
	if _, err := attestation.Verify(raw, o); err != nil {
		t.Fatalf("checked at its own time: %v", err)
	}
	o.Now = w.now
	if _, err := attestation.Verify(raw, o); !errors.Is(err, attestation.ErrStale) {
		t.Fatalf("checked now: %v, want ErrStale", err)
	}
}

// Debug mode is a PCR of zeros alone: a measurement that begins or ends
// with a zero byte is an image like any other.
func TestVerifyTellsDebugModeFromAPCRWithZeroBytes(t *testing.T) {
	w := newRefusalWorld(t)
	for name, pcr := range map[string][]byte{
		"first byte zero": append([]byte{0}, bytes.Repeat([]byte{0x55}, 47)...),
		"last byte zero":  append(bytes.Repeat([]byte{0x55}, 47), 0),
		"one byte set":    append(make([]byte, 47), 1),
	} {
		t.Run(name, func(t *testing.T) {
			d := w.good(t)
			pcrs := map[uint][]byte{0: pcr, 1: pcr, 2: pcr}
			d.payload["pcrs"] = pcrs
			o := w.opts()
			o.ExpectedPCRs = pcrs
			if _, err := attestation.Verify(d.sign(t), o); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// MaxAge defaults to DefaultMaxAge in both directions.
func TestVerifyDefaultWindow(t *testing.T) {
	w := newRefusalWorld(t)
	for _, tc := range []struct {
		offset time.Duration
		want   error
	}{
		{-attestation.DefaultMaxAge + time.Second, nil},
		{attestation.DefaultMaxAge - time.Second, nil},
		{-attestation.DefaultMaxAge - time.Second, attestation.ErrStale},
		{attestation.DefaultMaxAge + time.Second, attestation.ErrStale},
	} {
		d := w.good(t)
		d.payload["timestamp"] = uint64(w.now.Add(tc.offset).UnixMilli())
		if _, err := attestation.Verify(d.sign(t), w.opts()); !errors.Is(err, tc.want) {
			t.Fatalf("offset %s: %v, want %v", tc.offset, err, tc.want)
		}
	}
}

func TestSPKIHashFromDERIsSPKIHash(t *testing.T) {
	w := newRefusalWorld(t)
	got := attestation.SPKIHashFromDER(w.leaf.RawSubjectPublicKeyInfo)
	if !bytes.Equal(got, attestation.SPKIHash(w.leaf)) || len(got) != 32 {
		t.Fatalf("%x", got)
	}
	if bytes.Equal(attestation.SPKIHashFromDER(w.chain.root.RawSubjectPublicKeyInfo), got) {
		t.Fatal("two keys, one hash")
	}
}

func TestParsePCRFileRefusals(t *testing.T) {
	h := strings.Repeat("ab", 48)
	full := `"PCR0":"` + h + `","PCR1":"` + h + `","PCR2":"` + h + `"`
	for name, tc := range map[string]struct{ in, text string }{
		"not JSON":                   {`{"PCR0":`, "unexpected end of JSON input"},
		"JSON and more":              {`{` + full + `} {}`, "invalid character"},
		"an array":                   {`["` + h + `"]`, "cannot unmarshal array"},
		"Measurements not an object": {`{"Measurements":["` + h + `"]}`, "Measurements:"},
		"a PCR that is a number":     {`{` + full + `,"PCR3":3}`, "PCR3:"},
		"a PCR that is not hex":      {`{` + full + `,"PCR4":"zz"}`, "PCR4:"},
		"PCR1 of SHA-256 length":     {`{"PCR0":"` + h + `","PCR1":"` + strings.Repeat("ab", 32) + `","PCR2":"` + h + `"}`, "PCR1 missing or not SHA-384"},
		"PCR2 missing":               {`{"PCR0":"` + h + `","PCR1":"` + h + `"}`, "PCR2 missing or not SHA-384"},
		"PCR2 under another name":    {`{"PCR0":"` + h + `","PCR1":"` + h + `","pcr2":"` + h + `"}`, "PCR2 missing or not SHA-384"},
	} {
		t.Run(name, func(t *testing.T) {
			pcrs, err := attestation.ParsePCRFile([]byte(tc.in))
			if err == nil || pcrs != nil {
				t.Fatalf("accepted %v", pcrs)
			}
			if !strings.HasPrefix(err.Error(), "pcrs: ") || !strings.Contains(err.Error(), tc.text) {
				t.Fatalf("err = %v, want the words %q", err, tc.text)
			}
		})
	}
	// Keys that only look like a PCR are ignored, whatever they hold.
	pcrs, err := attestation.ParsePCRFile([]byte(`{` + full + `,"PCRx":1,"PCR256":"zz","PCR-1":"zz","PCR8":"` + strings.Repeat("cd", 48) + `"}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(pcrs) != 4 || pcrs[8][0] != 0xcd || pcrs[0][0] != 0xab {
		t.Fatalf("pcrs %v", pcrs)
	}
}
