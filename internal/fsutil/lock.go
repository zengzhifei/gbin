package fsutil

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/gofrs/flock"
)

// WithLock 串行化跨进程的完整读改写，系统锁由 flock 处理 Unix/Windows 差异。
// 进程崩溃时操作系统会释放锁；磁盘上的空锁文件存在不代表仍被占用。
func WithLock(path string, fn func() error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	lock := flock.New(path, flock.SetPermissions(0600))
	defer lock.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	locked, err := lock.TryLockContext(ctx, 20*time.Millisecond)
	if err != nil {
		return fmt.Errorf("lock %s: %w", path, err)
	}
	if !locked {
		return fmt.Errorf("timed out waiting for lock %s", path)
	}
	// 不删除锁文件：等待者可能已打开同一文件，删除后重建会产生两把互不关联的系统锁。
	return fn()
}
