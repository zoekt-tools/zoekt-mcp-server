package e2e_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSyncTracksDefaultBranch(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	source := filepath.Join(root, "source", "org", "repo")

	err := os.MkdirAll(source, 0o700)
	if err != nil {
		t.Fatal(err)
	}

	env := append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	runGit := func(dir string, args ...string) string {
		t.Helper()
		//nolint:gosec // Runs Git with arguments from this test in a temporary repository.
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir, cmd.Env = dir, env

		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}

		return strings.TrimSpace(string(out))
	}
	runGit(source, "init", "-b", "main")
	runGit(source, "-c", "user.name=fixture", "-c", "user.email=fixture@example.com",
		"commit", "--allow-empty", "-m", "initial")

	repos := filepath.Join(root, "repos.txt")

	err = os.WriteFile(repos, []byte("github.com/org/repo\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	script, err := filepath.Abs("../../scripts/zoekt.sh")
	if err != nil {
		t.Fatal(err)
	}

	syncRepos := func() {
		t.Helper()
		//nolint:gosec // Runs the repository script with a temporary fixture.
		cmd := exec.CommandContext(t.Context(), "bash", script, "sync", repos)

		cmd.Env = append(slices.Clone(env),
			"ZOEKT_DATA_DIR="+filepath.Join(root, "data"),
			"CLONE_URL="+filepath.Join(root, "source", "{owner}", "{name}"))

		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("sync: %v\n%s", err, out)
		}
	}
	mirror := filepath.Join(root, "data", "repos", "github.com", "org", "repo.git")

	syncRepos()

	if got := runGit(mirror, "symbolic-ref", "--short", "HEAD"); got != "main" {
		t.Fatalf("initial HEAD = %s, want main", got)
	}

	runGit(source, "checkout", "-b", "trunk")
	runGit(source, "-c", "user.name=fixture", "-c", "user.email=fixture@example.com",
		"commit", "--allow-empty", "-m", "new default branch")

	for _, removeOld := range []bool{false, true} {
		if removeOld {
			runGit(source, "branch", "-D", "main")
		}

		syncRepos()

		if got := runGit(mirror, "symbolic-ref", "--short", "HEAD"); got != "trunk" {
			t.Errorf("HEAD = %s, want trunk", got)
		}

		if got := runGit(mirror, "config", "--get", "zoekt.default-branch"); got != "trunk" {
			t.Errorf("recorded default branch = %s, want trunk", got)
		}

		if got, want := runGit(mirror, "rev-parse", "HEAD"), runGit(source, "rev-parse", "HEAD"); got != want {
			t.Errorf("indexed HEAD = %s, want %s", got, want)
		}
	}
}
