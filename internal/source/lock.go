package source

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const lockPollInterval = 50 * time.Millisecond

// lockPath places the advisory lock beside the checkout in sources/, outside
// the repo working tree so git clean -fdx never removes it and sandboxed runs
// never gain write access to it. The "@" prefix is forbidden in source names
// (naming.Component), so a lock file can never collide with another checkout.
func lockPath(root string) string {
	clean := filepath.Clean(root)
	return filepath.Join(filepath.Dir(clean), "@"+filepath.Base(clean)+".lock")
}

// Lock holds an open advisory flock descriptor so a caller can downgrade an
// exclusive sync lock to a shared read lock on the same open file description.
type Lock struct {
	f *os.File
}

// DowngradeToRead converts an exclusive lock to a shared read lock on the same
// open file description, respecting ctx cancellation if another writer races
// the Linux non-atomic downgrade.
func (l *Lock) DowngradeToRead(ctx context.Context) error {
	if l == nil || l.f == nil {
		return errors.New("source: lock: nil lock")
	}
	if err := flockWithContext(ctx, l.f, syscall.LOCK_SH); err != nil {
		return fmt.Errorf("source: downgrade flock: %w", err)
	}
	return nil
}

// Release releases the flock by closing its open file description.
func (l *Lock) Release() {
	if l == nil || l.f == nil {
		return
	}
	_ = l.f.Close()
	l.f = nil
}

// LockSync takes an exclusive advisory flock for root so a sync never races
// another sync or an in-flight run. Each OpenFile produces a distinct open file
// description, so flock serializes both goroutines in one process and separate
// CLI processes while remaining cancellable via ctx.
func LockSync(ctx context.Context, root string) (func(), error) {
	l, err := LockSyncHandle(ctx, root)
	if err != nil {
		return nil, err
	}
	return l.Release, nil
}

// LockSyncHandle acquires an exclusive advisory flock and returns the Lock
// handle so callers can downgrade it to LOCK_SH before reading the checkout.
func LockSyncHandle(ctx context.Context, root string) (*Lock, error) {
	return acquireLockHandle(ctx, root, syscall.LOCK_EX)
}

// LockRead takes a shared advisory flock for root so concurrent runs share one
// checkout while blocking any sync until all readers finish.
func LockRead(ctx context.Context, root string) (func(), error) {
	l, err := acquireLockHandle(ctx, root, syscall.LOCK_SH)
	if err != nil {
		return nil, err
	}
	return l.Release, nil
}

func acquireLockHandle(ctx context.Context, root string, mode int) (*Lock, error) {
	if root == "" {
		return nil, errors.New("source: lock: empty checkout root")
	}
	path := lockPath(root)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("source: lock dir: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("source: open lock: %w", err)
	}
	if err := flockWithContext(ctx, f, mode); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &Lock{f: f}, nil
}

func flockWithContext(ctx context.Context, f *os.File, mode int) error {
	for {
		err := syscall.Flock(int(f.Fd()), mode|syscall.LOCK_NB)
		if err == nil {
			return nil
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			return fmt.Errorf("source: flock: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(lockPollInterval):
		}
	}
}
