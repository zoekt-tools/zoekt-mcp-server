package authn

import (
	"context"
	"crypto/sha256"
	"maps"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

// verifyTimeout bounds one shared lookup, which outlives the request that
// started it because other requests wait on it.
const verifyTimeout = 10 * time.Second

// cache exists because Google's tokeninfo endpoint may throttle requests.
type cache struct {
	next  verifier
	ttl   time.Duration
	group singleflight.Group

	mu      sync.Mutex
	entries map[[sha256.Size]byte]entry
	swept   time.Time
}

type entry struct {
	id    identity
	until time.Time
}

func newCache(next verifier, ttl time.Duration) *cache {
	return &cache{next: next, ttl: ttl, entries: make(map[[sha256.Size]byte]entry)}
}

func (c *cache) verify(ctx context.Context, token string) (identity, error) {
	key := sha256.Sum256([]byte(token))
	if id, ok := c.get(key, time.Now()); ok {
		return id, nil
	}
	v, err, _ := c.group.Do(string(key[:]), func() (any, error) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), verifyTimeout)
		defer cancel()
		id, err := c.next.verify(ctx, token)
		if err == nil {
			c.put(key, id, time.Now())
		}
		return id, err
	})
	id, _ := v.(identity)
	return id, err
}

func (c *cache) get(key [sha256.Size]byte, now time.Time) (identity, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	return e.id, ok && now.Before(e.until)
}

// put drops expired entries at most once per ttl, which bounds the map to
// the tokens verified in about the last two ttls.
func (c *cache) put(key [sha256.Size]byte, id identity, now time.Time) {
	until := now.Add(c.ttl)
	if id.expires.Before(until) {
		until = id.expires
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if now.Sub(c.swept) >= c.ttl {
		maps.DeleteFunc(c.entries, func(_ [sha256.Size]byte, e entry) bool { return !now.Before(e.until) })
		c.swept = now
	}
	c.entries[key] = entry{id: id, until: until}
}
