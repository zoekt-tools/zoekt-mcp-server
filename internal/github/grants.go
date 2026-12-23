// Package github answers which indexed repositories a GitHub account can
// read. A Refresher reads GitHub on a timer and keeps the answer as an
// immutable Grants snapshot, so that a tool call never waits for GitHub.
package github

import (
	"time"

	"github.com/zoekt-tools/zoekt-mcp-server/tools"
)

// UserID is GitHub's numeric user ID. Logins change, and a freed login can
// be taken by someone else, so nothing here keys on a login.
type UserID int64

// Grants is a snapshot of who can read which indexed repositories. Each org
// has its own age, because one org can fail to refresh while another
// succeeds.
type Grants struct {
	maxStale time.Duration
	orgs     map[string]orgGrants
}

type orgGrants struct {
	// started is when the refresh that built this began. Age counts from
	// here, not from the end.
	started time.Time
	// all is every indexed repository of the org that GitHub lists.
	all tools.Scope
	// everyMember is true only when this refresh read the org's base
	// permission as exactly read, write or admin.
	everyMember bool
	members     map[UserID]bool
	// byUser holds each user's repositories when everyMember is false.
	byUser map[UserID]tools.Scope
}

// Grant is what Grants hold for one user at one time.
type Grant struct {
	Scope tools.Scope
	// Fresh counts the orgs whose snapshot is younger than maxStale. Zero
	// means the server cannot tell what anyone may read.
	Fresh int
	// Age is the age of the oldest fresh snapshot.
	Age time.Duration
}

// Access is the union over fresh orgs. An org whose snapshot started
// maxStale or more before now contributes nothing.
func (g *Grants) Access(u UserID, now time.Time) Grant {
	var (
		out    Grant
		scopes []tools.Scope
	)

	for _, og := range g.orgs {
		age := now.Sub(og.started)
		if age >= g.maxStale {
			continue
		}

		out.Fresh++
		out.Age = max(out.Age, age)

		switch {
		case og.everyMember && og.members[u]:
			scopes = append(scopes, og.all)
		case !og.everyMember:
			if s, ok := og.byUser[u]; ok {
				scopes = append(scopes, s)
			}
		}
	}

	out.Scope = tools.Union(scopes...)

	return out
}
