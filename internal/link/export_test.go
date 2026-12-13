package link

import "time"

func SetClock(l *Link, now func() time.Time) { l.now = now }

func SetMaxSessions(l *Link, n int) { l.limit = n }

var NewGCSStoreWithClient = newGCSStore
