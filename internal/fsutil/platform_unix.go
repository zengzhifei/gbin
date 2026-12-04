//go:build !windows

package fsutil

import (
	"errors"
	"os"
	"syscall"
)

// 顶部 go:build !windows 是编译条件：Windows 构建不包含此文件，改用同包的 windows 实现。
// 同一文件系统内 rename 原子替换名字，读取者能看到完整旧文件或完整新文件。
func replace(source, destination string) error { return os.Rename(source, destination) }
func Remove(path string) error                 { return os.Remove(path) }

// IsCrossDevice 判断错误是否由跨文件系统/跨卷移动触发（EXDEV）。
func IsCrossDevice(err error) bool {
	return errors.Is(err, syscall.EXDEV)
}
