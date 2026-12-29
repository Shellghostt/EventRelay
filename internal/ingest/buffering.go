package ingest

import "sync"

// Reservations are process-wide, including independently constructed routers.
// They bound logical body capacity, not RSS/decoding/allocator overhead.
const (
	maxBufferedRequests = 64
	maxBufferedBytes    = 64 << 20
)

type bufferBudget struct {
	mu       sync.Mutex
	requests int
	bytes    int64
}

var ingestBuffers bufferBudget

func (b *bufferBudget) acquire(bytes int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if bytes < 1 || bytes > maxBufferedBytes || b.requests >= maxBufferedRequests || bytes > maxBufferedBytes-b.bytes {
		return false
	}
	b.requests++
	b.bytes += bytes
	return true
}

func (b *bufferBudget) release(bytes int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.requests--
	b.bytes -= bytes
}
