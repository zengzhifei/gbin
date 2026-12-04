package commands

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/zengzhifei/gbin/internal/config"
	"github.com/zengzhifei/gbin/internal/fsutil"
	"github.com/zengzhifei/gbin/internal/registry"
)

func init() {
	registry.Register(registry.Spec{New: NewSaferm})
}

// NewSaferm 定义安全删除命令及其 list/restore/clean 子命令；零配置读取。
func NewSaferm() *cobra.Command {
	var (
		recursive bool
		force     bool
		verbose   bool
		raw       bool
	)
	c := &cobra.Command{
		Use:   "saferm <路径>...",
		Short: "将文件或目录移入可恢复的专用回收站",
		Example: "  gbin saferm ./file.txt ./folder\n" +
			"  gbin saferm -rf ./folder\n" +
			"  gbin saferm --raw ./temp.log\n" +
			"  gbin saferm list\n" +
			"  gbin saferm restore 编号\n" +
			"  gbin saferm clean --ago 7\n" +
			"  gbin saferm clean --ago 7 --apply",
		Args: cobra.MinimumNArgs(1),
		RunE: func(c *cobra.Command, a []string) error {
			_ = recursive
			_ = verbose
			home, err := trashHome()
			if err != nil {
				return err
			}
			for _, name := range a {
				original, err := filepath.Abs(name)
				if err != nil {
					return err
				}
				var acted bool
				if raw {
					acted, err = rawRemove(original, force)
				} else {
					acted, err = moveToTrash(home, original, force)
				}
				if err != nil {
					return err
				}
				if acted {
					if _, err = fmt.Fprintln(c.OutOrStdout(), original); err != nil {
						return err
					}
				}
			}
			return nil
		},
	}
	c.Flags().BoolVarP(&recursive, "recursive", "r", false, "兼容 rm -r 参数（目录默认支持回收）")
	c.Flags().BoolVarP(&force, "force", "f", false, "忽略不存在的路径")
	c.Flags().BoolVarP(&verbose, "verbose", "v", false, "兼容 rm -v 参数")
	c.Flags().BoolVar(&raw, "raw", false, "绕过回收站，直接永久删除")

	c.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "按删除时间倒序列出回收项编号、删除时间和原路径",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, a []string) error {
			home, err := trashHome()
			if err != nil {
				return err
			}
			var items []trashEntry
			if err := visitTrash(home, func(id string, r trashRecord) error {
				items = append(items, trashEntry{id: id, record: r})
				return nil
			}); err != nil {
				return err
			}
			sort.Slice(items, func(i, j int) bool {
				if !items[i].record.Deleted.Equal(items[j].record.Deleted) {
					return items[i].record.Deleted.After(items[j].record.Deleted)
				}
				return items[i].id < items[j].id
			})
			for _, item := range items {
				if _, err := fmt.Fprintf(c.OutOrStdout(), "%s\t%s\t%s\n", item.id, item.record.Deleted.Format(time.RFC3339), item.record.Original); err != nil {
					return err
				}
			}
			return nil
		},
	})
	c.AddCommand(&cobra.Command{
		Use:   "restore <编号>",
		Short: "恢复回收项，拒绝覆盖已有路径",
		Args:  cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, a []string) error {
			home, err := trashHome()
			if err != nil {
				return err
			}
			return restoreTrash(home, a[0])
		},
	})
	c.AddCommand(safermClean())
	return c
}

func safermClean() *cobra.Command {
	days, apply := 7, false
	c := &cobra.Command{
		Use:   "clean",
		Short: "预览过期回收项；指定 --apply 后永久删除",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, a []string) error {
			if days < 0 || days > 365000 {
				return fmt.Errorf("ago must be between 0 and 365000 days")
			}
			home, err := trashHome()
			if err != nil {
				return err
			}
			cutoff := time.Now().AddDate(0, 0, -days)
			return cleanTrash(home, cutoff, apply, func(id string, r trashRecord) error {
				_, err := fmt.Fprintf(c.OutOrStdout(), "%s\t%s\n", id, r.Original)
				return err
			})
		},
	}
	c.Flags().IntVar(&days, "ago", 7, "仅选择至少保留了这些天的回收项")
	c.Flags().BoolVar(&apply, "apply", false, "永久删除符合条件的回收项")
	return c
}

type trashRecord struct {
	Original string    `json:"original"`
	Deleted  time.Time `json:"deleted"`
}

type trashEntry struct {
	id     string
	record trashRecord
}

func trashHome() (string, error) {
	home, e := config.Home()
	return filepath.Join(home, "state", "trash"), e
}

func rawRemove(original string, force bool) (bool, error) {
	clean := filepath.Clean(original)
	if filepath.Dir(clean) == clean {
		return false, fmt.Errorf("refusing to remove filesystem root %s", original)
	}
	if _, err := os.Lstat(clean); err != nil {
		if os.IsNotExist(err) && force {
			return false, nil
		}
		return false, err
	}
	if err := os.RemoveAll(clean); err != nil {
		return false, err
	}
	return true, nil
}

func moveToTrash(home, original string, force bool) (bool, error) {
	var moved bool
	err := fsutil.WithLock(home+".lock", func() error {
		var e error
		moved, e = moveTrashItem(home, original, force)
		return e
	})
	return moved, err
}

func visitTrash(home string, fn func(string, trashRecord) error) error {
	return fsutil.WithLock(home+".lock", func() error { return walkTrashRecords(home, fn) })
}

func restoreTrash(home, id string) error {
	return fsutil.WithLock(home+".lock", func() error { return restoreTrashItem(home, id) })
}

func cleanTrash(home string, cutoff time.Time, apply bool, report func(string, trashRecord) error) error {
	return visitTrash(home, func(id string, r trashRecord) error {
		if r.Deleted.After(cutoff) {
			return nil
		}
		if err := report(id, r); err != nil {
			return err
		}
		if apply {
			return os.RemoveAll(filepath.Join(home, id))
		}
		return nil
	})
}

func restoreTrashItem(home, id string) error {
	if !validTrashID(id) {
		return fmt.Errorf("invalid trash ID")
	}
	dir := filepath.Join(home, id)
	r, e := readTrashRecord(dir)
	if e != nil {
		return e
	}
	if _, e = os.Lstat(r.Original); !os.IsNotExist(e) {
		return fmt.Errorf("restore target exists or is inaccessible: %s", r.Original)
	}
	src := filepath.Join(dir, "data")
	if e = os.Rename(src, r.Original); e != nil {
		if !fsutil.IsCrossDevice(e) {
			return e
		}
		if e = copyPath(src, r.Original); e != nil {
			_ = os.RemoveAll(r.Original)
			return e
		}
		if e = os.RemoveAll(src); e != nil {
			return e
		}
	}
	if e = os.Remove(filepath.Join(dir, "record.json")); e != nil {
		return e
	}
	return os.Remove(dir)
}

func moveTrashItem(home, original string, force bool) (bool, error) {
	if filepath.Clean(original) == filepath.Clean(home+".lock") {
		return false, fmt.Errorf("refusing to trash the active trash lock")
	}
	runtimeHome := filepath.Dir(filepath.Dir(home))
	rel, e := filepath.Rel(original, runtimeHome)
	if e == nil && (rel == "." || (!strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && rel != "..")) {
		return false, fmt.Errorf("refusing to trash installation ancestor %s", original)
	}
	rel, e = filepath.Rel(home, original)
	if e == nil && (rel == "." || (!strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && rel != "..")) {
		return false, fmt.Errorf("path is inside the trash")
	}
	if _, e = os.Lstat(original); e != nil {
		if os.IsNotExist(e) && force {
			return false, nil
		}
		return false, e
	}
	if e = os.MkdirAll(home, 0700); e != nil {
		return false, e
	}
	token := make([]byte, 12)
	if _, e = rand.Read(token); e != nil {
		return false, e
	}
	id := hex.EncodeToString(token)
	dir := filepath.Join(home, id)
	if e = os.Mkdir(dir, 0700); e != nil {
		return false, e
	}
	record, e := json.Marshal(trashRecord{original, time.Now().UTC()})
	if e != nil {
		_ = os.RemoveAll(dir)
		return false, e
	}
	if e = fsutil.Write(filepath.Join(dir, "record.json"), record, 0600); e != nil {
		_ = os.RemoveAll(dir)
		return false, e
	}
	dest := filepath.Join(dir, "data")
	if e = os.Rename(original, dest); e != nil {
		if !fsutil.IsCrossDevice(e) {
			_ = os.RemoveAll(dir)
			return false, fmt.Errorf("move to trash: %w", e)
		}
		// 跨卷移动时降级为安全复制（不跟随软链）→ 确认落盘后删除原路径。
		if e = copyPath(original, dest); e != nil {
			_ = os.RemoveAll(dir)
			return false, fmt.Errorf("cross-volume copy to trash: %w", e)
		}
		if e = os.RemoveAll(original); e != nil {
			return false, fmt.Errorf("copied to trash %s, remove original: %w", id, e)
		}
	}
	return true, nil
}

// copyPath 跨卷降级复制：使用 Lstat 识别文件、目录与软链，绝不跟随软链读取目标内容。
func copyPath(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	mode := info.Mode()
	if mode&os.ModeSymlink != 0 {
		target, err := os.Readlink(src)
		if err != nil {
			return err
		}
		return os.Symlink(target, dst)
	}
	if mode.IsDir() {
		if err := os.Mkdir(dst, 0700); err != nil {
			return err
		}
		entries, err := os.ReadDir(src)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := copyPath(filepath.Join(src, entry.Name()), filepath.Join(dst, entry.Name())); err != nil {
				return err
			}
		}
		return os.Chmod(dst, mode.Perm())
	}
	if !mode.IsRegular() {
		return fmt.Errorf("unsupported file type for cross-volume trash: %s (%s)", src, mode.Type())
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode.Perm())
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	syncErr := out.Sync()
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

func validTrashID(s string) bool {
	b, e := hex.DecodeString(s)
	return e == nil && len(b) == 12 && len(s) == 24
}

func readTrashRecord(dir string) (trashRecord, error) {
	var r trashRecord
	b, e := os.ReadFile(filepath.Join(dir, "record.json"))
	if e != nil {
		return r, e
	}
	if e = json.Unmarshal(b, &r); e != nil {
		return r, e
	}
	if !filepath.IsAbs(r.Original) || r.Deleted.IsZero() {
		return r, fmt.Errorf("invalid trash record %s", dir)
	}
	return r, nil
}

func walkTrashRecords(home string, fn func(string, trashRecord) error) error {
	entries, e := os.ReadDir(home)
	if os.IsNotExist(e) {
		return nil
	}
	if e != nil {
		return e
	}
	for _, entry := range entries {
		if !entry.IsDir() || !validTrashID(entry.Name()) {
			continue
		}
		r, e := readTrashRecord(filepath.Join(home, entry.Name()))
		if e != nil {
			return e
		}
		if e = fn(entry.Name(), r); e != nil {
			return e
		}
	}
	return nil
}
