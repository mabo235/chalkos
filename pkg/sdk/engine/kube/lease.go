package kube

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/chalkos-dev/chalkos/pkg/sdk/engine"
)

// DefaultLeaseDuration is used when Lease.Duration is zero.
const DefaultLeaseDuration = time.Minute

// LeaseName returns the name of the Lease for the cluster's runs. It is in the namespace of the
// Cluster.
func LeaseName(cluster string) string { return "chalkos-cluster-" + cluster }

// ErrLost means that the Lease is no longer held. Check returns it once the Lease has lapsed or was
// released. It is also the cause that ends Keep's context, when a renewal finds another holder or
// no Lease, or keeps failing until the Lease has lapsed.
var ErrLost = errors.New("the cluster's Lease is not held")

// HeldError is returned by Acquire while another executor holds the Lease.
type HeldError struct {
	Lease, Holder string
	// Renewed is when the holder last renewed the Lease. It is zero if Acquire lost a race for it.
	Renewed time.Time
}

func (e *HeldError) Error() string {
	if e.Renewed.IsZero() {
		return fmt.Sprintf("the Lease %s is held by %s", e.Lease, e.Holder)
	}
	return fmt.Sprintf("the Lease %s is held by %s, renewed at %s", e.Lease, e.Holder, e.Renewed.UTC().Format(time.RFC3339))
}

// Lease is an engine.Lease for a cluster's Lease in Kubernetes. The executor acquires it before a
// run, renews it during the run and releases it afterwards. Check uses the wall clock and counts
// from when the last successful renewal was sent. An executor that was suspended therefore finds
// its Lease lapsed when it wakes.
//
// Another executor takes the Lease over once the holder's RenewTime plus its duration is in the
// past by its own clock. The executors' clocks must therefore be in sync, for example with NTP. An
// executor whose clock runs ahead takes the Lease too early. The nodes stay safe even then, because
// their fences refuse the older executor's token once the newer one has taken its own.
type Lease struct {
	Client client.Client
	Key    client.ObjectKey
	// Holder is the name of the run's executor: controller/<pod> or chalkctl/<user>@<host>. The
	// Lease's holder identity adds the process ID and a random suffix, so that two processes with
	// the same name cannot both hold it.
	Holder string
	// Duration is how long the Lease is valid after a renewal. Zero stands for
	// DefaultLeaseDuration. The Lease stores whole seconds, rounded up.
	Duration time.Duration

	identityOnce sync.Once
	identity     string

	mu      sync.Mutex
	expires time.Time
	// epoch increases with each acquisition and release. A renewal that began before one of them
	// must not change expires.
	epoch uint64
}

var _ engine.Lease = (*Lease)(nil)

// seconds returns the Lease's duration in whole seconds, rounded up.
func (l *Lease) seconds() time.Duration {
	return (cmp.Or(l.Duration, DefaultLeaseDuration) + time.Second - 1).Truncate(time.Second)
}

// holderIdentity returns the holder identity in the Lease: Holder with the process ID and a random
// suffix.
func (l *Lease) holderIdentity() string {
	l.identityOnce.Do(func() { l.identity = fmt.Sprintf("%s#%d-%s", l.Holder, os.Getpid(), rand.Text()[:8]) })
	return l.identity
}

// now returns the wall clock time without the monotonic reading.
func now() time.Time { return time.Now().Round(0) }

// Acquire takes the Lease. It creates it, renews it if this Lease already holds it, or takes it
// over if nobody holds it or its holder let it lapse. If another executor holds it or wins a race
// for it, the error is a *HeldError.
func (l *Lease) Acquire(ctx context.Context) error {
	at, id := now(), l.holderIdentity()
	var lease coordinationv1.Lease
	switch err := l.Client.Get(ctx, l.Key, &lease); {
	case apierrors.IsNotFound(err):
		lease = coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: l.Key.Name, Namespace: l.Key.Namespace}}
		l.hold(&lease, at, true)
		if err := l.Client.Create(ctx, &lease); apierrors.IsAlreadyExists(err) {
			return &HeldError{Lease: l.Key.Name, Holder: "another executor"}
		} else if err != nil {
			return fmt.Errorf("create the Lease %s: %w", l.Key, err)
		}
	case err != nil:
		return fmt.Errorf("read the Lease %s: %w", l.Key, err)
	default:
		holder := value(lease.Spec.HolderIdentity)
		if holder != "" && holder != id && !lapsed(&lease, at) {
			return &HeldError{Lease: l.Key.Name, Holder: holder, Renewed: renewed(&lease)}
		}
		l.hold(&lease, at, holder != id)
		if err := l.Client.Update(ctx, &lease); apierrors.IsConflict(err) {
			return &HeldError{Lease: l.Key.Name, Holder: "another executor"}
		} else if err != nil {
			return fmt.Errorf("take the Lease %s: %w", l.Key, err)
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.epoch++
	l.expires = at.Add(l.seconds())
	return nil
}

// Renew renews the Lease. It fails with ErrLost if another executor holds the Lease or if it was
// deleted. If Release was called during the renewal, the Lease stays released.
func (l *Lease) Renew(ctx context.Context) error {
	at, epoch := now(), l.currentEpoch()
	var lease coordinationv1.Lease
	if err := l.Client.Get(ctx, l.Key, &lease); apierrors.IsNotFound(err) {
		l.extend(epoch, time.Time{})
		return fmt.Errorf("%w: the Lease %s is gone", ErrLost, l.Key)
	} else if err != nil {
		return fmt.Errorf("read the Lease %s: %w", l.Key, err)
	}
	if holder := value(lease.Spec.HolderIdentity); holder != l.holderIdentity() {
		l.extend(epoch, time.Time{})
		return fmt.Errorf("%w: %s holds the Lease %s", ErrLost, cmp.Or(holder, "nobody"), l.Key.Name)
	}
	l.hold(&lease, at, false)
	if err := l.Client.Update(ctx, &lease); err != nil {
		return fmt.Errorf("renew the Lease %s: %w", l.Key, err)
	}
	l.extend(epoch, at.Add(l.seconds()))
	return nil
}

// Release frees the Lease, so that the next executor does not have to wait for it to lapse. It
// still writes after ctx has ended, for up to a third of the Lease's duration.
func (l *Lease) Release(ctx context.Context) error {
	l.mu.Lock()
	l.epoch++
	l.expires = time.Time{}
	l.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), l.seconds()/3)
	defer cancel()
	var lease coordinationv1.Lease
	if err := l.Client.Get(ctx, l.Key, &lease); err != nil {
		return client.IgnoreNotFound(err)
	}
	if value(lease.Spec.HolderIdentity) != l.holderIdentity() {
		return nil
	}
	lease.Spec.HolderIdentity = nil
	return l.Client.Update(ctx, &lease)
}

// Check returns ErrLost if the Lease has lapsed at the wall clock time at, or is not held.
func (l *Lease) Check(at time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if at.Round(0).Before(l.expires) {
		return nil
	}
	if l.expires.IsZero() {
		return fmt.Errorf("%w: %s holds no Lease %s", ErrLost, l.Holder, l.Key.Name)
	}
	return fmt.Errorf("%w: the Lease %s lapsed at %s", ErrLost, l.Key.Name, l.expires.UTC().Format(time.RFC3339))
}

// Keep renews the Lease every third of its duration until stop is called or ctx ends. Each renewal
// may also take up to a third of the duration. The returned context ends with a cause that wraps
// ErrLost if a renewal finds another holder or no Lease, or fails after the Lease has lapsed. stop
// is the returned function, and it waits until the renewals have ended.
func (l *Lease) Keep(ctx context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(l.seconds() / 3)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			switch err := l.renewWithin(ctx, l.seconds()/3); {
			case errors.Is(err, ErrLost):
				cancel(err)
				return
			case err != nil && l.Check(now()) != nil:
				cancel(fmt.Errorf("%w: %w", ErrLost, err))
				return
			}
		}
	}()
	return ctx, func() { cancel(nil); <-done }
}

func (l *Lease) renewWithin(ctx context.Context, d time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	return l.Renew(ctx)
}

// hold writes the holder identity, the duration and the renewal time at into lease. take says that
// this is an acquisition.
func (l *Lease) hold(lease *coordinationv1.Lease, at time.Time, take bool) {
	t := metav1.NewMicroTime(at)
	lease.Spec.HolderIdentity = new(l.holderIdentity())
	lease.Spec.LeaseDurationSeconds = new(int32(l.seconds() / time.Second))
	lease.Spec.RenewTime = &t
	if take {
		lease.Spec.AcquireTime = &t
		// Count a transition only for a Lease that already existed. A new one had no holder before.
		if lease.ResourceVersion != "" {
			lease.Spec.LeaseTransitions = new(value(lease.Spec.LeaseTransitions) + 1)
		}
	}
}

func (l *Lease) currentEpoch() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.epoch
}

// extend sets the Lease's end to t, unless the Lease was acquired or released since epoch.
func (l *Lease) extend(epoch uint64, t time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.epoch == epoch {
		l.expires = t
	}
}

// renewed returns when the Lease was last renewed, or zero if it never was.
func renewed(lease *coordinationv1.Lease) time.Time {
	if lease.Spec.RenewTime == nil {
		return time.Time{}
	}
	return lease.Spec.RenewTime.Time
}

// lapsed reports whether the Lease has lapsed at the time at.
func lapsed(lease *coordinationv1.Lease, at time.Time) bool {
	d := time.Duration(value(lease.Spec.LeaseDurationSeconds)) * time.Second
	return !renewed(lease).Add(d).After(at)
}

// value returns what p points to, or the zero value if p is nil.
func value[T any](p *T) T {
	if p == nil {
		var zero T
		return zero
	}
	return *p
}
