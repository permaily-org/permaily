package mailboxes

import (
	"context"
	"errors"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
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
