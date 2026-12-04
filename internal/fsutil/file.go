// Package fsutil 提供通用文件原子写入、跨进程锁与跨卷判定。
package fsutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// 先在目标目录创建临时文件，写入并同步落盘后再替换目标，避免中途失败留下截断文件。
// 临时文件必须与目标处于同一文件系统，才能使用原子重命名。
func Write(path string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".gbin-*")
	if err != nil {
		return err
	}
	// 临时文件真实名字由系统生成；defer 清理残留，不会删除 rename 后位于目标名字的新文件。
	tmp := f.Name()
	defer os.Remove(tmp)
	if err = f.Chmod(mode); err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		// Sync 请求将文件内容提交到存储设备，再关闭并替换；这里不声称多个文件更新是一个事务。
		err = f.Sync()
	}
	// 显式检查 Close 错误，因为某些写入问题可能到关闭时才报告；优先返回更早的写入错误。
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("replace %s: %w", path, err)
	}
	return nil
}

// IsCrossDevice 判断错误是否由跨文件系统移动触发（EXDEV）。
func IsCrossDevice(err error) bool {
	return errors.Is(err, syscall.EXDEV)
}
