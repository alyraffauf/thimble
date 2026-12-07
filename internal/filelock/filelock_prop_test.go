//go:build darwin || dragonfly || freebsd || illumos || linux || netbsd || openbsd

package filelock

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pgregory.net/rapid"
)

type fileLockSM struct {
	root          string
	paths         []string
	held          map[string]func()
	staleReleases []func()
	created       map[string]bool
}

func newFileLockSM(root string) *fileLockSM {
	return &fileLockSM{
		root:    root,
		paths:   []string{"lock-a", "lock-b", "lock-c"},
		held:    make(map[string]func()),
		created: make(map[string]bool),
	}
}

func (sm *fileLockSM) cleanup() {
	for k, rel := range sm.held {
		rel()
		delete(sm.held, k)
	}
}

func (sm *fileLockSM) TryAcquire(t *rapid.T) {
	name := rapid.SampledFrom(sm.paths).Draw(t, "lock")
	mode := rapid.SampledFrom([]os.FileMode{0o600, 0o640, 0o644}).Draw(t, "mode")
	full := filepath.Join(sm.root, name)

	rel, err := TryAcquire(full, mode)
	if _, isHeld := sm.held[name]; isHeld {
		if !errors.Is(err, ErrLocked) {
			t.Fatalf("TryAcquire(%q) while held: err = %v, want ErrLocked", name, err)
		}
		if rel != nil {
			t.Fatalf("TryAcquire(%q) returned non-nil release on error", name)
		}
		return
	}
	if err != nil {
		t.Fatalf("TryAcquire(%q) while free failed: %v", name, err)
	}
	if rel == nil {
		t.Fatalf("TryAcquire(%q) returned nil release on success", name)
	}
	sm.held[name] = rel
	sm.created[name] = true
}

func (sm *fileLockSM) AcquireFree(t *rapid.T) {
	name := rapid.SampledFrom(sm.paths).Draw(t, "lock")
	if _, isHeld := sm.held[name]; isHeld {
		t.Skip("lock already held")
	}
	mode := rapid.SampledFrom([]os.FileMode{0o600, 0o644}).Draw(t, "mode")
	full := filepath.Join(sm.root, name)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	rel, err := Acquire(ctx, full, mode)
	if err != nil {
		t.Fatalf("Acquire(%q) on free lock failed: %v", name, err)
	}
	sm.held[name] = rel
	sm.created[name] = true
}

func (sm *fileLockSM) AcquirePreCanceled(t *rapid.T) {
	name := rapid.SampledFrom(sm.paths).Draw(t, "lock")
	full := filepath.Join(sm.root, name)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	rel, err := Acquire(ctx, full, 0o600)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Acquire with canceled ctx err = %v, want context.Canceled", err)
	}
	if rel != nil {
		t.Fatalf("Acquire with canceled ctx returned non-nil release")
	}
	// Pre-canceled context must NOT create the lock file if it did not exist.
	if !sm.created[name] {
		if _, statErr := os.Stat(full); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("pre-canceled Acquire created lock file %q (statErr=%v)", name, statErr)
		}
	}
}

func (sm *fileLockSM) AcquireTimeoutWhileHeld(t *rapid.T) {
	if len(sm.held) == 0 {
		t.Skip("no held locks")
	}
	name := rapid.SampledFrom(sm.paths).Filter(func(k string) bool {
		_, ok := sm.held[k]
		return ok
	}).Draw(t, "held_lock")

	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	rel, err := Acquire(ctx, filepath.Join(sm.root, name), 0o600)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Acquire(%q) while held with short deadline: err = %v, want DeadlineExceeded", name, err)
	}
	if rel != nil {
		t.Fatalf("Acquire returned non-nil release on timeout")
	}
}

func (sm *fileLockSM) Release(t *rapid.T) {
	if len(sm.held) == 0 {
		t.Skip("no held locks")
	}
	name := rapid.SampledFrom(sm.paths).Filter(func(k string) bool {
		_, ok := sm.held[k]
		return ok
	}).Draw(t, "held_lock")

	rel := sm.held[name]
	rel()
	delete(sm.held, name)
	sm.staleReleases = append(sm.staleReleases, rel)
}

func (sm *fileLockSM) DoubleReleaseStale(t *rapid.T) {
	if len(sm.staleReleases) == 0 {
		t.Skip("no stale release functions yet")
	}
	idx := rapid.IntRange(0, len(sm.staleReleases)-1).Draw(t, "stale_idx")
	// Must be idempotent and must not disturb any currently held lock on the same path.
	sm.staleReleases[idx]()
}

func (sm *fileLockSM) EmptyPathRejected(t *rapid.T) {
	if _, err := TryAcquire("", 0o600); err == nil {
		t.Fatalf("TryAcquire(\"\") unexpectedly succeeded")
	}
	if _, err := Acquire(context.Background(), "", 0o600); err == nil {
		t.Fatalf("Acquire(\"\") unexpectedly succeeded")
	}
}

func (sm *fileLockSM) Check(t *rapid.T) {
	// Every held lock must currently reject TryAcquire with ErrLocked.
	for name := range sm.held {
		rel, err := TryAcquire(filepath.Join(sm.root, name), 0o600)
		if !errors.Is(err, ErrLocked) {
			if rel != nil {
				rel()
			}
			t.Fatalf("Check: held lock %q was not exclusive (err=%v)", name, err)
		}
	}
}

func TestPropFileLock_StateMachine(t *testing.T) {
	t.Parallel()
	baseDir := t.TempDir()
	rapid.Check(t, func(rt *rapid.T) {
		dir, err := os.MkdirTemp(baseDir, "sm-*")
		if err != nil {
			rt.Fatalf("MkdirTemp: %v", err)
		}
		defer func() { _ = os.RemoveAll(dir) }()
		sm := newFileLockSM(dir)
		defer sm.cleanup()
		rt.Repeat(rapid.StateMachineActions(sm))
	})
}

func TestPropFileLock_ConcurrentMutualExclusion(t *testing.T) {
	t.Parallel()
	baseDir := t.TempDir()
	rapid.Check(t, func(rt *rapid.T) {
		workers := rapid.IntRange(2, 4).Draw(rt, "workers")
		rounds := rapid.IntRange(1, 2).Draw(rt, "rounds")
		dir, err := os.MkdirTemp(baseDir, "mutex-*")
		if err != nil {
			rt.Fatalf("MkdirTemp: %v", err)
		}
		defer func() { _ = os.RemoveAll(dir) }()
		lockPath := filepath.Join(dir, "shared.lock")

		var active atomic.Int32
		var nonAtomicCounter int // Intentionally non-atomic so -race catches any exclusion violation.
		var overlapDetected atomic.Bool
		errCh := make(chan error, workers)

		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for r := 0; r < rounds; r++ {
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					rel, err := Acquire(ctx, lockPath, 0o600)
					cancel()
					if err != nil {
						errCh <- err
						return
					}
					if active.Add(1) != 1 {
						overlapDetected.Store(true)
					}
					nonAtomicCounter++
					runtime.Gosched()
					active.Add(-1)
					rel()
				}
			}()
		}
		wg.Wait()
		close(errCh)

		for err := range errCh {
			rt.Fatalf("concurrent Acquire failed: %v", err)
		}
		if overlapDetected.Load() {
			rt.Fatalf("mutual exclusion violated: two goroutines inside critical section simultaneously")
		}
		if nonAtomicCounter != workers*rounds {
			rt.Fatalf("counter = %d, want %d", nonAtomicCounter, workers*rounds)
		}

		// Lock must be completely free after all workers exit.
		rel, err := TryAcquire(lockPath, 0o600)
		if err != nil {
			rt.Fatalf("lock still held after all workers released: %v", err)
		}
		rel()
	})
}

func TestPropFileLock_ContentionAndCancellation(t *testing.T) {
	t.Parallel()
	baseDir := t.TempDir()
	rapid.Check(t, func(rt *rapid.T) {
		numCancel := rapid.IntRange(1, 3).Draw(rt, "num_cancel")
		numWait := rapid.IntRange(1, 2).Draw(rt, "num_wait")
		dir, err := os.MkdirTemp(baseDir, "contend-*")
		if err != nil {
			rt.Fatalf("MkdirTemp: %v", err)
		}
		defer func() { _ = os.RemoveAll(dir) }()
		lockPath := filepath.Join(dir, "contend.lock")

		// Hold the lock initially.
		holderRel, err := TryAcquire(lockPath, 0o600)
		if err != nil {
			rt.Fatalf("initial TryAcquire: %v", err)
		}

		cancelCtx, cancelAll := context.WithCancel(context.Background())
		canceledErrs := make(chan error, numCancel)
		var cancelWG sync.WaitGroup
		for i := 0; i < numCancel; i++ {
			cancelWG.Add(1)
			go func() {
				defer cancelWG.Done()
				rel, err := Acquire(cancelCtx, lockPath, 0o600)
				if rel != nil {
					rel()
				}
				canceledErrs <- err
			}()
		}

		var waitersSucceeded atomic.Int32
		waiterErrs := make(chan error, numWait)
		var waitWG sync.WaitGroup
		for i := 0; i < numWait; i++ {
			waitWG.Add(1)
			go func() {
				defer waitWG.Done()
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				rel, err := Acquire(ctx, lockPath, 0o600)
				if err != nil {
					waiterErrs <- err
					return
				}
				waitersSucceeded.Add(1)
				rel()
			}()
		}

		// Cancel the cancelable waiters while lock is still held.
		cancelAll()
		cancelWG.Wait()
		close(canceledErrs)
		for err := range canceledErrs {
			if !errors.Is(err, context.Canceled) {
				rt.Fatalf("canceled waiter err = %v, want context.Canceled", err)
			}
		}

		// Release the lock; all remaining waiters must now succeed promptly.
		holderRel()
		waitWG.Wait()
		close(waiterErrs)
		for err := range waiterErrs {
			rt.Fatalf("non-canceled waiter failed: %v", err)
		}
		if got := int(waitersSucceeded.Load()); got != numWait {
			rt.Fatalf("waitersSucceeded = %d, want %d", got, numWait)
		}
	})
}
