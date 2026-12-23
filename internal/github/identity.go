package github

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/zoekt-tools/zoekt-mcp-server/tools"
)

// ErrUnlinked means the source knows no GitHub account for the caller.
var ErrUnlinked = errors.New("no GitHub account for this caller")

// Identity maps a caller to their GitHub account.
type Identity interface {
	// User is called with a non-empty, lowercased, trimmed email, when
	// Cached wraps it.
	User(ctx context.Context, c tools.Caller) (UserID, error)
}

// FileIdentity is a YAML mapping of lowercase email to numeric GitHub user
// ID that an operator writes. It proves nothing about who owns an account.
// It reads the file on every lookup, so an edit applies once the cached
// lookups expire.
type FileIdentity struct{ path string }

// NewFileIdentity reads path once, so that a missing or invalid file stops
// the server at start.
func NewFileIdentity(path string) (*FileIdentity, error) {
	f := &FileIdentity{path: path}

	_, err := f.read()
	if err != nil {
		return nil, err
	}

	return f, nil
}

// User reads the identity file and returns the account mapped to the caller email.
func (f *FileIdentity) User(_ context.Context, c tools.Caller) (UserID, error) {
	users, err := f.read()
	if err != nil {
		return 0, err
	}

	u, ok := users[c.Email]
	if !ok {
		return 0, ErrUnlinked
	}

	return u, nil
}

var emailRE = regexp.MustCompile(`^[^@\s]+@[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

func (f *FileIdentity) read() (map[string]UserID, error) {
	b, err := os.ReadFile(f.path)
	if err != nil {
		return nil, fmt.Errorf("identity file: %w", err)
	}

	var users map[string]UserID

	err = yaml.Unmarshal(b, &users)
	if err != nil {
		return nil, fmt.Errorf("identity file %s: %w", f.path, err)
	}
	// Two callers sharing one GitHub account would each read what the other
	// may, and one of them is usually a typo for someone else.
	emails := make(map[UserID]string, len(users))
	for _, email := range slices.Sorted(maps.Keys(users)) {
		u := users[email]
		if !emailRE.MatchString(email) || strings.ToLower(email) != email {
			return nil, fmt.Errorf("identity file %s: %w: %q is not a lowercase email address", f.path, errBadIdentity, email)
		}

		if u <= 0 {
			return nil, fmt.Errorf("identity file %s: %w: %s: want a numeric GitHub user ID", f.path, errBadIdentity, email)
		}

		if other, ok := emails[u]; ok {
			return nil, fmt.Errorf(
				"identity file %s: %w: %s and %s have the same GitHub user ID %d",
				f.path,
				errBadIdentity,
				other,
				email,
				u,
			)
		}

		emails[u] = email
	}

	return users, nil
}

// CachedIdentity keeps each successful lookup for a TTL. A failed lookup is
// not kept, so a source that is down denies only callers it had not
// answered within the TTL. A lookup is kept under the subject and the email
// together, so a reused email never gets the previous holder's account from
// the cache, whichever of the two the source keys on.
type CachedIdentity struct {
	src Identity
	ttl time.Duration
	now func() time.Time

	mu    sync.Mutex
	users map[tools.Caller]cachedUser
	swept time.Time
}

type cachedUser struct {
	id      UserID
	expires time.Time
}

// Cached wraps an identity source with a cache of successful lookups.
func Cached(src Identity, ttl time.Duration) *CachedIdentity {
	return &CachedIdentity{src: src, ttl: ttl, now: time.Now, users: map[tools.Caller]cachedUser{}}
}

// User returns a cached account or reads the source after the cached lookup expires.
func (c *CachedIdentity) User(ctx context.Context, caller tools.Caller) (UserID, error) {
	caller.Email = strings.ToLower(strings.TrimSpace(caller.Email))
	if caller.Email == "" {
		return 0, ErrUnlinked
	}

	now := c.now()
	c.mu.Lock()
	if now.Sub(c.swept) >= c.ttl {
		maps.DeleteFunc(c.users, func(_ tools.Caller, entry cachedUser) bool { return !now.Before(entry.expires) })
		c.swept = now
	}

	hit, ok := c.users[caller]
	c.mu.Unlock()

	if ok && now.Before(hit.expires) {
		return hit.id, nil
	}

	u, err := c.src.User(ctx, caller)
	if err != nil {
		return 0, err
	}

	c.mu.Lock()
	c.users[caller] = cachedUser{id: u, expires: now.Add(c.ttl)}
	c.mu.Unlock()

	return u, nil
}
