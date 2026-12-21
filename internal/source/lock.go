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
// never gain write access to it.
func lockPath(root string) string {
	clean := filepath.Clean(root)
	return filepath.Join(filepath.Dir(clean), "."+filepath.Base(clean)+".lock")
}

// LockSync takes an exclusive advisory flock for root so a sync never races
// another sync or an in-flight run. Each OpenFile produces a distinct open file
// description, so flock serializes both goroutines in one process and separate
// CLI processes while remaining cancellable via ctx.
func LockSync(ctx context.Context, root string) (func(), error) {
	return acquireLock(ctx, root, syscall.LOCK_EX)
}

// LockRead takes a shared advisory flock for root so concurrent runs share one
// checkout while blocking any sync until all readers finish.
func LockRead(ctx context.Context, root string) (func(), error) {
	return acquireLock(ctx, root, syscall.LOCK_SH)
}

func acquireLock(ctx context.Context, root string, mode int) (func(), error) {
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
	for {
		err := syscall.Flock(int(f.Fd()), mode|syscall.LOCK_NB)
		if err == nil {
			return func() { _ = f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			_ = f.Close()
			return nil, fmt.Errorf("source: flock: %w", err)
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(lockPollInterval):
		}
	}
}
