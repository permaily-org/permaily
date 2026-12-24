package mailboxes

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/envelope"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/store"
)

// WithoutBounds writes every disconnect entry again as an image from before
// the entries carried the bound of a mailbox's days (leavingDoc.Since).
func WithoutBounds(ctx context.Context, s *Service) error {
	list, err := s.cfg.Storage.ListEntries(ctx, leavingPartition, "", "", sweepEntries)
	if err != nil {
		return err
	}
	for i := range list {
		var d leavingDoc
		if ok, err := s.readSigned(ctx, &list[i], &d); err != nil || !ok {
			return errors.Join(err, errors.New("mailboxes: a disconnect entry that does not verify"))
		}
		if err := s.cfg.Storage.DeleteEntry(ctx, leavingPartition, list[i].Key); err != nil {
			return err
		}
		if err := s.putSigned(ctx, leavingPartition, list[i].Key, leavingDoc{Mailbox: d.Mailbox}); err != nil {
			return err
		}
	}
	return nil
}

// MakeProviderRecord makes a provider mailbox of the account as an open
// image's provisioning does up to its record and settings (ADR 0042,
// "Provisioning", steps 1 to 5), with no grant: for the tests of what reads
// such a record whatever made it.
func MakeProviderRecord(ctx context.Context, s *Service, account string, subject providers.Subject) (string, error) {
	for range maxTries {
		list, at, err := s.loadList(ctx, account)
		if errors.Is(err, store.ErrNotFound) {
			if err := s.createList(ctx, &listDoc{Account: account, State: listOpen}); err != nil && !errors.Is(err, store.ErrExists) {
				return "", err
			}
			continue
		}
		if err != nil {
			return "", err
		}
		id, now := newMailboxID(), s.now()
		next := *list
		next.Mailboxes = append(next.Mailboxes, listEntry{ID: id, AddedAt: now.Truncate(time.Second)})
		next.Made = append(next.Made, now)
		if err := s.putList(ctx, &next, at); errors.Is(err, store.ErrChanged) {
			continue
		} else if err != nil {
			return "", err
		}
		dk, err := s.cfg.Keys.NewDataKey(ctx, keyContext(id))
		if err != nil {
			return "", err
		}
		sealed, err := sealPrivate(dk.Plaintext, id, &privateDoc{Subject: subject.Canonical()})
		if err != nil {
			return "", err
		}
		doc := &mailboxDoc{ID: id, Account: account, State: stateActive, Kind: subject.Kind, ConnectedAt: now.Truncate(time.Second), HistoryDays: 30, CreatedAt: now.Truncate(time.Second), Sealed: sealed}
		rec, err := s.signedRecord(ctx, doc, dk.Wrapped)
		if err != nil {
			return "", err
		}
		if err := s.cfg.Records.CreateNew(ctx, rec); err != nil {
			return "", err
		}
		return id, s.writeSettings(ctx, id, dk.Plaintext, 0, contracts.MailboxRetentionDefault, "")
	}
	return "", errors.New("mailboxes: the list keeps changing")
}

// Delivered is how many deliveries this enclave counted into a mailbox
// against its SMTP limits (ADR 0026, "Limits").
func Delivered(s *Service, id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.delivered[id])
}

// SetPreflight sets the provider ingress's preflight for a test, and gives
// back the function that puts the one before back.
func SetPreflight(f func(raw []byte) error) (restore func()) {
	old := preflightImport
	preflightImport = f
	return func() { preflightImport = old }
}

// SetImportWait sets how long Import waits for a slot, for a test, and
// gives back the wait before.
func SetImportWait(d time.Duration) time.Duration {
	old := importWait
	importWait = d
	return old
}

// FillImportSlots takes every import slot of s, for a test, and gives back
// the function that releases them.
func FillImportSlots(s *Service) func() {
	for range ImportsAtOnce {
		s.imports <- struct{}{}
	}
	return func() {
		for range ImportsAtOnce {
			<-s.imports
		}
	}
}

// RecordJSON is a mailbox's record as signed, and its sealed part opened.
func RecordJSON(ctx context.Context, s *Service, id string) (record, sealed []byte, err error) {
	l, err := s.load(ctx, id)
	if err != nil || l.doc == nil {
		return nil, nil, errors.Join(err, errors.New("no record"))
	}
	key, err := s.signingKey(ctx)
	if err != nil {
		return nil, nil, err
	}
	record, err = envelope.Verified(key, l.rec.Value, envelope.AAD("record", recordName(id)))
	if err != nil || len(l.rec.WrappedKey) == 0 {
		return record, nil, err
	}
	mk, err := s.mailboxKey(ctx, l)
	if err != nil {
		return nil, nil, err
	}
	sealed, err = envelope.Open(mk, l.doc.Sealed, envelope.AAD(privatePurpose, id))
	return record, sealed, err
}

// AddUnknown writes a mailbox's record again with a member this release
// does not know, in the record and in its sealed part, and one in its
// account's list and in the list's entry of it, as a later release would.
func AddUnknown(ctx context.Context, s *Service, id, name string, value json.RawMessage) error {
	l, err := s.load(ctx, id)
	if err != nil {
		return err
	}
	key, err := s.mailboxKey(ctx, l)
	if err != nil {
		return err
	}
	p, err := s.private(key, l)
	if err != nil {
		return err
	}
	p.extra = unknown{name: value}
	doc := *l.doc
	doc.extra = unknown{name: value}
	if doc.Sealed, err = sealPrivate(key, id, p); err != nil {
		return err
	}
	if err := s.putAt(ctx, l, &doc); err != nil {
		return err
	}
	list, at, err := s.loadList(ctx, l.doc.Account)
	if err != nil {
		return err
	}
	list.extra = unknown{name: value}
	for i := range list.Mailboxes {
		if list.Mailboxes[i].ID == id {
			list.Mailboxes[i].extra = unknown{name: value}
		}
	}
	return s.putList(ctx, list, at)
}

// ListJSON is an account's list as signed.
func ListJSON(ctx context.Context, s *Service, account string) ([]byte, error) {
	rec, _, err := s.cfg.Records.GetRecordAt(ctx, listName(account))
	if err != nil {
		return nil, err
	}
	key, err := s.signingKey(ctx)
	if err != nil {
		return nil, err
	}
	return envelope.Verified(key, rec.Value, envelope.AAD("record", listName(account)))
}
