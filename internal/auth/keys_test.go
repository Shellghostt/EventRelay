package auth

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestAPIKeysAuthenticateWholeValueAndBoundPHCParameters(t *testing.T) {
	a, err := Generate(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	b, err := Generate(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if a.Value == b.Value || a.Prefix == b.Prefix || bytes.Equal(a.Hash, b.Hash) || len(a.Value) != KeyLength {
		t.Fatal("keys must use independent random material")
	}
	if p, ok := Prefix(a.Value); !ok || p != a.Prefix {
		t.Fatal("generated prefix does not parse")
	}
	if ok, err := Verify(t.Context(), a.Value, a.Hash); !ok || err != nil {
		t.Fatal("valid value must authenticate", err)
	}
	if ok, err := Verify(t.Context(), b.Value, a.Hash); ok || err != nil {
		t.Fatal("wrong key authenticated", err)
	}
	for _, bad := range []string{"", "$argon2id$v=19$m=4294967295,t=3,p=1$bad$bad", string(a.Hash) + "$extra", strings.Repeat("x", 129)} {
		if ok, err := Verify(t.Context(), a.Value, []byte(bad)); ok || !errors.Is(err, ErrInvalid) {
			t.Fatal("malformed or unbounded hash was accepted")
		}
	}
	if _, ok := Prefix(a.Value + " "); ok {
		t.Fatal("key aliases must not authenticate")
	}
}

func TestAPIKeyWorkIsBoundedAndCancelledWithoutPrivilegedFallback(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Generate(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled work must fail")
	}
	hashSlots <- struct{}{}
	hashSlots <- struct{}{}
	if _, err := Generate(t.Context()); !errors.Is(err, ErrBusy) {
		t.Fatal("busy work must fail")
	}
	<-hashSlots
	<-hashSlots
	if TenantID(t.Context()) != uuid.Nil {
		t.Fatal("missing identity gained tenant access")
	}
	p := Principal{TenantID: uuid.New(), KeyID: uuid.New()}
	if TenantID(WithPrincipal(t.Context(), p)) != p.TenantID {
		t.Fatal("trusted principal was replaced")
	}
}

func TestAPIKeyCancellationDuringHashReturnsCancellationAndReleasesCapacity(t *testing.T) {
	key, err := Generate(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer clear(key.Hash)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := Verify(ctx, key.Value, key.Hash)
		done <- err
	}()
	deadline := time.Now().Add(time.Second)
	for len(hashSlots) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if len(hashSlots) != 1 {
		t.Fatal("verification did not acquire a bounded hash slot")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal("an interrupted real hash lost its cancellation", err)
	}
	if len(hashSlots) != 0 {
		t.Fatal("an interrupted hash retained capacity")
	}
}
