package providersync

import (
	"fmt"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
)

// Review19Seed models an interrupted first owed try whose ancestry reads
// completed before it ran out of time. Only setup is injected; PollNow then
// uses the real importer, Graph adapter and egress in the external test.
func (e *Engine) Review19Seed(mailbox string, o providers.Occurrence, since time.Time, links map[string]string) {
	e.oweFinish(mailbox, o)
	e.owedSince(mailbox, o, since)
	for f, p := range links {
		keepIn(e, &e.keptLinks, mailbox+"\x00"+f, keptPlace{value: p, at: since.Add(time.Second)})
	}
}

func TestNineteenthOwedMemoryLifecycle(t *testing.T) {
	st, _ := boxStep(t, contracts.MailboxGmail)
	e, box := st.e, st.id()
	o := providers.Occurrence{Kind: contracts.MailboxGmail, ID: "m"}
	first := e.now()
	e.ready = newAdmission()
	e.budgets = newBudgets(e.clock, first)
	e.oweFinish(box, o)
	if got := e.owedSince(box, o, first); !got.Equal(first) {
		t.Fatal(got)
	}
	e.triedFinish(box, o)
	e.oweFinish(box, o) // Rediscovery must retain the first try and its count.
	if got := e.owedSince(box, o, first.Add(time.Minute)); !got.Equal(first) || e.owedFinish[box][o].tries != 1 {
		t.Fatal("rediscovery reset debt")
	}
	e.finished(box, o)
	if _, ok := e.owedFinish[box][o]; ok {
		t.Fatal("finished debt retained since")
	}
	next := first.Add(time.Hour)
	e.oweFinish(box, o)
	if got := e.owedSince(box, o, next); !got.Equal(next) {
		t.Fatal("new debt inherited since")
	}
	for range OwedTriesMax {
		e.triedFinish(box, o)
	}
	if _, ok := e.owedFinish[box][o]; ok {
		t.Fatal("given-up debt retained since")
	}
	e.oweFinish(box, o)
	e.owedSince(box, o, next)
	e.forget(box)
	if _, ok := e.owedFinish[box]; ok {
		t.Fatal("forgotten mailbox retained debt")
	}
	for i := range memoMax + 1 {
		e.oweFinish("one", providers.Occurrence{Kind: contracts.MailboxGmail, ID: fmt.Sprint(i)})
	}
	if len(e.owedFinish["one"]) != memoMax {
		t.Fatal("inner bound")
	}
	for i := range memoMax + 1 {
		e.oweFinish(fmt.Sprint(i), o)
	}
	if len(e.owedFinish) > memoMax {
		t.Fatal("outer bound")
	}
	if got := e.owedSince("absent", o, next); !got.Equal(next) {
		t.Fatal(got)
	}
	if _, ok := e.owedFinish["absent"]; ok {
		t.Fatal("lookup created debt")
	}
}
