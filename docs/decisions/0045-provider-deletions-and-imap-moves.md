# 0045 Limit provider deletions and check the dates of IMAP moves

Status: Accepted
Date: 2026-12-29

This amends [ADR 0042](0042-reaching-mail-through-providers-how.md), including its sections on admission, origin and deletions. It leaves the opening conditions and the provider switches unchanged.

## Why

A valid provider response can be wrong. A search that incorrectly reports an entire folder empty can supply apparently good evidence for every UID. Separately, moving a message into an IMAP folder gives it a new UID even if the mail is years old. Taking every new UID as an arrival could import mail outside the selected window and notify a webhook.

## Bound the number of deletion commitments

Both enclaves together may commit at most **300 provider deletions per mailbox in any rolling hour**. The fixed ceiling has no dependency on an estimate of how many copies remain. The initial value allows a few hundred routine changes while bounding a bad response on a large mailbox. A smaller mailbox can still lose all its copies. Persistent bad answers can spend another allowance as it becomes available. The limit concerns copies in Permaily. No provider mailbox is modified.

1. Provisioning creates an empty `sync#deletions` entry before the grant. Reconnecting, resetting a cursor or starting another enclave cannot initialise it again. The mailbox sweep already covers the `sync` prefix.
2. The importer reserves one slot before every transition to `deleting`, including direct IMAP absence and cleanup after an interrupted import that may have published a copy. The reservation costs a strongly consistent read and a conditional write at the version read. On contention it reads and decides again once, then defers. Storage failures propagate. The step and the claim must still have time for the commitment.
3. The existing claim version and fresh evidence still decide the deletion. A lost reservation answer, a stopped worker or a competing claim write can waste a slot. There are no refunds. Finishing a previously committed deletion needs no new slot, so physical cleanup can bunch up after a failure. The person's own deletes, retention and disconnection do not spend slots.
4. If there is no slot, a stored copy stays readable. A check goes back to `stored` without certifying the pending work. An interrupted import or an orphaned check with no durable cursor to hold stays unfinished so the claims walk can find it again. The unit, pass or reconciliation retains its place and asks the provider again on a later poll. Checks already open may finish. The poll stops opening new checks of stored copies and leaves the Graph away pass in place, so it can still import unrelated arrivals. IMAP keeps the start of an undecided page, including when the step runs out of time. A vanished folder needs fresh evidence about its exact name and epoch. Its walk skips retained copies and starts over if the folder reappears and later vanishes again.

The window holds 63 counts, one for each minute starting with the newest. A slot ages out only when its entire minute is older than one hour plus `IngestDeadline` and `ClockSkew`. These cover the gap between reservation and commitment and the difference between the two clocks. Moving to a slower clock never frees a slot. With the current constants a reservation takes between 62 and 63 minutes to age out on the same clock. Each group of slots returns separately.

The mailbox key seals the window with the mailbox id, entry key and version as associated data. A missing or unreadable window is replaced full and must age out. This also covers an older mailbox with no window. The bound assumes the store honours conditional writes and does not replay a valid older entry with its version. Like the other sync entries this one is unanchored. The table reveals the times and frequency of reservation writes.

## Decide IMAP moves by date

A UID above the baseline identifies an addition to a folder. IMAP cannot establish whether another occurrence was the same message. The engine uses the `INTERNALDATE` required by the UID listing before claiming or fetching a new message. The claim preserves that date for retries, even if the body fetch omits it.

| Provider date of a new UID | Result |
|---|---|
| Before connection minus the selected history and ten minutes, or before now minus retention | Skip it without a body read |
| Within both lower bounds and before connection | Copy as history without waking the webhook worker or sending a new-mail notice |
| At or after connection and within retention | Copy as live mail |

The lower bounds are inclusive. Backfills retain their stricter date and import bounds. A live origin already recorded for the same occurrence survives a retry. A move still creates a distinct occurrence and carries over no decisions or deletion marks. A move dated after connection may still notify again. A genuinely new message appended with an old date can be skipped. A server that changes the date on a move can make old mail look new.

## What people and operators see

The connection form and mailbox page explain the limit, the history margin and how IMAP treats moves. The sealed schedule carries the optional `deletions_deferred` flag for the mailbox's state. A successful check without a deferral clears it. A deferral alone causes no provider backoff. The hourly log counts deferred attempts under a fixed name without identifying a mailbox or a message.

Large batches can span several hours. An ordered stream such as Gmail history can hold up later changes. IMAP can show old and new copies of a moved message together while the old copy waits. If the provider restores a message before the next check, the original copy can stay. The person can always delete a copy directly under the normal access rules.
