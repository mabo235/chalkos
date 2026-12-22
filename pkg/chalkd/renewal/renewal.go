// Package renewal renews one or more certificates when they are due. chalkd uses it for the node
// certificate, and flavors for their own.
package renewal

import (
	"context"
	"log"
	"math/rand/v2"
	"sync"
	"time"
)

// These are the time between two checks and the first wait after a failure. The wait doubles up to
// maxRetry.
const (
	check      = time.Hour
	firstRetry = time.Minute
	maxRetry   = time.Hour
)

// Renewal renews one or more certificates when they are due. It checks about once an hour. If a
// renewal fails, the old certificates stay and the renewal is retried with backoff.
type Renewal struct {
	// What describes the renewed certificates in the log.
	What string
	// Due reports whether the renewal is due at now, and when the certificates expire. It is not an
	// error if there is nothing to renew yet.
	Due func(now time.Time) (due bool, expires time.Time, err error)
	// Renew makes the renewal. If it is nil, something else renews the certificates, and Run only
	// logs when that is due.
	Renew func(ctx context.Context, now time.Time) error
	// Timeout limits each attempt. Otherwise a peer that accepts the connection but never answers
	// would block the renewal forever.
	Timeout time.Duration

	mu      sync.Mutex
	problem string
	// force requests a renewal now, even if it is not due.
	force chan struct{}
}

// New returns a Renewal that checks about once an hour and gives each attempt one minute. The first
// retry comes after a minute, and later ones up to an hour apart.
func New(what string, due func(time.Time) (bool, time.Time, error), renew func(context.Context, time.Time) error) *Renewal {
	return &Renewal{
		What:    what,
		Due:     due,
		Renew:   renew,
		Timeout: time.Minute,
		force:   make(chan struct{}, 1),
	}
}

// Problem returns why the last renewal failed and when the certificates expire. It is "" if the
// last one did not fail.
func (r *Renewal) Problem() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.problem
}

func (r *Renewal) setProblem(problem string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.problem = problem
}

// Run renews when due until ctx ends. The first check comes soon after the start, so a node that
// was off when a renewal became due catches up quickly.
func (r *Renewal) Run(ctx context.Context) {
	wait := jitter(check / 10)
	retry := time.Duration(0)
	// forced is set until a forced renewal succeeds. All other attempts need a check that finds the
	// renewal due. After a failure, a preparation or a delivered certificate may have made the
	// renewal unnecessary, and renewing again would restart the services that use the certificates.
	forced := false
	// logged is set once a renewal without Renew has logged that it is due.
	logged := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		case <-r.force:
			forced = true
		}
		now := time.Now()
		due, expires, err := r.Due(now)
		switch {
		case err != nil:
		case !forced && !due:
			logged = false
		case r.Renew == nil:
			// Nothing on this node can renew. Log once that the renewal is due; Status says what to
			// do.
			if due && !logged {
				log.Printf("%s is due for renewal and expires %s; nothing on this node renews it", r.What, expires.UTC().Format(time.RFC3339))
			}
			logged = due
		default:
			attempt, cancel := context.WithTimeout(ctx, r.Timeout)
			err = r.Renew(attempt, now)
			cancel()
			if ctx.Err() != nil {
				return
			}
			if err == nil {
				log.Printf("%s renewed", r.What)
			}
		}
		if err != nil {
			retry = min(max(2*retry, firstRetry), maxRetry)
			problem := "renewal failing: " + err.Error()
			if !expires.IsZero() {
				problem += "; expires " + expires.UTC().Format(time.RFC3339)
			}
			r.setProblem(problem)
			// The jitter keeps nodes that lost their issuer at the same time from all asking again
			// at once.
			wait = retry - retry/10 + jitter(retry/5)
			log.Printf("%s: %s; trying again in %v", r.What, problem, wait.Round(time.Second))
			continue
		}
		retry, forced = 0, false
		r.setProblem("")
		// The next check comes after an hour, plus or minus a tenth.
		wait = check - check/10 + jitter(check/5)
	}
}

// jitter returns a random duration below d, so nodes that started together do not all check at the
// same time.
func jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	return rand.N(d)
}

// Force renews at once, even if the renewal is not due. Only test images use it, after each
// delivery of config.
func (r *Renewal) Force() {
	select {
	case r.force <- struct{}{}:
	default:
		// A forced renewal is already pending.
	}
}
