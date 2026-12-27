package webhooks

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/permaily-org/permaily/internal/store"
)

// A rollback across ADR 0042's HoldUntil (K9), both ways. The fixture is
// the state v0.22.1 writes, marshalled by v0.22.1's own code: every field
// it knows set, a notice in flight and a match waiting. v0.22.1 opens a
// state with json.Unmarshal (openFrom), which ignores a key it does not
// know, so it opens a state this release wrote with hold_until, evaluates
// at once as before, and drops the key when it writes the state again;
// this release opens what v0.22.1 wrote with no hold, so nothing waits.
func TestStateRollsBackAcrossHoldUntil(t *testing.T) {
	old, err := os.ReadFile("testdata/state-v0.22.1.json")
	if err != nil {
		t.Fatal(err)
	}
	key := bytes.Repeat([]byte{7}, 32)

	// What v0.22.1 wrote, opened here: every field as written, no hold,
	// and written again byte for byte.
	e := &store.Entry{Partition: shard("con_x"), Key: "con_x"}
	var mine state
	if err := json.Unmarshal(old, &mine); err != nil {
		t.Fatal(err)
	}
	if err := sealInto(key, e, mine); err != nil {
		t.Fatal(err)
	}
	var opened state
	if err := openFrom(key, e, &opened); err != nil {
		t.Fatal(err)
	}
	if !opened.HoldUntil.IsZero() || opened.InFlight == nil || opened.Waiting.Match == nil || len(opened.Progress.Recent) != 2 {
		t.Fatalf("v0.22.1's state opened as %+v", opened)
	}
	tr := &turn{st: &opened, now: opened.Due}
	if tr.held() {
		t.Fatal("a state v0.22.1 wrote holds its new mail")
	}
	again, _ := json.Marshal(opened)
	if !bytes.Equal(again, old) {
		t.Fatalf("v0.22.1's state written again differs:\n%s\n%s", again, old)
	}

	// What this release writes with a hold: v0.22.1's bytes and the one key
	// it does not know, so its json.Unmarshal opens it whole and its next
	// write drops the hold.
	opened.HoldUntil = opened.Due.Add(time.Minute)
	held, _ := json.Marshal(opened)
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(held, &keys); err != nil {
		t.Fatal(err)
	}
	if _, ok := keys["hold_until"]; !ok {
		t.Fatal("no hold_until written")
	}
	delete(keys, "hold_until")
	var oldKeys map[string]json.RawMessage
	if err := json.Unmarshal(old, &oldKeys); err != nil {
		t.Fatal(err)
	}
	stripped, _ := json.Marshal(keys)
	want, _ := json.Marshal(oldKeys)
	if !bytes.Equal(stripped, want) {
		t.Fatalf("a held state differs from v0.22.1's by more than hold_until:\n%s\n%s", stripped, want)
	}
}
