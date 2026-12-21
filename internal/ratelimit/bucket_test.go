package ratelimit

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestRedisAdmissionTimeoutIsBoundedAndCallerCancellationDoesNotFailOpen(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	accepted := make(chan net.Conn, 1)
	go func() {
		connection, err := listener.Accept()
		if err == nil {
			accepted <- connection
		}
	}()
	bucket, err := Open("redis://"+listener.Addr().String()+"/0", "bounded-fixture")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = bucket.Close() }()
	before := time.Now()
	decision, err := bucket.Allow(t.Context(), uuid.New(), 500, 1000)
	elapsed := time.Since(before)
	select {
	case connection := <-accepted:
		defer func() { _ = connection.Close() }()
	case <-time.After(time.Second):
		t.Fatal("the timeout fixture did not accept a real connection")
	}
	if err != nil || !decision.Allowed || !decision.Degraded || elapsed > 500*time.Millisecond {
		t.Fatalf("stalled Redis: decision=%+v err=%v elapsed=%s", decision, err, elapsed)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if decision, err = bucket.Allow(ctx, uuid.New(), 500, 1000); !errors.Is(err, context.Canceled) || decision.Allowed || decision.Degraded {
		t.Fatal("caller cancellation became a degraded admission")
	}
	for _, policy := range [][2]int{{0, 1}, {1, 0}, {100001, 1}, {1, 100001}} {
		if decision, err = bucket.Allow(t.Context(), uuid.New(), policy[0], policy[1]); err == nil || decision.Allowed {
			t.Fatal("an out-of-range policy was admitted")
		}
	}
	t.Logf("stalled_redis_elapsed=%s deadline=100ms fail_open=true caller_cancel_fail_open=false", elapsed)
}
