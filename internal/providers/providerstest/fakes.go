package providerstest

import (
	"context"
	"slices"
	"sync"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
)

// Budget is a providers.Budget that counts what it is charged and, once
// told to, refuses.
type Budget struct {
	mu       sync.Mutex
	charges  int
	spent    int
	refuse   error
	onCharge func(n int)
}

// Charge spends cost, or answers the context's error, or the refusal set.
// A charge spent then calls the function OnCharge set, outside the lock.
func (b *Budget) Charge(ctx context.Context, cost int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	if b.refuse != nil {
		b.mu.Unlock()
		return b.refuse
	}
	b.charges++
	b.spent += cost
	n, f := b.charges, b.onCharge
	b.mu.Unlock()
	if f != nil {
		f(n)
	}
	return nil
}

// OnCharge sets f, called with the count of charges spent after each one
// is spent and before Charge returns: a test acts there, between a charge
// and its request (a session closed at that instant). Nil removes it.
func (b *Budget) OnCharge(f func(n int)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.onCharge = f
}

// Refuse makes every later charge fail with err; nil spends again.
func (b *Budget) Refuse(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refuse = err
}

// Count is how many charges were spent; Spent what they cost in all.
func (b *Budget) Count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.charges
}

// Spent is the sum of the costs charged.
func (b *Budget) Spent() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.spent
}

// IMAPLogin is a providers.IMAPLogin for the connect routes' tests until
// pull request 6 merges: a closed list, accounts that log in, and accounts
// whose IMAP is off. It keeps no password it is given: only how many
// logins were tried.
type IMAPLogin struct {
	List []providers.IMAPHost
	// Accounts are "<host>\x00<username>" → app password, as set up by the
	// test; Disabled are "<host>\x00<username>" whose IMAP is off.
	Accounts map[string]string
	Disabled map[string]bool
	// Err, when set, is every login's answer (a host that cannot be reached).
	Err error

	mu    sync.Mutex
	tries int
}

// Hosts is the closed list.
func (l *IMAPLogin) Hosts() []providers.IMAPHost { return slices.Clone(l.List) }

// Login tries one login, charging one command.
func (l *IMAPLogin) Login(ctx context.Context, a providers.IMAPAccount, b providers.Budget) error {
	if !slices.ContainsFunc(l.List, func(h providers.IMAPHost) bool { return h.ID == a.Host }) {
		return providers.ErrInvalid
	}
	if err := b.Charge(ctx, 1); err != nil {
		return err
	}
	l.mu.Lock()
	l.tries++
	l.mu.Unlock()
	key := a.Host + "\x00" + a.Username
	switch {
	case l.Err != nil:
		return l.Err
	case l.Disabled[key]:
		return providers.ErrLoginDisabled
	case l.Accounts[key] == "" || l.Accounts[key] != a.AppPassword.Reveal():
		return providers.ErrAuthenticationFailed
	}
	return nil
}

// Tries is how many logins were tried.
func (l *IMAPLogin) Tries() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.tries
}

// Tokens is a providers.Tokens that answers the refreshes a test queues, in
// order, and records what each asked (never the refresh token it was given:
// only whether one was).
type Tokens struct {
	mu      sync.Mutex
	answers []TokenAnswer
	asked   []Refreshing
}

// TokenAnswer is one queued answer: a refreshed token, or an error.
type TokenAnswer struct {
	Refreshed providers.Refreshed
	Err       error
}

// Refreshing is what a refresh asked.
type Refreshing struct {
	Kind           contracts.MailboxKind
	HadToken       bool
	Scopes         []string
	Tenant, Object string
}

// Queue adds answers for the next refreshes.
func (k *Tokens) Queue(a ...TokenAnswer) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.answers = append(k.answers, a...)
}

// Refresh answers the next queued answer; with none, ErrUnavailable.
func (k *Tokens) Refresh(ctx context.Context, r providers.Refresh, b providers.Budget) (providers.Refreshed, error) {
	if err := b.Charge(ctx, 1); err != nil {
		return providers.Refreshed{}, err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.asked = append(k.asked, Refreshing{Kind: r.Kind, HadToken: !r.RefreshToken.IsZero(), Scopes: slices.Clone(r.Scopes), Tenant: r.Tenant, Object: r.Object})
	if len(k.answers) == 0 {
		return providers.Refreshed{}, providers.ErrUnavailable
	}
	a := k.answers[0]
	k.answers = k.answers[1:]
	return a.Refreshed, a.Err
}

// Asked are the refreshes asked so far.
func (k *Tokens) Asked() []Refreshing {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(k.asked)
}

var (
	_ providers.Budget    = (*Budget)(nil)
	_ providers.IMAPLogin = (*IMAPLogin)(nil)
	_ providers.Tokens    = (*Tokens)(nil)
	_ Mailbox             = (*Fake)(nil)
)
