package index

import (
	"reflect"
	"testing"
	"time"
)

func TestScopeSubsetSharesGrantMap(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	parent := OnlyGrants(
		RepoGrant{Name: "github.com/example/a", CreatedAt: t0, RepoID: 1},
		RepoGrant{Name: "github.com/example/b", CreatedAt: t0, RepoID: 2},
	)
	sub := parent.Subset("github.com/example/a")
	if len(sub.sets) != 1 || len(parent.sets) != 1 {
		t.Fatalf("unexpected set counts: parent=%d sub=%d", len(parent.sets), len(sub.sets))
	}
	if reflect.ValueOf(sub.sets[0].grants).Pointer() != reflect.ValueOf(parent.sets[0].grants).Pointer() {
		t.Fatal("Subset copied the grants map instead of sharing it")
	}
}
