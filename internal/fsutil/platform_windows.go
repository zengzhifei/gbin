package fsutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"
)

// _windows.go 文件名让 Go 只在 Windows 编译此实现；LazyDLL 延迟加载系统 DLL，无需额外库。
var setFileInformation = syscall.NewLazyDLL("kernel32.dll").NewProc("SetFileInformationByHandle")

// Windows 正在运行的 exe 可能无法通过普通 Remove 删除；失败后调用原生 POSIX 删除语义。
// 只申请删除权限并允许其他句柄继续读写，不启动 cmd.exe 或额外清理进程。
func Remove(path string) error {
	original := os.Remove(path)
	if original == nil || os.IsNotExist(original) {
		return original
	}
	// Windows API 接收 UTF-16 路径指针，不能直接把 Go UTF-8 字符串当作原生路径传入。
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	const deleteAccess = 0x00010000
	h, err := syscall.CreateFile(p, deleteAccess, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE, nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return fmt.Errorf("%w (native delete: %v)", original, err)
	}
	defer syscall.CloseHandle(h)
	const dispositionInfoEx = 21
	flags := uint32(0x1 | 0x2) // DELETE | POSIX_SEMANTICS, without FORCE_IMAGE_SECTION_CHECK.
	// unsafe.Pointer 仅用于把规定布局的数据地址传给系统调用；大小由 Sizeof 给出，不手算字节数。
	ok, _, callErr := setFileInformation.Call(uintptr(h), dispositionInfoEx, uintptr(unsafe.Pointer(&flags)), unsafe.Sizeof(flags))
	if ok == 0 {
		return fmt.Errorf("%w (POSIX delete unavailable: %v)", original, callErr)
	}
	return nil
}

// 优先使用普通重命名。若目标是正在运行的 exe，则先把旧文件移到备份名字再发布新文件。
// 发布失败时尝试恢复旧名字；发布成功后删除旧镜像。错误信息明确报告残留位置。
func replace(source, destination string) error {
	if err := os.Rename(source, destination); err == nil {
		return nil
	}
	// 已加载的 exe 可能不允许直接覆盖；先移动旧镜像，再发布新文件，最后用原生 API 清理备份。
	if _, err := os.Lstat(destination); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(destination), ".gbin-previous-*")
	if err != nil {
		return err
	}
	backup := f.Name()
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Remove(backup); err != nil {
		return err
	}
	if err := os.Rename(destination, backup); err != nil {
		return err
	}
	if err := os.Rename(source, destination); err != nil {
		if restoreErr := os.Rename(backup, destination); restoreErr != nil {
			return fmt.Errorf("%w; restore %s: %v", err, backup, restoreErr)
		}
		return err
	}
	if err := Remove(backup); err != nil {
		return fmt.Errorf("new file installed, old image remains at %s: %w", backup, err)
	}
	return nil
}

// IsCrossDevice 判断错误是否由跨磁盘卷移动触发（ERROR_NOT_SAME_DEVICE = 17）。
func IsCrossDevice(err error) bool {
	return errors.Is(err, syscall.Errno(17))
}
