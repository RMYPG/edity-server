package access

import "time"

// WaitAtMost shortens how long the database may take to answer.
func (a *Access) WaitAtMost(d time.Duration) { a.timeout = d }

// ChangeLock is the lock every change waits for.
const ChangeLock = int64(changeLock)
