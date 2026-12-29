package ingest

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
)

type blockedBody struct {
	started chan<- struct{}
	release <-chan struct{}
}

func (b blockedBody) Read([]byte) (int, error) {
	b.started <- struct{}{}
	<-b.release
	return 0, errors.New("synthetic read failure")
}
func (blockedBody) Close() error { return nil }

type observedBody struct{ reads atomic.Int32 }

func (b *observedBody) Read([]byte) (int, error) {
	b.reads.Add(1)
	return 0, errors.New("synthetic read failure")
}
func (*observedBody) Close() error { return nil }

func TestIngestBufferBoundsAcrossRoutersAndReleasesOnReadFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		max  int64
		n    int
	}{{"request-count", 1, 64}, {"reserved-bytes", 32 << 20, 2}} {
		t.Run(tc.name, func(t *testing.T) {
			routers := make([]http.Handler, 2)
			for i := range routers {
				r := chi.NewRouter()
				r.Method("POST", "/v1/endpoints/{id}/events", &Handler{MaxPayloadBytes: tc.max})
				routers[i] = r
			}
			const path = "/v1/endpoints/aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee/events"
			started := make(chan struct{}, tc.n)
			release := make(chan struct{})
			var once sync.Once
			defer once.Do(func() { close(release) })
			var wg sync.WaitGroup
			results := make(chan int, tc.n)
			for i := range tc.n {
				wg.Go(func() {
					r := httptest.NewRequest("POST", path, nil)
					r.Body = blockedBody{started: started, release: release}
					w := httptest.NewRecorder()
					routers[i%2].ServeHTTP(w, r)
					results <- w.Code
				})
			}
			for range tc.n {
				select {
				case <-started:
				case <-time.After(5 * time.Second):
					t.Fatal("body readers did not reach the configured bound")
				}
			}
			body := &observedBody{}
			r := httptest.NewRequest("POST", path, nil)
			r.Body = body
			w := httptest.NewRecorder()
			routers[1].ServeHTTP(w, r)
			if w.Code != 429 || w.Header().Get("Retry-After") != "1" || body.reads.Load() != 0 {
				t.Fatalf("buffer saturation code=%d reads=%d", w.Code, body.reads.Load())
			}
			once.Do(func() { close(release) })
			wg.Wait()
			close(results)
			for code := range results {
				if code != 400 {
					t.Fatalf("read failure code=%d", code)
				}
			}
			r = httptest.NewRequest("POST", path, nil)
			r.Body = body
			w = httptest.NewRecorder()
			routers[0].ServeHTTP(w, r)
			if w.Code != 400 || body.reads.Load() != 1 {
				t.Fatalf("reservation leaked: code=%d reads=%d", w.Code, body.reads.Load())
			}
		})
	}
}
