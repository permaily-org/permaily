package accounts

import (
	"context"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/domain"
	"github.com/permaily-org/permaily/internal/domain/mail"
	"github.com/permaily-org/permaily/internal/idp"
	"github.com/permaily-org/permaily/internal/services/mailboxes"
)

// Notices by mail (ADR 0017): a person is told of security and access, and of
// nothing else. A sign-in from a device that had not signed in before, a
// change in how the account is signed into, a change of the contact address,
// a deletion asked or cancelled, the operator blocking or unblocking the
// account, the account made an admin or no longer one, and a mailbox added,
// asked to be forwarded to by Gmail, disconnected, paused or resumed (ADR
// 0026). They cannot be turned off.
//
// A notice is plain text and its HTML (ADR 0025), from the same sender and through the same Mailer
// as a sign-in message, so the watch of ADR 0021 applies to it. Its subject
// is fixed words. It never holds a code, a link, a token or an identifier,
// and nothing a person typed: not a name, not an address. Not even what the
// browser of a sign-in said of itself, which whoever signs in chooses: a
// notice names that browser from fixed words (domain.DeviceName).
//
// A notice never fails what caused it, and holds its answer back for
// noticeTimeout at most: it is sent after the change is stored, and one that
// cannot be sent is logged, by its kind alone.

// The kinds of notice, as they are logged when one cannot be sent.
const (
	noticeNewDevice         = "new_device"
	noticePasskeyAdded      = "passkey_added"
	noticePasskeyRemoved    = "passkey_removed"
	noticeProviderLinked    = "provider_linked"
	noticeProviderUnlinked  = "provider_unlinked"
	noticePasskeyOnlyOn     = "passkey_only_on"
	noticePasskeyOnlyOff    = "passkey_only_off"
	noticeRecoveryCodesNew  = "recovery_codes_new"
	noticeRecoveryCodeUsed  = "recovery_code_used"
	noticeAddressChanged    = "address_changed"
	noticeDeletionAsked     = "deletion_asked"
	noticeDeletionCancelled = "deletion_cancelled"
	noticeBlocked           = "blocked"
	noticeUnblocked         = "unblocked"
	noticeAdminMade         = "admin_made"
	noticeAdminRemoved      = "admin_removed"
)

// supportAddress is where a person writes when they cannot help themselves.
const supportAddress = "support@permaily.com"

// notify sends the messages of one notice, in order, and returns when they
// are sent or when noticeWait has passed, whichever is first. It returns
// nothing: what caused the notice is done already.
func (s *Service) notify(ctx context.Context, kind string, mails ...Mail) {
	s.notifyBy(ctx, time.Now().Add(s.noticeWait), kind, mails...)
}

// notifyBy is notify within a deadline set before it was called: a notice
// that read something first spends one budget on the read and the sending
// together, never one for each.
func (s *Service) notifyBy(ctx context.Context, deadline time.Time, kind string, mails ...Mail) {
	select {
	case s.noticing <- struct{}{}:
	default:
		s.cfg.Log.Warn("accounts: too many notices being sent, one was dropped", "kind", kind)
		return
	}
	// The request may end before the notice is sent, and the wait ends the
	// sending too: a mail system that does not answer holds nothing.
	ctx, cancel := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	done := make(chan sending, 1)
	s.work.Add(1)
	go func() {
		defer func() { cancel(); <-s.noticing; s.work.Done() }()
		how := noticeSent
		for _, m := range mails {
			// Not the error: a mail system's errors carry the address.
			if s.cfg.Mailer.Send(ctx, m) != nil {
				how = noticeFailed
			}
		}
		// Only the wait ends ctx before this goroutine does: a send that
		// failed once it was over was not given the time.
		if how == noticeFailed && ctx.Err() != nil {
			how = noticeLate
		}
		done <- how
	}()
	switch settle(done, ctx.Done()) {
	case noticeFailed:
		s.cfg.Log.Warn("accounts: a notice could not be sent", "kind", kind)
	case noticeLate:
		s.cfg.Log.Warn("accounts: a notice was not sent in time", "kind", kind)
	}
}

// sending is how the sending of a notice ended.
type sending int

const (
	noticeSent sending = iota
	noticeFailed
	noticeLate
)

// settle returns how a sending ended, or noticeLate when the wait is over
// first. The sending ends the wait too, after it says how it ended: when the
// end of the wait is seen with the answer there, the answer is what counts.
func settle(done <-chan sending, over <-chan struct{}) sending {
	select {
	case how := <-done:
		return how
	case <-over:
		select {
		case how := <-done:
			return how
		default:
			return noticeLate
		}
	}
}

// when writes a time the way a notice shows one.
func when(t time.Time) string { return t.UTC().Format("2 January 2006, 15:04 UTC") }

// notWho is what a notice says to do when the person did not do what it
// tells of, and can still sign in.
func notWho(app string) string {
	return "If it was not you, sign in at " + app + ", open Settings, sign out the devices you do not know and remove every way of signing in that is not yours. If you cannot sign in, write to " + supportAddress + "."
}

// noticeMail writes a notice: what happened, the facts of it one a line, and
// what to do.
func noticeMail(to, subject, what string, facts []mail.Fact, after ...string) Mail {
	blocks := []mail.Block{mail.Lead(what), mail.Facts(facts...)}
	for _, p := range after {
		blocks = append(blocks, mail.Paragraph(p))
	}
	return compose(to, subject, blocks...)
}

// at is the fact of when something happened.
func at(label string, t time.Time) mail.Fact {
	return mail.Fact{Label: label, Value: when(t), Machine: true}
}

const itWasYou = "If it was you, there is nothing to do."

// browserNotRecognised is what a notice says of a browser it cannot name.
const browserNotRecognised = "not recognised"

// newDeviceMail tells of a sign-in from a device that had not signed in to
// the account before: when, how, and which browser, named as the list of
// sessions names it. Nothing else of what the browser said is repeated.
func newDeviceMail(to, app string, moment time.Time, how way, device string) Mail {
	browser := domain.DeviceName(device)
	if browser == "" {
		browser = browserNotRecognised
	}
	return noticeMail(to, "A new device signed in to your Permaily account",
		"A device that had not signed in to your Permaily account before has just signed in to it.",
		[]mail.Fact{at("When", moment), {Label: "How", Value: string(how)}, {Label: "Browser", Value: browser}},
		itWasYou, notWho(app))
}

// The changes in how an account is signed into, each with what its notice says.
var signInChanges = map[string]string{ //nolint:gosec // G101: the words of notices about passkeys, not a credential
	noticePasskeyAdded:     "A passkey was added to your Permaily account. It signs in to the account from now on.",
	noticePasskeyRemoved:   "A passkey was removed from your Permaily account. It no longer signs in to the account.",
	noticePasskeyOnlyOn:    "\"Passkey only\" was turned on for your Permaily account. Email and the providers no longer sign in to it: only its passkeys and its recovery codes do.",
	noticePasskeyOnlyOff:   "\"Passkey only\" was turned off for your Permaily account. Email and the providers linked to it sign in to it again, and its recovery codes no longer work.",
	noticeRecoveryCodesNew: "New recovery codes were made for your Permaily account. The ones it had before no longer work.",
	noticeRecoveryCodeUsed: "A recovery code was used to sign in to your Permaily account. That code no longer works.",
}

// signInChangeMail tells of a change in how the account is signed into.
func signInChangeMail(to, app string, moment time.Time, what string) Mail {
	return noticeMail(to, "A change to how you sign in to Permaily", what,
		[]mail.Fact{at("When", moment)}, itWasYou, notWho(app))
}

// providerMail tells of a provider linked to the account, or unlinked.
func providerMail(to, app string, moment time.Time, p idp.Provider, linked bool) Mail {
	what := "Signing in with " + providerNames[p] + " was removed from your Permaily account. It no longer signs in to the account."
	if linked {
		what = "Signing in with " + providerNames[p] + " was added to your Permaily account. It signs in to the account from now on."
	}
	return signInChangeMail(to, app, moment, what)
}

// noticeChange sends the notice of a change in how an account is signed into.
func (s *Service) noticeChange(ctx context.Context, doc *accountDoc, kind string) {
	s.notify(ctx, kind, signInChangeMail(doc.Address, s.rp.ID, s.now(), signInChanges[kind]))
}

// addressMails tell of a change of the contact address: the address it was,
// and the one it is. Neither names the other: whoever reads the old one's
// mail now is not told where the person went.
func addressMails(from, to string, moment time.Time) []Mail {
	const subject = "The contact address of your Permaily account changed"
	facts := []mail.Fact{at("When", moment)}
	return []Mail{
		noticeMail(from, subject,
			"The contact address of your Permaily account was changed to another one. This address is no longer the account's: messages about the account, and signing in by email, go to the new address from now on.",
			facts, itWasYou, "If it was not you, write to "+supportAddress+" from this address as soon as you can."),
		noticeMail(to, subject,
			"This address is now the contact address of your Permaily account. Messages about the account, and signing in by email, come here from now on.",
			facts, "If you did not ask for this, write to "+supportAddress+"."),
	}
}

// who names whoever asked for a deletion, or cancelled one, at the start of a
// sentence.
func who(by string) string {
	if by == contracts.ClosingByOperator {
		return "Permaily's operator"
	}
	return "You"
}

// deletionKeeps is what stays after an account is removed, apart from it, as
// the privacy policy and "Deleting your data" say: the integrity records,
// locked for ten years from when each is written, and the admin log's
// entries naming the account, for 400 days.
const deletionKeeps = "Some records are kept apart from the account, as the privacy policy says: integrity records of its changes, which hold no address or mail, for up to ten years, and, if an admin acted on the account, the admin log's entries that name it, for 400 days."

// deletionAskedMail tells that the account is closing: who asked, the day it
// is removed, and what stays after it (deletionKeeps).
func deletionAskedMail(doc *accountDoc, app string, moment time.Time) Mail {
	by := doc.closingBy()
	last := "If it was not you, sign in and cancel it, and then sign out the devices you do not know and remove every way of signing in that is not yours. If you cannot sign in, write to " + supportAddress + "."
	if by == contracts.ClosingByOperator {
		last = "To ask why, write to " + supportAddress + "."
	}
	after := []string{"Until then you can sign in at " + app + " and cancel the deletion.", last}
	if doc.blocked() {
		// Only the operator deletes a blocked account: its person is not signed in.
		after = []string{"The account is blocked, so nobody can sign in to cancel the deletion. To ask why, or to ask for the account to be kept, write to " + supportAddress + "."}
	}
	after = append([]string{deletionKeeps}, after...)
	return noticeMail(doc.Address, "Your Permaily account is being deleted",
		who(by)+" asked to delete your Permaily account. The account will be removed, and the mail in it deleted, on "+when(doc.ClosesAt)+".",
		[]mail.Fact{at("Asked", moment), at("Removed", doc.ClosesAt)}, after...)
}

// deletionCancelledMail tells that the account is kept: who cancelled, and when.
func deletionCancelledMail(to, app string, moment time.Time, by string) Mail {
	last := notWho(app)
	if by == contracts.ClosingByOperator {
		last = "To ask why, write to " + supportAddress + "."
	}
	return noticeMail(to, "Your Permaily account is no longer being deleted",
		who(by)+" cancelled the deletion of your Permaily account. The account stays, as it was.",
		[]mail.Fact{at("When", moment)}, last)
}

// blockedMail tells that the operator blocked the account, or unblocked it.
func blockedMail(to, app string, moment time.Time, blocked bool) Mail {
	facts := []mail.Fact{at("When", moment)}
	if blocked {
		return noticeMail(to, "Your Permaily account was blocked",
			"Permaily's operator blocked your Permaily account. Every device was signed out of it, and nobody can sign in to it while it is blocked.",
			facts, "To ask why, or to ask for it to be unblocked, write to "+supportAddress+".")
	}
	return noticeMail(to, "Your Permaily account was unblocked",
		"Permaily's operator unblocked your Permaily account. You can sign in to it again at "+app+".",
		facts, "To ask why it was blocked, write to "+supportAddress+".")
}

// adminMail tells that the account was made an admin of Permaily, or stopped
// being one.
func adminMail(to, app string, moment time.Time, made bool) Mail {
	facts := []mail.Fact{at("When", moment)}
	if made {
		return noticeMail(to, "Your Permaily account is now an admin",
			"Your Permaily account was made an admin of Permaily. It can manage the accounts and the invitations of the service in the admin panel at "+app+", while it signs in with passkeys only.",
			facts, "If you did not expect this, write to "+supportAddress+".")
	}
	return noticeMail(to, "Your Permaily account is no longer an admin",
		"Your Permaily account is no longer an admin of Permaily. The admin panel is closed to it from now on.",
		facts, "To ask why, write to "+supportAddress+".")
}

// The notices about mailboxes (ADR 0026, "Notices by mail"), which the
// mailboxes service asks for (mailboxes.Notifier). None names the mailbox:
// no address, label, code, link or identifier; the fact is when.
var mailboxNotices = map[mailboxes.NoticeKind]mailboxNotice{
	mailboxes.NoticeAdded: {
		subject:   "A mailbox was added to your Permaily account",
		lead:      "A mailbox was added to your Permaily account.",
		paragraph: "Mail forwarded to it is kept in your account. You can read forwarded mail in Permaily. Apps you authorize can read the messages your rules allow.",
		note: func(app string) string {
			return "If this wasn't you, sign in at " + app + ", disconnect it, and write to " + supportAddress + "."
		},
	},
	mailboxes.NoticeForwarding: {
		subject:   "Gmail asked to forward to your Permaily mailbox",
		lead:      "Google sent a request from a Gmail account to forward its mail to one of your Permaily mailboxes. Forwarding is still off until you confirm it in Gmail.",
		paragraph: "Open Accounts in the app to see which Gmail account asked. Google verified who sent the request, but it can still be one you didn't expect: confirm it in Gmail, with the link or the code shown there, only if that account is yours.",
		note: func(string) string {
			return "If you didn't ask, do nothing: no mail is forwarded until the request is confirmed in Gmail."
		},
	},
	mailboxes.NoticeDisconnected: {
		subject:   "A mailbox was disconnected from your Permaily account",
		lead:      "A mailbox was disconnected from your Permaily account. Its address no longer accepts mail, and its mail is being deleted.",
		paragraph: "Turn forwarding to it off in Gmail, or Gmail will tell you that forwarding fails.",
		note: func(app string) string {
			return "If this wasn't you, sign in at " + app + ", sign out the devices you don't know, and write to " + supportAddress + "."
		},
	},
	// A provider mailbox's (ADR 0042, "Notices by mail", T205): the kind
	// in fixed words, never an address; disconnected, where to remove
	// Permaily's access at the provider, which Permaily does not do, and
	// for Microsoft that a password change does not remove it.
	mailboxes.NoticeAddedGmail:   providerAdded("A Gmail"),
	mailboxes.NoticeAddedOutlook: providerAdded("An Outlook"),
	mailboxes.NoticeAddedIMAP:    providerAdded("An IMAP"),
	mailboxes.NoticeDisconnectedGmail: providerDisconnected("A Gmail",
		"Permaily deleted its access. To remove Permaily from your Google account too, open myaccount.google.com/permissions."),
	mailboxes.NoticeDisconnectedOutlook: providerDisconnected("An Outlook",
		"Permaily deleted its access. To remove Permaily from your Microsoft account too, open account.live.com/consent/Manage, or myapps.microsoft.com for a work or school account. Changing your Microsoft password doesn't remove it."),
	mailboxes.NoticeDisconnectedIMAP: providerDisconnected("An IMAP",
		"Permaily deleted its access. To remove it at your provider too, delete the app password you made for Permaily there."),
	mailboxes.NoticePaused: {
		subject:   "Permaily paused one of your mailboxes",
		lead:      "Permaily paused one of your mailboxes.",
		paragraph: "It refuses new mail until Permaily resumes it. The mail it holds stays, and you can read, delete or disconnect it.",
		note:      func(string) string { return "Write to " + supportAddress + " to ask why." },
	},
	mailboxes.NoticeResumed: {
		subject: "Permaily resumed one of your mailboxes",
		lead:    "Permaily resumed one of your mailboxes. It accepts mail again.",
		note:    func(string) string { return "To ask why it was paused, write to " + supportAddress + "." },
	},
}

type mailboxNotice = struct {
	subject, lead, paragraph string
	note                     func(app string) string
}

// providerAdded is the notice that a mailbox read from a provider was
// added; a is the kind with its article ("A Gmail").
func providerAdded(a string) mailboxNotice {
	return mailboxNotice{
		subject:   a + " mailbox was added to your Permaily account",
		lead:      a + " mailbox was added to your Permaily account.",
		paragraph: "Permaily copies its mail every five minutes, read-only: it never changes, moves or sends anything there.",
		note: func(app string) string {
			return "If this wasn't you, sign in at " + app + ", disconnect it, and write to " + supportAddress + "."
		},
	}
}

// providerDisconnected is the notice that such a mailbox was disconnected,
// with where to remove Permaily's access at the provider.
func providerDisconnected(a, where string) mailboxNotice {
	return mailboxNotice{
		subject:   a + " mailbox was disconnected from your Permaily account",
		lead:      a + " mailbox was disconnected from your Permaily account. Its copies are being deleted.",
		paragraph: where,
		note: func(app string) string {
			return "If this wasn't you, sign in at " + app + ", sign out the devices you don't know, and write to " + supportAddress + "."
		},
	}
}

// mailboxMail writes a notice about a mailbox, of a kind there is one of.
func mailboxMail(to, app string, kind mailboxes.NoticeKind, moment time.Time) Mail {
	n := mailboxNotices[kind]
	blocks := []mail.Block{mail.Lead(n.lead)}
	if n.paragraph != "" {
		blocks = append(blocks, mail.Paragraph(n.paragraph))
	}
	blocks = append(blocks, mail.Facts(at("When", moment)), mail.Note(n.note(app)))
	return compose(to, n.subject, blocks...)
}

// MailboxNotice tells an account's person of what happened to one of its
// mailboxes, at its contact address: it implements mailboxes.Notifier. It is
// called after the change is stored, fails nothing and holds its caller back
// no longer than any notice (notify): one deadline covers the read of the
// account and the sending. One that cannot be sent, for an account that is
// gone or a kind there is no notice of, is logged by its kind alone.
func (s *Service) MailboxNotice(ctx context.Context, accountID string, kind mailboxes.NoticeKind, moment time.Time) {
	if _, known := mailboxNotices[kind]; !known || !validID("acc", accountID) {
		s.cfg.Log.Warn("accounts: a notice could not be sent", "kind", string(kind))
		return
	}
	deadline := time.Now().Add(s.noticeWait)
	reading, cancel := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	doc, err := s.read(reading, accountID)
	cancel()
	if err != nil || doc == nil {
		s.cfg.Log.Warn("accounts: a notice could not be sent", "kind", string(kind))
		return
	}
	s.notifyBy(ctx, deadline, string(kind), mailboxMail(doc.Address, s.rp.ID, kind, moment))
}
