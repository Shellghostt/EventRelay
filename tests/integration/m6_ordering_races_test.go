package integration

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shellghostt/eventrelay/internal/store"
	"github.com/shellghostt/eventrelay/tests/testutil"
)

func m6OrderingWaitLock(t *testing.T, h *testutil.Harness, app string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		var waiting bool
		if err := h.SQL.QueryRow(t.Context(), `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE application_name=$1 AND wait_event_type='Lock')`, app).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("fixture did not reach the intended lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestM6OrderingTailReplayRacesFreshAdmission(t *testing.T) {
	for _, replayFirst := range []bool{true, false} {
		name := "admission-first"
		if replayFirst {
			name = "replay-first"
		}
		t.Run(name, func(t *testing.T) {
			h := testutil.New(t)
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			ep := m6OrderedEndpoint(t, h, "https://race.example", 3)
			tail := h.Event(t, ep)
			m6OrderingFinish(t, h, ep, tail.ID)
			gate, err := h.SQL.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = gate.Rollback(context.Background()) }()
			if replayFirst {
				_, err = gate.Exec(ctx, `SELECT singleton FROM admission_capacity FOR UPDATE`)
			} else {
				_, err = gate.Exec(ctx, `SELECT id FROM events WHERE id=$1 FOR UPDATE`, tail.ID)
			}
			if err != nil {
				t.Fatal(err)
			}
			app := "ordering-race-" + uuid.NewString()
			replayer, err := store.Open(ctx, h.DSN+"&application_name="+app)
			if err != nil {
				t.Fatal(err)
			}
			defer replayer.Close()
			replayed := make(chan error, 1)
			go func() { _, err := replayer.Replay(ctx, ep.TenantID, tail.ID, 0); replayed <- err }()
			m6OrderingWaitLock(t, h, app)
			admitted := make(chan error, 1)
			if replayFirst {
				go func() {
					_, _, err := h.Store.AcceptEvent(ctx, ep.TenantID, ep.ID, "next", []byte(`{}`), "", nil)
					admitted <- err
				}()
				if err = gate.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				if err = <-replayed; err != nil {
					t.Fatal("tail replay lost its established position", err)
				}
				if err = <-admitted; err != nil {
					t.Fatal(err)
				}
				if h.Status(t, tail.ID) != store.StatusPending || m6Count(t, h, "delivery_cycles") != 1 {
					t.Fatal("accepted replay did not retain its head")
				}
			} else {
				if _, _, err = h.Store.AcceptEvent(ctx, ep.TenantID, ep.ID, "next", []byte(`{}`), "", nil); err != nil {
					t.Fatal(err)
				}
				if err = gate.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				if err = <-replayed; !errors.Is(err, store.ErrOrderedReplay) {
					t.Fatal("older replay bypassed committed admission", err)
				}
				if h.Status(t, tail.ID) != store.StatusDelivered || m6Count(t, h, "delivery_cycles") != 0 {
					t.Fatal("conflicting replay changed history")
				}
			}
			if m6OrderingCounter(t, h, ep) != 2 {
				t.Fatal("race lost admission identity")
			}
		})
	}
}
