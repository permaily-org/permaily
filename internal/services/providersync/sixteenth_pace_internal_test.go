package providersync

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/store"
)

func TestSixteenthWritePace(t *testing.T) {
	for _, real := range []bool{false, true} {
		t.Run(fmt.Sprintf("system-clock-%v", real), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				st, mem := boxStep(t, contracts.MailboxOutlook)
				e := st.e
				e.cfg.Keys = keysFunc{}
				if real {
					e.clock = SystemClock{}
				}
				delay := 500 * time.Millisecond
				mem.Interrupt = func(ctx context.Context, s store.Step, p, k string) error {
					if s == store.StepEntry {
						if real {
							time.Sleep(delay)
						} else {
							if err := e.clock.Sleep(ctx, delay); err != nil {
								return err
							}
						}
					}
					return nil
				}
				// A new enclave has no estimate until its first successful schedule write; the poll's lease is such a write.
				if e.writePace.Load() != 0 {
					t.Fatal("nonzero initial pace")
				}
				_, err := e.putSchedule(context.Background(), "mbx_abcdefghijklmnopqrstuvwxyz", &Schedule{V: 1, Kind: contracts.MailboxOutlook, NextDue: e.now()}, 0)
				must(t, err)
				if got := time.Duration(e.writePace.Load()); got != delay {
					t.Fatalf("cold schedule write pace=%v", got)
				}
				st.folds = map[string]*foldEntry{}
				for i := 0; i < providers.MaxFolders; i++ {
					st.folds[fmt.Sprint(i)] = &foldEntry{dirty: true, c: &FolderCursor{V: 1}}
				}
				st.reserveWrites()
				if st.cutoff() != WritesReserve {
					t.Fatalf("slow pace cutoff=%v", st.cutoff())
				}
				// The value is enclave-wide and last-write, rather than a maximum or an unbounded cumulative measurement.
				delay = 5 * time.Millisecond
				_, err = e.putSchedule(context.Background(), "mbx_bbcdefghijklmnopqrstuvwxyz", &Schedule{V: 1, Kind: contracts.MailboxGmail, NextDue: e.now()}, 0)
				must(t, err)
				if got := time.Duration(e.writePace.Load()); got != delay {
					t.Fatalf("later other-mailbox pace=%v", got)
				}
				st.reserveWrites()
				if st.cutoff() != StepCutoff {
					t.Fatalf("single slow write poisoned later reserve: %v", st.cutoff())
				}
			})
		})
	}
}
