package api_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/darthsoup/goblinftp/internal/api"
	"github.com/darthsoup/goblinftp/internal/config"
	"github.com/darthsoup/goblinftp/internal/transfer"
	"github.com/darthsoup/goblinftp/internal/transfer/testutil"
)

const copyBody = `{"from":"/source","to":"/destination"}`

// blockingMock parks every List and copy until unblock is closed.
func blockingMock(started chan<- struct{}, unblock <-chan struct{}) *testutil.MockClient {
	mock := workingMock()
	mock.ListFn = func(string) ([]transfer.FileInfo, error) {
		started <- struct{}{}
		<-unblock
		return nil, nil
	}
	mock.StatFn = func(string) (transfer.FileInfo, error) {
		started <- struct{}{}
		<-unblock
		return transfer.FileInfo{}, transfer.ErrNotFound
	}
	return mock
}

// dialSequence hands out one client per connect, repeating the last one.
func dialSequence(clients ...transfer.Client) api.HandlerOption {
	var next atomic.Int32
	return api.WithDial(func(api.DialRequest) (transfer.Client, *api.HostKeyPrompt, error) {
		i := min(int(next.Add(1)), len(clients)) - 1
		return clients[i], nil, nil
	})
}

// newBubbleApp stops the background sweepers, which synctest requires.
func newBubbleApp(t *testing.T, cfg *config.Config, opts ...api.HandlerOption) *echo.Echo {
	t.Helper()
	app, store, throttle := newTestApp(t, cfg, opts...)
	t.Cleanup(store.Close)
	t.Cleanup(throttle.Close)
	return app
}

func listRoot(app *echo.Echo, sess sessionCtx) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/api/files?path=/", nil)
	addSession(req, sess)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)
	return rec
}

func listableMock() *testutil.MockClient {
	mock := workingMock()
	mock.ListFn = func(string) ([]transfer.FileInfo, error) { return nil, nil }
	return mock
}

func TestOneSessionCannotExhaustListingCapacity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started, unblock := make(chan struct{}, 100), make(chan struct{})
		app := newBubbleApp(t, defaultTestConfig(), dialSequence(blockingMock(started, unblock), listableMock()))
		busy, other := connectAndGetSession(t, app), connectAndGetSession(t, app)
		var done sync.WaitGroup
		for range 50 {
			done.Go(func() { listRoot(app, busy) })
		}
		synctest.Wait()
		rec := listRoot(app, other)
		close(unblock)
		done.Wait()
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})
}

func TestLongOperationsDoNotBlockListing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started, unblock := make(chan struct{}, 100), make(chan struct{})
		blocked := blockingMock(started, unblock)
		app := newBubbleApp(t, defaultTestConfig(), dialSequence(blocked, blocked, blocked, blocked, listableMock()))
		var done sync.WaitGroup
		for range 4 {
			sess := connectAndGetSession(t, app)
			done.Go(func() { doJSON(app, sess, http.MethodPatch, "/api/files/copy", copyBody) })
		}
		synctest.Wait()
		require.Len(t, started, 4)
		rec := listRoot(app, connectAndGetSession(t, app))
		close(unblock)
		done.Wait()
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})
}

func TestSaturatedOperationsWaitBeforeBeingRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		freeAfter time.Duration
		refused   bool
	}{
		"slot frees in time": {freeAfter: time.Second},
		"slot stays busy":    {freeAfter: time.Hour, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started, unblock := make(chan struct{}, 100), make(chan struct{})
				blocked := blockingMock(started, unblock)
				last := workingMock()
				last.StatFn = func(string) (transfer.FileInfo, error) { return transfer.FileInfo{}, transfer.ErrNotFound }
				app := newBubbleApp(t, defaultTestConfig(), dialSequence(blocked, blocked, blocked, blocked, last))
				var done sync.WaitGroup
				for range 4 {
					sess := connectAndGetSession(t, app)
					done.Go(func() { doJSON(app, sess, http.MethodPatch, "/api/files/copy", copyBody) })
				}
				synctest.Wait()
				done.Go(func() { time.Sleep(tc.freeAfter); close(unblock) })
				rec := doJSON(app, connectAndGetSession(t, app), http.MethodPatch, "/api/files/copy", copyBody)
				if tc.refused {
					assert.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
				} else {
					assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
				}
				done.Wait()
			})
		})
	}
}

// stalledWriter blocks on the first body byte, like a browser that stops reading.
type stalledWriter struct {
	*httptest.ResponseRecorder
	unblock <-chan struct{}
}

func (w stalledWriter) Write(p []byte) (int, error) {
	<-w.unblock
	return w.ResponseRecorder.Write(p)
}

func TestStreamingAFinishedZipDoesNotHoldCapacity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		unblock := make(chan struct{})
		mock := workingMock()
		mock.StatFn = func(string) (transfer.FileInfo, error) { return transfer.FileInfo{Name: "a", Size: 1}, nil }
		mock.DownloadFn = func(string) (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("a")), nil }
		other := workingMock()
		other.StatFn = func(string) (transfer.FileInfo, error) { return transfer.FileInfo{}, transfer.ErrNotFound }
		cfg := defaultTestConfig()
		cfg.DataDir = t.TempDir()
		app := newBubbleApp(t, cfg, dialSequence(mock, other))
		sess := connectAndGetSession(t, app)
		var done sync.WaitGroup
		for range 4 {
			done.Go(func() {
				req := httptest.NewRequest(http.MethodPost, "/api/files/download-zip", strings.NewReader(`{"paths":["/a"]}`))
				req.Header.Set("Content-Type", "application/json")
				addSession(req, sess)
				app.ServeHTTP(stalledWriter{httptest.NewRecorder(), unblock}, req)
			})
		}
		synctest.Wait()
		rec := doJSON(app, connectAndGetSession(t, app), http.MethodPatch, "/api/files/copy", copyBody)
		close(unblock)
		done.Wait()
		assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	})
}
