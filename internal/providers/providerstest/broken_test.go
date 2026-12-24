package providerstest

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
)

// Review of #294, finding 8: the Contract fails an adapter that breaks a
// rule on any method, not only Raw. Each broken adapter wraps the fake and
// breaks one rule; the Contract runs it in a child process (a failing
// Contract fails its own test), which must fail, naming the rule.
func TestTheContractFailsABrokenAdapter(t *testing.T) {
	if os.Getenv(brokenEnv) != "" {
		t.Skip("the child")
	}
	for _, kind := range contracts.MailboxProviderKinds {
		for name := range brokenAdapters {
			t.Run(string(kind)+"/"+name, func(t *testing.T) {
				cmd := exec.Command(os.Args[0], "-test.run=^TestBrokenAdapterUnderTheContract$", "-test.count=1")
				cmd.Env = append(os.Environ(), brokenEnv+"="+name, brokenKindEnv+"="+string(kind))
				out, err := cmd.CombinedOutput()
				if err == nil || !strings.Contains(string(out), "--- FAIL") {
					t.Fatalf("the Contract passed an adapter whose %s:\n%s", name, out)
				}
			})
		}
	}
}

const (
	brokenEnv     = "PROVIDERSTEST_BROKEN"
	brokenKindEnv = "PROVIDERSTEST_BROKEN_KIND"
)

// TestBrokenAdapterUnderTheContract is the child of
// TestTheContractFailsABrokenAdapter.
func TestBrokenAdapterUnderTheContract(t *testing.T) {
	name, kind := os.Getenv(brokenEnv), contracts.MailboxKind(os.Getenv(brokenKindEnv))
	wrap, ok := brokenAdapters[name]
	if !ok {
		t.Skip("run by TestTheContractFailsABrokenAdapter")
	}
	Contract(t, Harness{Kind: kind, New: func(tb testing.TB) (providers.Adapter, providers.Credential, Mailbox) {
		f := NewFake(tb, kind)
		return wrap(f.Adapter()), f.Credential(), f
	}})
}

// brokenAdapters each break one rule of the seam.
var brokenAdapters = map[string]func(providers.Adapter) providers.Adapter{
	"Live ignores its context": func(a providers.Adapter) providers.Adapter {
		return brokenAdapter{a, func(s providers.Source) providers.Source { return liveIgnoresContext{s} }, false}
	},
	"Evidence ignores its context": func(a providers.Adapter) providers.Adapter {
		return brokenAdapter{a, func(s providers.Source) providers.Source { return evidenceIgnoresContext{s} }, false}
	},
	"requests are sent when the budget refuses": func(a providers.Adapter) providers.Adapter {
		return brokenAdapter{a, nil, true}
	},
	"Enumerate answers an empty page when the budget refuses": func(a providers.Adapter) providers.Adapter {
		return refusalSwallower{a}
	},
	"Folders works after Close": func(a providers.Adapter) providers.Adapter {
		return brokenAdapter{a, func(s providers.Source) providers.Source { return &foldersAfterClose{Source: s} }, false}
	},
}

type brokenAdapter struct {
	providers.Adapter
	source         func(providers.Source) providers.Source
	ignoreRefusals bool
}

func (b brokenAdapter) Open(ctx context.Context, c providers.Credential, budget providers.Budget) (providers.Source, error) {
	if b.ignoreRefusals {
		budget = alwaysCharged{}
	}
	s, err := b.Adapter.Open(ctx, c, budget)
	if err != nil || b.source == nil {
		return s, err
	}
	return b.source(s), nil
}

type alwaysCharged struct{}

func (alwaysCharged) Charge(context.Context, int) error { return nil }

type liveIgnoresContext struct{ providers.Source }

func (s liveIgnoresContext) Live(_ context.Context, r providers.LiveRequest) (providers.Page, error) {
	return s.Source.Live(context.Background(), r)
}

type evidenceIgnoresContext struct{ providers.Source }

func (s evidenceIgnoresContext) Evidence(_ context.Context, sc providers.Scope, o []providers.Occurrence) ([]providers.Evidence, error) {
	return s.Source.Evidence(context.Background(), sc, o)
}

// foldersAfterClose never closes its session: Folders answers after Close
// as if open.
type foldersAfterClose struct{ providers.Source }

func (s *foldersAfterClose) Close() error { return nil }

func (s *foldersAfterClose) Folders(ctx context.Context) (providers.FolderList, error) {
	return s.Source.Folders(ctx)
}

// refusalSwallower turns a refused charge into an empty, finished
// enumeration: a listing that says there is nothing, when it asked nothing.
type refusalSwallower struct{ providers.Adapter }

type refusalBudget struct {
	providers.Budget
	refused *bool
}

func (b refusalBudget) Charge(ctx context.Context, cost int) error {
	err := b.Budget.Charge(ctx, cost)
	*b.refused = err != nil && ctx.Err() == nil
	return err
}

type enumerateSwallows struct {
	providers.Source
	refused *bool
}

func (r refusalSwallower) Open(ctx context.Context, c providers.Credential, b providers.Budget) (providers.Source, error) {
	refused := new(bool)
	s, err := r.Adapter.Open(ctx, c, refusalBudget{b, refused})
	if err != nil {
		return nil, err
	}
	return enumerateSwallows{s, refused}, nil
}

func (s enumerateSwallows) Enumerate(ctx context.Context, r providers.EnumerateRequest) (providers.Page, error) {
	*s.refused = false
	p, err := s.Source.Enumerate(ctx, r)
	if err != nil && *s.refused {
		return providers.Page{Done: true}, nil
	}
	return p, err
}
