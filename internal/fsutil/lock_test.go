package fsutil

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/gofrs/flock"
)

// 测试子进程故意不正常释放锁，验证父进程强制结束它后系统是否自动释放文件锁。
func TestLockProcess(t *testing.T) {
	path := os.Getenv("GBIN_TEST_LOCK_PATH")
	if path == "" {
		return
	}
	if err := WithLock(path, func() error {
		os.Stdout.WriteString("locked\n")
		time.Sleep(time.Hour)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestLockExclusionAndProcessExit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.lock")
	child := exec.Command(os.Args[0], "-test.run=^TestLockProcess$")
	child.Env = append(os.Environ(), "GBIN_TEST_LOCK_PATH="+path)
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = child.Start(); err != nil {
		t.Fatal(err)
	}
	defer child.Process.Kill()
	ready := make(chan bool, 1)
	go func() { scanner := bufio.NewScanner(stdout); ready <- scanner.Scan() && scanner.Text() == "locked" }()
	select {
	case ok := <-ready:
		if !ok {
			t.Fatal("child did not acquire lock")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for child lock")
	}
	other := flock.New(path)
	locked, err := other.TryLock()
	other.Close()
	if err != nil || locked {
		t.Fatalf("concurrent lock unexpectedly acquired: %v %v", locked, err)
	}
	if err = child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	child.Wait()
	if err = WithLock(path, func() error { return nil }); err != nil {
		t.Fatalf("lock survived process exit: %v", err)
	}
	// 锁文件常驻，后续获取仍能成功；不依赖删除文件才能释放锁。
	if _, err = os.Stat(path); err != nil {
		t.Fatal(err)
	}
	if err = WithLock(path, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
}
