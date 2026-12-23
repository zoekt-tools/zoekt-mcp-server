package link_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/gcstest"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/github"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/link"
)

const (
	bucket = "zoekt-mcp-links"
	object = "links/github-links.json"
)

func gcsStore(t *testing.T, fake *gcstest.Server) *link.GCSStore {
	t.Helper()

	s, err := newGCSStore(t, fake)
	if err != nil {
		t.Fatal(err)
	}

	return s
}

func newGCSStore(t *testing.T, fake *gcstest.Server) (*link.GCSStore, error) {
	t.Helper()
	hc := oauth2.NewClient(t.Context(), oauth2.StaticTokenSource(&oauth2.Token{AccessToken: gcstest.Token}))

	return link.NewGCSStoreWithClient(t.Context(), hc, fake.URL, bucket, object)
}

func uploads(fake *gcstest.Server) []gcstest.Request {
	return slices.DeleteFunc(fake.Requests(), func(r gcstest.Request) bool { return r.Method != http.MethodPost })
}

func status(rs []gcstest.Request, code int) int {
	n := 0

	for _, r := range rs {
		if r.Status == code {
			n++
		}
	}

	return n
}

func TestGCSStore(t *testing.T) {
	t.Parallel()
	fake := gcstest.Serve(t)

	s := gcsStore(t, fake)
	if raw, _, ok := fake.Object(bucket, object); !ok || !bytes.Contains(raw, []byte(`"bindings": []`)) {
		t.Errorf("opening a store on an empty bucket left %q, want an empty document, so a wrong bucket fails at start", raw)
	}

	testStore(t, s)

	ups := uploads(fake)
	if len(ups) != 4 || status(ups, http.StatusOK) != 4 || ups[0].URL.Query().Get("ifGenerationMatch") != "0" {
		t.Errorf(
			"uploads = %v, want one that creates the object and one for each of the three bindings that were kept, and none for a lookup or a refusal",
			ups,
		)
	}

	for _, r := range ups {
		q := r.URL.Query()
		if !q.Has("ifGenerationMatch") {
			t.Errorf("upload %s has no ifGenerationMatch", r.URL)
		}

		if q.Has("predefinedAcl") {
			t.Errorf("upload %s sets an ACL, want the bucket's uniform access alone", r.URL)
		}
	}

	reopened := gcsStore(t, fake)
	for subject, want := range map[string]github.UserID{"alice": 102, "bob": 101} {
		if b, ok := lookup(t, reopened, subject); !ok || b.GitHubID != want {
			t.Errorf("from another instance, %s = %+v, %v, want %d", subject, b, ok, want)
		}
	}

	fake.Delete(bucket, object)

	if _, ok := lookup(t, s, "alice"); ok {
		t.Error("after the operator deleted the object, alice is still found")
	}

	err := s.Bind(t.Context(), binding("alice", 101))
	if err != nil {
		t.Errorf("binding after the object was deleted: %v", err)
	}

	if b, ok := lookup(t, reopened, "alice"); !ok || b.GitHubID != 101 {
		t.Errorf("after the object was recreated, alice = %+v, %v", b, ok)
	}
}

func TestGCSStoreConcurrentBinds(t *testing.T) {
	t.Parallel()
	fake := gcstest.Serve(t)
	testConcurrentBinds(t, gcsStore(t, fake), gcsStore(t, fake))
}

// collide holds the next two downloads until both have started, so that
// two writers read one generation and one of them must retry.
func collide(fake *gcstest.Server) {
	fake.Fail(gcstest.Fault{Method: http.MethodGet, Delay: 200 * time.Millisecond, Times: 2})
}

func bindBoth(t *testing.T, a, b link.Store, ba, bb link.Binding) (error, error) {
	t.Helper()

	var (
		errA, errB error
		wg         sync.WaitGroup
	)
	wg.Go(func() { errA = a.Bind(t.Context(), ba) })
	wg.Go(func() { errB = b.Bind(t.Context(), bb) })
	wg.Wait()

	return errA, errB
}

func TestGCSStoreTwoInstancesBothLand(t *testing.T) {
	t.Parallel()
	fake := gcstest.Serve(t)
	a, b := gcsStore(t, fake), gcsStore(t, fake)
	collide(fake)

	errA, errB := bindBoth(t, a, b, binding("alice", 101), binding("bob", 102))
	if errA != nil || errB != nil {
		t.Fatalf("binds = %v, %v", errA, errB)
	}

	if n := status(uploads(fake), http.StatusPreconditionFailed); n == 0 {
		t.Error("no upload lost a race, so the test proved nothing about retries")
	}

	for subject, want := range map[string]github.UserID{"alice": 101, "bob": 102} {
		if got, ok := lookup(t, a, subject); !ok || got.GitHubID != want {
			t.Errorf("%s = %+v, %v, want %d", subject, got, ok, want)
		}
	}
}

func TestGCSStoreOneGitHubIDTwoSubjects(t *testing.T) {
	t.Parallel()
	fake := gcstest.Serve(t)
	a, b := gcsStore(t, fake), gcsStore(t, fake)
	collide(fake)

	errA, errB := bindBoth(t, a, b, binding("alice", 101), binding("mallory", 101))

	var winner, loser string

	switch {
	case errA == nil && errors.Is(errB, link.ErrTaken):
		winner, loser = "alice", "mallory"
	case errB == nil && errors.Is(errA, link.ErrTaken):
		winner, loser = "mallory", "alice"
	default:
		t.Fatalf("binds = %v, %v, want one nil and one ErrTaken", errA, errB)
	}

	if got, ok := lookup(t, a, winner); !ok || got.GitHubID != 101 {
		t.Errorf("winner %s = %+v, %v", winner, got, ok)
	}

	if _, ok := lookup(t, b, loser); ok {
		t.Errorf("loser %s was stored", loser)
	}
}

func TestGCSStoreGivesUpAfterLosingEveryRace(t *testing.T) {
	t.Parallel()
	fake := gcstest.Serve(t)
	s := gcsStore(t, fake)

	err := s.Bind(t.Context(), binding("alice", 101))
	if err != nil {
		t.Fatal(err)
	}

	before, gen, _ := fake.Object(bucket, object)
	fake.Fail(gcstest.Fault{Method: http.MethodPost, Status: http.StatusPreconditionFailed})

	start := time.Now()

	err = s.Bind(t.Context(), binding("bob", 102))
	if err == nil || errors.Is(err, link.ErrTaken) {
		t.Errorf("a bind that lost every race = %v, want an error other than ErrTaken", err)
	}

	if lost := status(uploads(fake), http.StatusPreconditionFailed); lost < 2 || lost > 10 {
		t.Errorf("%d uploads lost, want a few retries and then a stop", lost)
	}

	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("giving up took %s", d)
	}

	after, genAfter, _ := fake.Object(bucket, object)
	if !bytes.Equal(before, after) || gen != genAfter {
		t.Errorf("the object changed after a failed bind:\n%s", after)
	}

	if _, ok := lookup(t, s, "bob"); ok {
		t.Error("a failed bind is visible")
	}
}

func TestGCSStoreFailsClosed(t *testing.T) {
	t.Parallel()
	fake := gcstest.Serve(t)
	fake.Put(bucket, object, []byte(`{"bindings":[{"issuer":"x"`))

	_, err := newGCSStore(t, fake)
	if err == nil {
		t.Error("a store opened on a corrupt object, want it to stop the server at start")
	}

	fake.Put(bucket, object, []byte(`{"bindings":[]}`))
	s := gcsStore(t, fake)
	fake.Put(bucket, object, []byte("alice: 101\n"))

	_, ok, err := s.Lookup(t.Context(), issuer, "alice")
	if err == nil {
		t.Errorf("a corrupt object answered a lookup with %v, want an error rather than unlinked", ok)
	}

	err = s.Bind(t.Context(), binding("alice", 101))
	if err == nil {
		t.Error("a bind over a corrupt object succeeded")
	}

	if n := len(uploads(fake)); n != 0 {
		t.Errorf("%d uploads over a corrupt object, want none", n)
	}

	fake.Put(bucket, object, []byte(`{"bindings":[]}`))
	fake.Fail(gcstest.Fault{Method: http.MethodGet, Status: http.StatusServiceUnavailable, Times: 1})

	_, _, err = s.Lookup(t.Context(), issuer, "alice")
	if err == nil {
		t.Error("a lookup answered by a 503 succeeded")
	}

	fake.Fail(gcstest.Fault{Method: http.MethodPost, Status: http.StatusServiceUnavailable, Times: 1})

	err = s.Bind(t.Context(), binding("alice", 101))
	if err == nil {
		t.Error("a bind answered by a 503 succeeded")
	}

	fake.Fail(gcstest.Fault{Method: http.MethodGet, Status: http.StatusForbidden, Times: 1})

	_, _, err = s.Lookup(t.Context(), issuer, "alice")
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("a lookup answered by a 403 = %v, want an error that names the status", err)
	}
}

func TestGCSStoreGivesUpOnASlowResponse(t *testing.T) {
	t.Parallel()
	fake := gcstest.Serve(t)
	s := gcsStore(t, fake)
	fake.Fail(gcstest.Fault{Method: http.MethodGet, Delay: time.Minute})

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()

	_, _, err := s.Lookup(ctx, issuer, "alice")
	if err == nil {
		t.Error("a lookup that outlived its context succeeded")
	}

	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("a lookup took %s after its context ended", d)
	}
}
