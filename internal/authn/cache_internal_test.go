package authn

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"

	"github.com/zoekt-tools/zoekt-mcp-server/tools"
)

var alice = tools.Caller{Subject: "1001", Email: "alice@example.com"}

type fakeVerifier struct {
	lifetime time.Duration
	err      error
	hold     chan struct{}

	mu    sync.Mutex
	calls int
}

func (f *fakeVerifier) verify(ctx context.Context, _ string) (identity, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()

	if f.hold != nil {
		<-f.hold

		err := ctx.Err()
		if err != nil {
			return identity{}, err
		}
	}

	if f.err != nil {
		return identity{}, f.err
	}

	return identity{caller: alice, expires: time.Now().Add(f.lifetime)}, nil
}

func (f *fakeVerifier) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.calls
}

func TestCacheSharesOneLookupForConcurrentMisses(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := &fakeVerifier{lifetime: time.Hour, hold: make(chan struct{})}
		c := newCache(f, 5*time.Minute)

		first, cancelFirst := context.WithCancel(t.Context())
		defer cancelFirst()

		release := sync.OnceFunc(func() { close(f.hold) })
		defer release()

		firstResult := make(chan error, 1)

		var wg sync.WaitGroup
		wg.Go(func() {
			_, err := c.verify(first, "token")
			firstResult <- err
		})
		synctest.Wait()

		for range 9 {
			wg.Go(func() {
				id, err := c.verify(t.Context(), "token")
				if err != nil || id.caller != alice {
					t.Errorf("got %v, %v, want alice", id, err)
				}
			})
		}

		synctest.Wait()
		cancelFirst()
		synctest.Wait()

		select {
		case err := <-firstResult:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("canceled waiter returned %v, want context.Canceled", err)
			}
		default:
			t.Error("canceled waiter still blocked on the shared lookup")
		}

		release()
		wg.Wait()

		if n := f.count(); n != 1 {
			t.Errorf("10 concurrent misses made %d lookups, want 1", n)
		}
	})
}

func TestCacheEntryEndsAtTheEarlierOfTTLAndExpiry(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name     string
		lifetime time.Duration
		cached   time.Duration
	}{
		{name: "token expires before the ttl", lifetime: time.Minute, cached: time.Minute},
		{name: "ttl ends before the token expires", lifetime: time.Hour, cached: 5 * time.Minute},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				f := &fakeVerifier{lifetime: tt.lifetime}

				c := newCache(f, 5*time.Minute)
				for range 2 {
					_, err := c.verify(t.Context(), "token")
					if err != nil {
						t.Fatal(err)
					}
				}

				time.Sleep(tt.cached - time.Second)

				_, err := c.verify(t.Context(), "token")
				if err != nil || f.count() != 1 {
					t.Fatalf("before %v: %d lookups, %v, want 1", tt.cached, f.count(), err)
				}

				time.Sleep(time.Second)

				_, err = c.verify(t.Context(), "token")
				if err != nil || f.count() != 2 {
					t.Errorf("at %v: %d lookups, %v, want 2", tt.cached, f.count(), err)
				}
			})
		})
	}
}

func TestCacheDoesNotRememberFailures(t *testing.T) {
	t.Parallel()

	for _, err := range []error{invalid("expired"), errUnavailable} {
		f := &fakeVerifier{err: err}

		c := newCache(f, 5*time.Minute)
		for range 2 {
			_, got := c.verify(t.Context(), "token")
			if !errors.Is(got, err) {
				t.Errorf("got %v, want %v", got, err)
			}
		}

		if f.count() != 2 {
			t.Errorf("%v: %d lookups for 2 calls, want 2", err, f.count())
		}
	}

	if !errors.Is(invalid("expired"), auth.ErrInvalidToken) || errors.Is(errUnavailable, auth.ErrInvalidToken) {
		t.Error("invalid must wrap auth.ErrInvalidToken and errUnavailable must not")
	}
}
