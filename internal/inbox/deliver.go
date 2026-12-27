package inbox

import (
	"context"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/permaily-org/permaily/internal/envelope"
	"github.com/permaily-org/permaily/internal/store"
)

// A delivery into one mailbox (ADR 0026, "The claim, and the order of
// writes"): the message is claimed first, by a seen# entry named by an HMAC
// of the envelope sender and the SHA-256 of the raw message, which fixes its
// identifier, when it was received and when it expires; then its parts are
// written so that it becomes visible last (the raw object, the search entry
// and any confirmation entry, the message item); then the claim is marked
// stored. Every later try, through any enclave, writes the same keys with the
// same fixed fields, so a crash never loses a message and never stores it
// twice while its claim lives.

// ErrClaimed is a message another delivery is storing in the mailbox now: its
// claim is younger than the writer's ClaimStale, or the claim was contended
// twice. The sender's retry finds it stored, or takes the claim over.
var ErrClaimed = errors.New("inbox: another delivery of the message is storing it")

// Partition is where a mailbox's messages and entries are.
func Partition(mailboxID string) string { return "mailbox#" + mailboxID }

// NewMessageID returns a message identifier: 32 hexadecimal characters, the
// time first, so an identifier says when its message arrived and sorts by it.
func NewMessageID(t time.Time) string {
	r := make([]byte, 8)
	_, _ = rand.Read(r)                                                       // crypto/rand does not fail
	return fmt.Sprintf("%016x", uint64(t.UnixNano())) + hex.EncodeToString(r) //nolint:gosec // time is after 1970
}

// seenPurpose derives, from a mailbox's key, the key of its seen# names.
const seenPurpose = "permaily seen v1"

// SeenKey is the name of a message's seen# entry in a mailbox, after KeySeen:
// the hex HMAC, under a key derived from the mailbox's, of the envelope
// sender and the SHA-256 of the raw message. It says nothing of either to
// whoever reads the table.
func SeenKey(mailboxKey []byte, from string, raw []byte) (string, error) {
	k, err := hkdf.Key(sha256.New, mailboxKey, nil, seenPurpose, sha256.Size)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	mac := hmac.New(sha256.New, k)
	mac.Write([]byte(from))
	mac.Write([]byte{0})
	mac.Write(sum[:])
	return hex.EncodeToString(mac.Sum(nil)), nil
}

// ProviderSeenKey is the name of a provider message's claim in a mailbox,
// after KeySeen (ADR 0042, "Records and layout"): "p", the hex HMAC of the
// occurrence's scope, ".", the hex HMAC of its identifier within the scope,
// each under the key SeenKey's names are under. So the claims of one scope
// share ProviderSeenPrefix, and whoever reads the table sees how many a
// scope has, never a folder or an identifier.
func ProviderSeenKey(mailboxKey []byte, scope, identifier string) (string, error) {
	prefix, err := ProviderSeenPrefix(mailboxKey, scope)
	if err != nil {
		return "", err
	}
	k, err := hkdf.Key(sha256.New, mailboxKey, nil, seenPurpose, sha256.Size)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, k)
	mac.Write([]byte(identifier))
	return prefix + hex.EncodeToString(mac.Sum(nil)), nil
}

// ProviderSeenPrefix is what the names of every claim of one scope start
// with, after KeySeen: "p", the hex HMAC of the scope, and ".".
func ProviderSeenPrefix(mailboxKey []byte, scope string) (string, error) {
	k, err := hkdf.Key(sha256.New, mailboxKey, nil, seenPurpose, sha256.Size)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, k)
	mac.Write([]byte(scope))
	return "p" + hex.EncodeToString(mac.Sum(nil)) + ".", nil
}

// OpenSeen opens a seen# entry of the box: the claim or the mark it holds.
func OpenSeen(b Box, e *store.Entry) (*SeenEntry, error) {
	var s SeenEntry
	if err := openJSON(b, e.Value, PurposeSeen, e.Key, &s, envelope.OpenText); err != nil {
		return nil, err
	}
	return &s, nil
}

// SealSeen is the sealed value of a seen# entry of the box at key. Every
// write of a claim passes here, so here a stored claim loses a refusal's
// reason, whichever path stored it (an import's mark, a Keep, a takeover of
// a claim the person deleted, the person's delete itself): a content reason
// is kept only until the copy is stored, and no later deleting or gone
// brings it back (the fifth review of #310, S4). s is changed as sealed.
func SealSeen(b Box, key string, s *SeenEntry) ([]byte, error) {
	if s.State == SeenStored && s.Provider != nil {
		s.Provider.Refused = ""
	}
	return sealJSON(b, s, PurposeSeen, key)
}

// Writer writes deliveries into mailboxes.
type Writer struct {
	Entries store.Entries
	Parts   store.MessageParts
	Now     func() time.Time
	// SeenFor is how long a claim's entry lives from the first receipt, and
	// ClaimStale how long a claim stands before another delivery takes it
	// over (mailboxes.SeenFor, mailboxes.ClaimStale).
	SeenFor    time.Duration
	ClaimStale time.Duration
	// Deleter deletes what Store wrote of a message the person deleted while
	// it was being written (ADR 0042, G1): the Reader on the same store. A
	// Writer without one (a test of the writer alone) does not read the
	// deletion mark again after the item.
	Deleter Deleter
}

// Deleter is what a Writer needs of the Reader: its Delete.
type Deleter interface {
	Delete(ctx context.Context, b Box, ids []string) (int, error)
}

// ErrDeleted is a message the person deleted while Store wrote it (ADR
// 0042, "Storing", G1): Store read its deletion mark after the item, deleted
// what it wrote through Reader.Delete, which marked the claim stored, and
// nothing of it stays visible. For the delivery it is done.
var ErrDeleted = errors.New("inbox: the message was deleted while it was stored")

// Claim is a delivery's claim on a message in one mailbox.
type Claim struct {
	Seen  SeenEntry
	key   string
	entry *store.Entry
	// expires is the entry's own expiry when the caller fixes it (a
	// provider claim lives as long as its copy, ADR 0042); zero for
	// ReceivedAt plus the Writer's SeenFor.
	expires time.Time
}

// ClaimAt is a claim as its caller read or last wrote it at key and
// version, expiring at expires: how a provider claim (ADR 0042), whose
// transitions the mailboxes service writes, is given to Store.
func ClaimAt(key string, seen SeenEntry, version uint64, expires time.Time) *Claim {
	return &Claim{key: key, Seen: seen, entry: &store.Entry{Key: key, Version: version, ExpiresAt: expires}, expires: expires}
}

// Key is the claim's key in its mailbox's partition.
func (c *Claim) Key() string { return c.key }

// Version is the version of the claim's entry as last read or written.
func (c *Claim) Version() uint64 {
	if c.entry == nil {
		return 0
	}
	return c.entry.Version
}

// Stored reports whether the message is stored in the mailbox already.
func (c *Claim) Stored() bool { return c.Seen.Stored }

// provider says the claim is a provider message's (ADR 0042), whose
// effects its state orders: Mark never writes over another version of it.
func (c *Claim) provider() bool { return strings.HasPrefix(c.key, KeySeenProvider) }

func (w *Writer) now() time.Time { return w.Now().UTC() }

// Claim claims the message named seen in the box, or finds it stored: a
// claim made now fixes a new identifier, now as when it was received, the
// retention given and the expiry they make; a claim older than ClaimStale is
// taken over at the version read, keeping what it fixed. ErrClaimed when a
// younger claim stands, or when the entry was contended twice.
func (w *Writer) Claim(ctx context.Context, b Box, seen string, retentionDays int) (*Claim, error) {
	key := KeySeen + seen
	for range 2 {
		e, err := w.Entries.GetEntry(ctx, Partition(b.MailboxID), key)
		if errors.Is(err, store.ErrNotFound) {
			now := w.now()
			c := &Claim{key: key, Seen: SeenEntry{
				Message: NewMessageID(now), ReceivedAt: now, ExpiresAt: now.AddDate(0, 0, retentionDays),
				RetentionDays: retentionDays, ClaimedAt: now,
			}}
			if err := w.putSeen(ctx, b, c, 0); err == nil {
				return c, nil
			} else if !errors.Is(err, store.ErrExists) && !errors.Is(err, store.ErrConflict) {
				return nil, err
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		c := &Claim{key: key, entry: e}
		if err := openJSON(b, e.Value, PurposeSeen, key, &c.Seen, envelope.OpenText); err != nil {
			return nil, err
		}
		if c.Seen.Stored {
			return c, nil
		}
		if age := w.now().Sub(c.Seen.ClaimedAt); age < w.ClaimStale {
			return nil, ErrClaimed
		}
		// A takeover first reads the deletion mark of the message the claim
		// fixed (ADR 0042, T121): a copy the person deleted while its first
		// writer was stopped is not written again, and the claim is marked
		// stored, so no later try writes it either.
		gone, err := w.Gone(ctx, b, c.Seen.Message)
		if err != nil {
			return nil, err
		}
		if gone {
			c.Seen.Stored, c.Seen.StoredAt = true, w.now()
		} else {
			c.Seen.ClaimedAt = w.now()
		}
		if err := w.putSeen(ctx, b, c, e.Version); err == nil {
			return c, nil
		} else if !errors.Is(err, store.ErrExists) && !errors.Is(err, store.ErrConflict) {
			return nil, err
		}
	}
	return nil, ErrClaimed
}

// Gone reports whether the deletion mark of the message is there (ADR 0028's
// mark, written before anything of it is deleted). A failed read is an
// error, never an answer.
func (w *Writer) Gone(ctx context.Context, b Box, message string) (bool, error) {
	_, err := w.Entries.GetEntry(ctx, GonePartition, GoneKey(b.MailboxID, message))
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, store.ErrNotFound):
		return false, nil
	}
	return false, err
}

func (w *Writer) putSeen(ctx context.Context, b Box, c *Claim, version uint64) error {
	sealed, err := sealJSON(b, c.Seen, PurposeSeen, c.key)
	if err != nil {
		return err
	}
	expires := c.expires
	if expires.IsZero() {
		expires = c.Seen.ReceivedAt.Add(w.SeenFor)
	}
	e := &store.Entry{Partition: Partition(b.MailboxID), Key: c.key, Value: sealed, Version: version, ExpiresAt: expires}
	if err := w.Entries.PutEntry(ctx, e); err != nil {
		return err
	}
	c.entry = e
	return nil
}

// Store writes the message's parts under what the claim fixed, in the order
// that makes it visible last: the raw object, the search entry and, for a
// confirmation, its entry, then the message item, whose meta names the
// claim (StoredMeta.Claim). What an earlier try wrote is there already and
// counts as written. Then it reads the message's deletion mark again (ADR
// 0042, G1): when the person deleted the message meanwhile, it deletes what
// it wrote through the Deleter and answers ErrDeleted. That read is the fast
// path only; the sweep's pass over the mark is the durable one (H1).
func (w *Writer) Store(ctx context.Context, b Box, c *Claim, p *Parsed, raw []byte, confirm *ConfirmEntry) error {
	id := c.Seen.Message
	// The metadata as written, within MaxMetaBytes whatever delivery added
	// to it after parsing (the envelope sender, the signatures' results).
	bounded := p.Meta
	bounded.Claim = c.key
	bounded.Attachments = slices.Clone(bounded.Attachments)
	bounded.Auth = slices.Clone(bounded.Auth)
	boundMeta(&bounded)
	meta, err := json.Marshal(bounded)
	if err != nil {
		return err
	}
	sealedMeta, err := envelope.Seal(b.Key, meta, envelope.AAD(PurposeMeta, b.MailboxID, id))
	if err != nil {
		return err
	}
	sealedRaw, err := envelope.Seal(b.Key, raw, envelope.AAD(PurposeRaw, b.MailboxID, id))
	if err != nil {
		return err
	}
	m := &store.Message{
		MailboxID: b.MailboxID, ID: id, ReceivedAt: c.Seen.ReceivedAt, ExpiresAt: c.Seen.ExpiresAt,
		Size: len(raw), RetentionDays: c.Seen.RetentionDays, Meta: sealedMeta,
	}
	// Every store call is made under a context that has not ended: a
	// call made after a caller's deadline reaches nothing, and none is
	// made (ADR 0042, T196, found by its fault sweeps).
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := w.Parts.PutRaw(ctx, m, sealedRaw); err != nil && !errors.Is(err, store.ErrExists) {
		return err
	}
	search := SearchEntry{From: p.Meta.From, Subject: p.Meta.Subject, Text: p.Text, ReceivedAt: c.Seen.ReceivedAt, Cut: p.TextCut}
	if err := w.putOnce(ctx, b, KeySearch+id, PurposeSearch, id, search, c.Seen.ExpiresAt); err != nil {
		return err
	}
	if confirm != nil {
		if err := w.putOnce(ctx, b, KeyConfirm+id, PurposeConfirm, id, confirm, confirm.Ends); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := w.Parts.PutItem(ctx, m); err != nil {
		return err
	}
	if w.Deleter == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	gone, err := w.Gone(ctx, b, id)
	if err != nil {
		return err
	}
	if !gone {
		return nil
	}
	if _, err := w.Deleter.Delete(ctx, b, []string{id}); err != nil {
		return err
	}
	return ErrDeleted
}

// putOnce writes a sealed entry at version 0: one there already is an
// earlier try's of the same delivery.
func (w *Writer) putOnce(ctx context.Context, b Box, key, purpose, bound string, v any, expires time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	sealed, err := sealJSON(b, v, purpose, bound)
	if err != nil {
		return err
	}
	err = w.Entries.PutEntry(ctx, &store.Entry{Partition: Partition(b.MailboxID), Key: key, Value: sealed, ExpiresAt: expires})
	if err != nil && !errors.Is(err, store.ErrExists) {
		return err
	}
	return nil
}

// errNotMarked is a mark that could not be written: the entry holds neither
// this message's mark nor its claim. The delivery fails, and the sender's
// retry claims again.
var errNotMarked = errors.New("inbox: the claim of a message changed before its mark")

// Mark marks the claim stored, at the version of the claim; Store wrote every
// part of it before. When another delivery took the claim over meanwhile, the
// entry is read again and opened: it is this message's mark already, which
// is success; or this message's claim, which the mark is written over at the
// version read (the parts are the same keys under the same fixed values);
// anything else is an error, never success. That fallback never applies to
// a provider claim (ADR 0042, I6): a provider mark that meets another
// version fails and writes nothing, and the actor holding the claim's
// current version decides.
func (w *Writer) Mark(ctx context.Context, b Box, c *Claim) error {
	c.Seen.Stored, c.Seen.StoredAt = true, w.now()
	if c.provider() {
		c.Seen.State = SeenStored
	}
	version := c.entry.Version
	for range 2 {
		err := w.putSeen(ctx, b, c, version)
		if !errors.Is(err, store.ErrConflict) && !errors.Is(err, store.ErrExists) {
			return err
		}
		if c.provider() {
			return errNotMarked
		}
		e, err := w.Entries.GetEntry(ctx, Partition(b.MailboxID), c.key)
		if errors.Is(err, store.ErrNotFound) {
			return errNotMarked
		}
		if err != nil {
			return err
		}
		var now SeenEntry
		if err := openJSON(b, e.Value, PurposeSeen, c.key, &now, envelope.OpenText); err != nil || now.Message != c.Seen.Message {
			return errNotMarked
		}
		if now.Stored {
			return nil
		}
		version = e.Version
	}
	return errNotMarked
}

func sealJSON(b Box, v any, purpose, bound string) ([]byte, error) {
	plain, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return envelope.SealText(b.Key, plain, envelope.AAD(purpose, b.MailboxID, bound))
}

func openJSON(b Box, value []byte, purpose, bound string, v any, open func(key, value, aad []byte) ([]byte, error)) error {
	plain, err := open(b.Key, value, envelope.AAD(purpose, b.MailboxID, bound))
	if err != nil {
		return err
	}
	return json.Unmarshal(plain, v)
}

// OpenConfirm opens a confirmation entry of the box: nil when it does not
// open under the box's key or has ended at now (its sealed Ends, never the
// entry's own expiry).
func OpenConfirm(b Box, e *store.Entry, now time.Time) *ConfirmEntry {
	var c ConfirmEntry
	if len(e.Key) <= len(KeyConfirm) || openJSON(b, e.Value, PurposeConfirm, e.Key[len(KeyConfirm):], &c, envelope.OpenText) != nil || !now.Before(c.Ends) {
		return nil
	}
	return &c
}
