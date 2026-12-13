package github

import "time"

func SetClock(r *Refresher, now func() time.Time) { r.now = now }

func SetIdentityClock(c *CachedIdentity, now func() time.Time) { c.now = now }
