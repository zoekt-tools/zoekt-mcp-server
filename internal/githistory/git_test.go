package githistory

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestGitCommandBounds(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	git := filepath.Join(dir, "test-git")
	store := &Store{root: root, git: git, slots: make(chan struct{}, 1)}
	repo := &Repository{store: store, dir: dir}

	if err := os.WriteFile(git, []byte("#!/bin/sh\nprintf '123456789'\n"), 0o700); err != nil { // #nosec G306 -- Private test executable.
		t.Fatal(err)
	}
	out, err := repo.run(t.Context(), 4)
	if !errors.Is(err, ErrTooLarge) || string(out) != "1234" {
		t.Fatalf("bounded command = %q, %v", out, err)
	}

	if err := os.WriteFile(git, []byte("#!/bin/sh\nexec /bin/sleep 30\n"), 0o700); err != nil { // #nosec G306 -- Private test executable.
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = repo.run(ctx, 4)
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 2*time.Second {
		t.Fatalf("canceled command: %v in %s", err, time.Since(start))
	}
}
