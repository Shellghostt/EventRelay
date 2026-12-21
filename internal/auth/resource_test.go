package auth

import (
	"runtime"
	"testing"
)

func TestAPIKeyHashLifecyclesReleaseHeapAndGoroutines(t *testing.T) {
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	g := runtime.NumGoroutine()
	for i := 0; i < 12; i++ {
		key, err := Generate(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		ok, err := Verify(t.Context(), key.Value, key.Hash)
		if err != nil || !ok {
			t.Fatal("key lifecycle failed", err)
		}
		clear(key.Hash)
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	var retained uint64
	if after.HeapAlloc > before.HeapAlloc {
		retained = after.HeapAlloc - before.HeapAlloc
	}
	if retained > 8<<20 || runtime.NumGoroutine() > g+2 {
		t.Fatal("bounded key lifecycles retained excessive resources")
	}
	t.Logf("key_lifecycles=12 heap_before=%d heap_after=%d retained=%d goroutine_delta=%d", before.HeapAlloc, after.HeapAlloc, retained, runtime.NumGoroutine()-g)
}

func BenchmarkAPIKeyVerify(b *testing.B) {
	key, err := Generate(b.Context())
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		ok, err := Verify(b.Context(), key.Value, key.Hash)
		if err != nil || !ok {
			b.Fatal(err)
		}
	}
}
