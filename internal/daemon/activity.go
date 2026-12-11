package daemon

import (
	"net/http"
	"sync/atomic"
	"time"
)

// activity tracks in-flight requests and the timestamp of the most recent request activity so an
// idle-timeout daemon can shut down after a quiet period without aborting active calls.
type activity struct {
	epoch    time.Time
	inFlight atomic.Int64
	// last stores nanoseconds elapsed since epoch at the start or end of the most recent request.
	last atomic.Int64
}

// newActivity returns an activity tracker whose idle timer starts now.
func newActivity() *activity {
	return &activity{epoch: time.Now()}
}

// touch records request activity at the current instant.
func (a *activity) touch() {
	a.last.Store(int64(time.Since(a.epoch)))
}

// wrap returns an HTTP middleware that counts requests in flight and updates the last-activity timestamp.
func (a *activity) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.inFlight.Add(1)
		a.touch()
		defer func() {
			a.touch()
			a.inFlight.Add(-1)
		}()
		next.ServeHTTP(w, r)
	})
}

// idleFor returns the duration since the last request completed, or 0 while any request is in flight.
func (a *activity) idleFor() time.Duration {
	if a.inFlight.Load() > 0 {
		return 0
	}
	elapsed := time.Since(a.epoch) - time.Duration(a.last.Load())
	if elapsed < 0 {
		return 0
	}
	return elapsed
}
