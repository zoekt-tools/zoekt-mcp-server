package github_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/github"
	"github.com/zoekt-tools/zoekt-mcp-server/tools"
)

var errDirectoryDown = errors.New("directory down")

func writeIdentities(t *testing.T, path, yaml string) {
	t.Helper()

	err := os.WriteFile(path, []byte(yaml), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func TestFileIdentity(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "github-users.yaml")
	writeIdentities(t, path, "alice@example.com: 101\nbob@example.com: 102\n")

	id, err := github.NewFileIdentity(path)
	if err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()

	u, err := id.User(ctx, tools.Caller{Email: "alice@example.com"})
	if err != nil || u != alice {
		t.Errorf("alice: got %d, %v, want %d", u, err, alice)
	}

	_, err = id.User(ctx, tools.Caller{Email: "mallory@example.com"})
	if !errors.Is(err, github.ErrUnlinked) {
		t.Errorf("an email the file does not hold: got %v, want ErrUnlinked", err)
	}

	writeIdentities(t, path, "bob@example.com: 102\n")

	_, err = id.User(ctx, tools.Caller{Email: "alice@example.com"})
	if !errors.Is(err, github.ErrUnlinked) {
		t.Errorf("after the operator removed alice: got %v, want ErrUnlinked", err)
	}

	err = os.Remove(path)
	if err != nil {
		t.Fatal(err)
	}

	_, err = id.User(ctx, tools.Caller{Email: "bob@example.com"})
	if err == nil || errors.Is(err, github.ErrUnlinked) {
		t.Errorf("a missing file: got %v, want an error that is not ErrUnlinked", err)
	}
}

func TestFileIdentityRejectsABadFile(t *testing.T) {
	t.Parallel()

	for name, yaml := range map[string]string{
		"uppercase email":    "Alice@example.com: 101\n",
		"not an email":       "alice: 101\n",
		"login, not ID":      "alice@example.com: alice\n",
		"zero ID":            "alice@example.com: 0\n",
		"duplicate":          "alice@example.com: 101\nalice@example.com: 102\n",
		"one ID, two emails": "alice@example.com: 101\nmallory@example.com: 101\n",
		"a list":             "- alice@example.com\n",
	} {
		path := filepath.Join(t.TempDir(), "github-users.yaml")
		writeIdentities(t, path, yaml)

		_, err := github.NewFileIdentity(path)
		if err == nil {
			t.Errorf("%s: NewFileIdentity accepted %q", name, yaml)
		}
	}

	_, err := github.NewFileIdentity(filepath.Join(t.TempDir(), "none.yaml"))
	if err == nil {
		t.Error("a missing file: NewFileIdentity succeeded")
	}
}

type countingIdentity struct {
	mu     sync.Mutex
	emails []string
	answer func(email string) (github.UserID, error)
}

func (c *countingIdentity) User(_ context.Context, caller tools.Caller) (github.UserID, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.emails = append(c.emails, caller.Email)

	return c.answer(caller.Email)
}

func (c *countingIdentity) seen() []string {
	c.mu.Lock()
	defer c.mu.Unlock()

	return append([]string(nil), c.emails...)
}

func TestCachedIdentity(t *testing.T) {
	t.Parallel()

	down := false
	src := &countingIdentity{answer: func(email string) (github.UserID, error) {
		switch {
		case down:
			return 0, errDirectoryDown
		case email == "alice@example.com":
			return alice, nil
		default:
			return 0, github.ErrUnlinked
		}
	}}
	c := &clock{now: time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)}
	id := github.Cached(src, 10*time.Minute)
	github.SetIdentityClock(id, c.Now)

	ctx := t.Context()

	for _, email := range []string{"alice@example.com", " Alice@Example.COM "} {
		u, err := id.User(ctx, tools.Caller{Email: email})
		if err != nil || u != alice {
			t.Errorf("%q: got %d, %v, want alice", email, u, err)
		}
	}

	for range 2 {
		_, err := id.User(ctx, tools.Caller{Email: "mallory@example.com"})
		if !errors.Is(err, github.ErrUnlinked) {
			t.Errorf("mallory: got %v, want ErrUnlinked", err)
		}
	}

	for _, email := range []string{"", "   "} {
		_, err := id.User(ctx, tools.Caller{Subject: "s", Email: email})
		if !errors.Is(err, github.ErrUnlinked) {
			t.Errorf("email %q: got %v, want ErrUnlinked", email, err)
		}
	}

	want := []string{"alice@example.com", "mallory@example.com", "mallory@example.com"}
	if got := src.seen(); len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Errorf("the source saw %q, want %q: one lookup per success, every failure, never an empty email", got, want)
	}

	down = true

	c.set(c.Now().Add(9 * time.Minute))

	u, err := id.User(ctx, tools.Caller{Email: "alice@example.com"})
	if err != nil || u != alice {
		t.Errorf("source down inside identityTTL: got %d, %v, want the cached alice", u, err)
	}

	c.set(c.Now().Add(time.Minute))

	_, err = id.User(ctx, tools.Caller{Email: "alice@example.com"})
	if err == nil {
		t.Error("source down at identityTTL: got a user, want the source's error")
	}
}

func TestCachedIdentityKeysOnTheSubject(t *testing.T) {
	t.Parallel()

	src := &countingIdentity{answer: func(string) (github.UserID, error) { return alice, nil }}
	id := github.Cached(src, 10*time.Minute)
	ctx := t.Context()

	u, err := id.User(ctx, tools.Caller{Subject: "old-holder", Email: "alice@example.com"})
	if err != nil || u != alice {
		t.Fatalf("old holder: got %d, %v", u, err)
	}

	src.answer = func(string) (github.UserID, error) { return 0, github.ErrUnlinked }

	u, err = id.User(ctx, tools.Caller{Subject: "new-holder", Email: "alice@example.com"})
	if !errors.Is(err, github.ErrUnlinked) {
		t.Errorf("new holder of the email: got %d, %v, want ErrUnlinked from the source", u, err)
	}
}

func TestExampleIdentityFile(t *testing.T) {
	t.Parallel()

	id, err := github.NewFileIdentity("../../examples/github-users.yaml")
	if err != nil {
		t.Fatal(err)
	}

	u, err := id.User(t.Context(), tools.Caller{Email: "alice@example.com"})
	if err != nil || u != 1234567 {
		t.Errorf("alice in the example: got %d, %v", u, err)
	}
}
