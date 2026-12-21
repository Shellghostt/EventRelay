package integration

import (
	"context"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/shellghostt/eventrelay/internal/store"
	"github.com/shellghostt/eventrelay/tests/testutil"
)

func TestM5ClaimChecksPreviousSecretExpiryAfterEndpointLock(t *testing.T) {
	h := testutil.New(t)
	ep := h.Endpoint(t, "https://destination.example")
	if _, err := h.Store.RotateSecrets(t.Context(), ep.TenantID, ep.ID, 1, 300*time.Second, []byte(strings.Repeat("i", 32)), []byte(strings.Repeat("d", 32))); err != nil {
		t.Fatal(err)
	}
	event := h.Event(t, ep)
	if _, err := h.SQL.Exec(t.Context(), `UPDATE endpoints SET secrets_previous_expires_at=clock_timestamp()+interval '1 second' WHERE id=$1`, ep.ID); err != nil {
		t.Fatal(err)
	}
	dsn, err := url.Parse(h.DSN)
	if err != nil {
		t.Fatal(err)
	}
	query := dsn.Query()
	query.Set("application_name", "m5-expiry-fixture")
	dsn.RawQuery = query.Encode()
	claimStore, err := store.Open(t.Context(), dsn.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(claimStore.Close)
	hold, err := h.SQL.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hold.Rollback(context.Background()) }()
	if _, err := hold.Exec(t.Context(), `SELECT id FROM endpoints WHERE id=$1 FOR UPDATE`, ep.ID); err != nil {
		t.Fatal(err)
	}
	type result struct {
		lease store.Lease
		err   error
	}
	done := make(chan result, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	go func() {
		lease, err := claimStore.Claim(ctx, ep.TenantID, event.ID, "grace-lock-wait", time.Minute)
		done <- result{lease, err}
	}()
	for {
		var waiting bool
		if err := h.SQL.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE application_name='m5-expiry-fixture' AND state='active' AND wait_event_type='Lock' AND query LIKE '%endpoints%')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	var unexpired bool
	if err := h.SQL.QueryRow(ctx, `SELECT secrets_previous_expires_at>clock_timestamp() FROM endpoints WHERE id=$1`, ep.ID).Scan(&unexpired); err != nil || !unexpired {
		t.Fatal("the claim did not begin its observed lock wait before expiry", err)
	}
	for unexpired {
		time.Sleep(10 * time.Millisecond)
		if err := h.SQL.QueryRow(ctx, `SELECT secrets_previous_expires_at>clock_timestamp() FROM endpoints WHERE id=$1`, ep.ID).Scan(&unexpired); err != nil {
			t.Fatal(err)
		}
	}
	if err := hold.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-done:
		if result.err != nil || len(result.lease.Endpoint.DeliverySecretPrevious) != 0 || result.lease.Endpoint.Revision != 2 {
			t.Fatal("a blocked claim retained the expired delivery generation", result.err)
		}
		if err := h.Store.Finish(t.Context(), result.lease, store.AttemptResult{Outcome: "success", Status: 204}, nil); err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("the endpoint lock waiter did not resume", ctx.Err())
	}
	t.Log("observed endpoint lock wait began before grace expiry; resumed claim retained only the current delivery key")
}
