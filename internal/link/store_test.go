package link_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/zoekt-tools/zoekt-mcp-server/internal/github"
	"github.com/zoekt-tools/zoekt-mcp-server/internal/link"
)

const issuer = "https://idp.example.com"

func binding(subject string, id github.UserID) link.Binding {
	return link.Binding{
		Issuer: issuer, Subject: subject, GitHubID: id, Login: fmt.Sprintf("user%d", id),
		Email: subject + "@example.com", Linked: time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC),
	}
}

func lookup(t *testing.T, s link.Store, subject string) (link.Binding, bool) {
	t.Helper()

	b, ok, err := s.Lookup(t.Context(), issuer, subject)
	if err != nil {
		t.Fatal(err)
	}

	return b, ok
}

// testStore holds every Store to the contract that Store documents. s must
// be empty.
func testStore(t *testing.T, s link.Store) {
	t.Helper()

	ctx := t.Context()
	if _, ok := lookup(t, s, "alice"); ok {
		t.Error("an empty store found alice")
	}

	err := s.Bind(ctx, binding("alice", 101))
	if err != nil {
		t.Fatal(err)
	}

	if b, ok := lookup(t, s, "alice"); !ok || b != binding("alice", 101) {
		t.Errorf("alice = %+v, %v", b, ok)
	}

	if _, ok, _ := s.Lookup(ctx, "https://other.example.com", "alice"); ok {
		t.Error("alice at another issuer was found")
	}

	err = s.Bind(ctx, binding("alice", 0))
	if err == nil {
		t.Error("replacing a binding with an invalid GitHub ID succeeded")
	}

	if b, ok := lookup(t, s, "alice"); !ok || b.GitHubID != 101 {
		t.Errorf("after an invalid binding, alice = %+v, %v, want 101", b, ok)
	}

	err = s.Bind(ctx, binding("mallory", 101))
	if !errors.Is(err, link.ErrTaken) {
		t.Errorf("mallory binding alice's GitHub ID: got %v, want ErrTaken", err)
	}

	if _, ok := lookup(t, s, "mallory"); ok {
		t.Error("a refused binding was stored")
	}

	if b, ok := lookup(t, s, "alice"); !ok || b.GitHubID != 101 {
		t.Errorf("after a refused binding, alice = %+v, %v, want 101", b, ok)
	}

	err = s.Bind(ctx, binding("alice", 102))
	if err != nil {
		t.Fatalf("alice re-linking to another account: %v", err)
	}

	if b, _ := lookup(t, s, "alice"); b.GitHubID != 102 {
		t.Errorf("after re-linking, alice = %d, want 102", b.GitHubID)
	}

	err = s.Bind(ctx, binding("bob", 101))
	if err != nil {
		t.Errorf("bob taking the account alice released: %v", err)
	}
}

// testConcurrentBinds binds 20 callers at once, spread over stores that
// share one place, and wants every binding kept.
func testConcurrentBinds(t *testing.T, stores ...link.Store) {
	t.Helper()

	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			err := stores[i%len(stores)].Bind(t.Context(), binding(fmt.Sprint("user", i), github.UserID(1000+i)))
			if err != nil {
				t.Error(err)
			}
		})
	}

	wg.Wait()

	for i := range 20 {
		if b, ok := lookup(t, stores[0], fmt.Sprint("user", i)); !ok || b.GitHubID != github.UserID(1000+i) {
			t.Errorf("user%d = %+v, %v", i, b, ok)
		}
	}
}

func TestFileStore(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "github-links.json")

	s, err := link.NewFileStore(path)
	if err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("a new store: %v, %v, want the file created with mode 0600", info, err)
	}

	testStore(t, s)

	reopened, err := link.NewFileStore(path)
	if err != nil {
		t.Fatal(err)
	}

	for subject, want := range map[string]github.UserID{"alice": 102, "bob": 101} {
		if b, ok := lookup(t, reopened, subject); !ok || b.GitHubID != want {
			t.Errorf("after reopening, %s = %+v, %v, want %d", subject, b, ok, want)
		}
	}

	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(entries) != 1 {
		t.Errorf("the store's directory holds %v, %v, want only the store", entries, err)
	}

	info, err = os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("after writes: %v, %v, want mode 0600", info, err)
	}

	err = os.Remove(path)
	if err != nil {
		t.Fatal(err)
	}

	_, _, err = s.Lookup(t.Context(), issuer, "alice")
	if err == nil {
		t.Error("a store whose file vanished answered a lookup, want an error rather than unlinked")
	}
}

func TestFileStoreConcurrentBinds(t *testing.T) {
	t.Parallel()

	s, err := link.NewFileStore(filepath.Join(t.TempDir(), "github-links.json"))
	if err != nil {
		t.Fatal(err)
	}

	testConcurrentBinds(t, s)
}

func TestFileStoreRejectsABadFile(t *testing.T) {
	t.Parallel()

	row := func(subject string, id int) string {
		return fmt.Sprintf(
			`{"issuer":%q,"subject":%q,"githubID":%d,"login":"x","email":"x@example.com","linked":"2026-11-28T09:00:00Z"}`,
			issuer,
			subject,
			id,
		)
	}
	for name, body := range map[string]string{
		"not JSON":          "alice: 101\n",
		"two documents":     `{"bindings":[]} {"bindings":[]}`,
		"trailing garbage":  `{"bindings":[]} trailing`,
		"unknown field":     `{"bindings":[],"tokens":[]}`,
		"no subject":        `{"bindings":[` + row("", 101) + `]}`,
		"zero ID":           `{"bindings":[` + row("alice", 0) + `]}`,
		"one key twice":     `{"bindings":[` + row("alice", 101) + `,` + row("alice", 102) + `]}`,
		"one ID, two users": `{"bindings":[` + row("alice", 101) + `,` + row("mallory", 101) + `]}`,
	} {
		path := filepath.Join(t.TempDir(), "github-links.json")

		err := os.WriteFile(path, []byte(body), 0o600)
		if err != nil {
			t.Fatal(err)
		}

		_, err = link.NewFileStore(path)
		if err == nil {
			t.Errorf("%s: NewFileStore accepted %s", name, body)
		}
	}

	_, err := link.NewFileStore(filepath.Join(t.TempDir(), "missing", "github-links.json"))
	if err == nil {
		t.Error("a store in a missing directory: NewFileStore succeeded")
	}
}
