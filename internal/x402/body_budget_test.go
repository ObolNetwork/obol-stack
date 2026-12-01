package x402

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/sync/semaphore"
)

// exhaust takes a whole pool, as stalled uploads would, until release runs.
func exhaust(t *testing.T, pool *semaphore.Weighted, size int64) (release func()) {
	t.Helper()
	if err := pool.Acquire(context.Background(), size); err != nil {
		t.Fatal(err)
	}
	done := false
	release = func() {
		if !done {
			pool.Release(size)
			done = true
		}
	}
	t.Cleanup(release)
	return release
}

func bodyReq(contentLength int64) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
	r.ContentLength = contentLength
	return r
}

func wantBusy(t *testing.T, name string, err error) {
	t.Helper()
	var bpe *bodyPolicyError
	if !errors.As(err, &bpe) || bpe.status != http.StatusServiceUnavailable {
		t.Fatalf("%s: got %v, want 503", name, err)
	}
}

func TestReadJSONObjectBody_ByteBudgets(t *testing.T) {
	orig := bodyBudgetWait
	bodyBudgetWait = 50 * time.Millisecond
	t.Cleanup(func() { bodyBudgetWait = orig })

	t.Run("stalled large uploads don't block small bodies", func(t *testing.T) {
		release := exhaust(t, largeBodyBudget, largeBodyBudgetSize)
		if _, err := readJSONObjectBody(bodyReq(13)); err != nil {
			t.Fatalf("small body blocked by a full large pool: %v", err)
		}
		_, err := readJSONObjectBody(bodyReq(smallBodyBytes + 1))
		wantBusy(t, "large body", err)
		_, err = readJSONObjectBody(bodyReq(-1))
		wantBusy(t, "chunked body", err)
		release()
		if _, err := readJSONObjectBody(bodyReq(-1)); err != nil {
			t.Fatalf("chunked body with a free pool: %v", err)
		}
	})

	t.Run("small bodies are bounded too", func(t *testing.T) {
		release := exhaust(t, smallBodyBudget, smallBodyBudgetSize)
		_, err := readJSONObjectBody(bodyReq(13))
		wantBusy(t, "small body with a full small pool", err)
		release()
		if _, err := readJSONObjectBody(bodyReq(13)); err != nil {
			t.Fatalf("small body with a free pool: %v", err)
		}
	})
}
