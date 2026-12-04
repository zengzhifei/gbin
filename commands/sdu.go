package commands

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/zengzhifei/gbin/internal/registry"
)

func init() {
	registry.Register(registry.Spec{New: NewSdu})
}

// NewSdu 定义空间分析命令 sdu，用于按占用空间倒序分析目录与文件大小。
func NewSdu() *cobra.Command {
	var (
		depth    int
		top      int
		dirsOnly bool
		minSpec  string
		apparent bool
		reverse  bool
		excludes []string
	)
	cmd := &cobra.Command{
		Use:   "sdu [路径...]",
		Short: "按占用空间倒序分析目录与文件大小",
		Example: "  gbin sdu                        # 分析当前目录一层条目并按大小倒序展示\n" +
			"  gbin sdu /var/log -d 2          # 指定路径并展开 2 层深度\n" +
			"  gbin sdu -n 10 -m 10M           # 仅显示前 10 个且大于等于 10MiB 的条目\n" +
			"  gbin sdu -D                     # 仅展示目录，不单独列出文件\n" +
			"  gbin sdu -e .git -e node_modules # 排除指定目录或匹配模式",
		RunE: func(c *cobra.Command, args []string) error {
			if depth < 0 {
				return fmt.Errorf("--depth 不能为负数: %d", depth)
			}
			if top < 0 {
				return fmt.Errorf("--top 不能为负数: %d", top)
			}
			var minBytes int64
			if strings.TrimSpace(minSpec) != "" {
				var err error
				minBytes, err = parseSize(minSpec)
				if err != nil {
					return fmt.Errorf("--min 参数无效: %w", err)
				}
			}
			for _, pat := range excludes {
				if _, err := filepath.Match(pat, ""); err != nil {
					return fmt.Errorf("--exclude 模式无效 %q: %w", pat, err)
				}
			}

			targets := args
			if len(targets) == 0 {
				targets = []string{"."}
			}

			res, err := runSduScan(targets, sduOptions{
				depth:    depth,
				dirsOnly: dirsOnly,
				apparent: apparent,
				excludes: excludes,
			})
			if err != nil {
				return err
			}

			filtered := make([]sduEntry, 0, len(res.entries))
			for _, entry := range res.entries {
				if entry.Size >= minBytes {
					filtered = append(filtered, entry)
				}
			}

			sort.Slice(filtered, func(i, j int) bool {
				if filtered[i].Size != filtered[j].Size {
					if reverse {
						return filtered[i].Size < filtered[j].Size
					}
					return filtered[i].Size > filtered[j].Size
				}
				return filtered[i].Path < filtered[j].Path
			})

			matchedCount := len(filtered)
			if top > 0 && len(filtered) > top {
				filtered = filtered[:top]
			}

			out := c.OutOrStdout()
			for _, entry := range filtered {
				displayPath := entry.Path
				if entry.IsDir && !strings.HasSuffix(displayPath, "/") {
					displayPath += "/"
				}
				pct := 0.0
				if res.total > 0 {
					pct = float64(entry.Size) * 100 / float64(res.total)
				}
				if _, err := fmt.Fprintf(out, "%7s  %5.1f%%  %s  %s\n",
					formatSize(entry.Size),
					pct,
					renderBar(pct),
					displayPath,
				); err != nil {
					return err
				}
			}

			if res.skipped > 0 {
				_, _ = fmt.Fprintf(c.ErrOrStderr(), "提示: 跳过了 %d 个无权限或不可读条目\n", res.skipped)
			}

			switch {
			case matchedCount == 0:
				_, err = fmt.Fprintf(out, "合计: %s (无匹配条目)\n", formatSize(res.total))
			case len(filtered) < matchedCount:
				_, err = fmt.Fprintf(out, "合计: %s (共 %d 项，已显示前 %d 项)\n", formatSize(res.total), matchedCount, len(filtered))
			default:
				_, err = fmt.Fprintf(out, "合计: %s (共 %d 项)\n", formatSize(res.total), matchedCount)
			}
			return err
		},
	}

	cmd.Flags().IntVarP(&depth, "depth", "d", 1, "展示的最大目录深度（0 仅汇总目标本身）")
	cmd.Flags().IntVarP(&top, "top", "n", 20, "最多显示的条目数（0 表示不限制）")
	cmd.Flags().BoolVarP(&dirsOnly, "dirs-only", "D", false, "仅展示目录，不单独列出文件")
	cmd.Flags().StringVarP(&minSpec, "min", "m", "", "仅显示大于等于指定大小的条目（如 10M、500K、1.5G）")
	cmd.Flags().BoolVarP(&apparent, "apparent", "A", false, "按文件逻辑大小统计（默认按磁盘实际占用块大小）")
	cmd.Flags().BoolVarP(&reverse, "reverse", "r", false, "按从小到大排序（默认从大到小）")
	cmd.Flags().StringArrayVarP(&excludes, "exclude", "e", nil, "按名称或相对路径 glob 排除（可多次指定）")

	return cmd
}

type sduOptions struct {
	depth    int
	dirsOnly bool
	apparent bool
	excludes []string
}

type sduEntry struct {
	Path  string
	Size  int64
	IsDir bool
}

type sduResult struct {
	entries []sduEntry
	total   int64
	skipped int64
}

type inodeKey struct {
	dev uint64
	ino uint64
}

type sduScanner struct {
	opts    sduOptions
	sem     chan struct{}
	inoMu   sync.Mutex
	seenIno map[inodeKey]struct{}
	colMu   sync.Mutex
	entries []sduEntry
	skipped atomic.Int64
}

func runSduScan(targets []string, opts sduOptions) (sduResult, error) {
	workers := min(max(runtime.NumCPU(), 4), 16)
	scanner := &sduScanner{
		opts:    opts,
		sem:     make(chan struct{}, workers),
		seenIno: make(map[inodeKey]struct{}),
	}

	type targetSpec struct {
		clean   string
		display string
		info    os.FileInfo
	}
	specs := make([]targetSpec, 0, len(targets))
	for _, raw := range targets {
		clean := filepath.Clean(raw)
		info, err := os.Lstat(clean)
		if err != nil {
			return sduResult{}, err
		}
		specs = append(specs, targetSpec{
			clean:   clean,
			display: filepath.ToSlash(clean),
			info:    info,
		})
	}

	multi := len(specs) > 1
	var total int64
	for _, sp := range specs {
		if sp.info.IsDir() {
			sz := scanner.walkDir(sp.clean, "", sp.display, multi, sp.info, 0)
			total += sz
			if opts.depth == 0 {
				scanner.addEntry(sduEntry{
					Path:  sp.display,
					Size:  sz,
					IsDir: true,
				})
			}
			continue
		}

		sz := scanner.fileSize(sp.info)
		total += sz
		if !opts.dirsOnly {
			scanner.addEntry(sduEntry{
				Path:  sp.display,
				Size:  sz,
				IsDir: false,
			})
		}
	}

	return sduResult{
		entries: scanner.entries,
		total:   total,
		skipped: scanner.skipped.Load(),
	}, nil
}

func (s *sduScanner) walkDir(fsPath, relPath, dispBase string, multi bool, dirInfo os.FileInfo, depth int) int64 {
	size := s.entryOwnSize(dirInfo)

	items, err := os.ReadDir(fsPath)
	if err != nil {
		s.skipped.Add(1)
		return size
	}

	type childTask struct {
		fsPath  string
		relPath string
		disp    string
		info    os.FileInfo
	}

	var dirTasks []childTask
	for _, item := range items {
		name := item.Name()
		childRel := name
		if relPath != "" {
			childRel = relPath + "/" + name
		}
		if s.isExcluded(name, childRel) {
			continue
		}

		childFS := filepath.Join(fsPath, name)
		info, err := os.Lstat(childFS)
		if err != nil {
			s.skipped.Add(1)
			continue
		}

		var childDisp string
		if multi || dispBase != "." {
			if dispBase == "/" {
				childDisp = "/" + name
			} else {
				childDisp = dispBase + "/" + name
			}
		} else {
			childDisp = name
		}

		if info.IsDir() {
			dirTasks = append(dirTasks, childTask{
				fsPath:  childFS,
				relPath: childRel,
				disp:    childDisp,
				info:    info,
			})
			continue
		}

		childSize := s.fileSize(info)
		size += childSize
		if !s.opts.dirsOnly && depth+1 <= s.opts.depth {
			s.addEntry(sduEntry{
				Path:  childDisp,
				Size:  childSize,
				IsDir: false,
			})
		}
	}

	if len(dirTasks) > 0 {
		var subTotal atomic.Int64
		var wg sync.WaitGroup

		for _, task := range dirTasks {
			subSizeFn := func(t childTask) {
				subSz := s.walkDir(t.fsPath, t.relPath, t.disp, multi, t.info, depth+1)
				subTotal.Add(subSz)
				if depth+1 <= s.opts.depth {
					s.addEntry(sduEntry{
						Path:  t.disp,
						Size:  subSz,
						IsDir: true,
					})
				}
			}

			select {
			case s.sem <- struct{}{}:
				wg.Add(1)
				go func(t childTask) {
					defer wg.Done()
					defer func() { <-s.sem }()
					subSizeFn(t)
				}(task)
			default:
				subSizeFn(task)
			}
		}
		wg.Wait()
		size += subTotal.Load()
	}

	return size
}

func (s *sduScanner) addEntry(entry sduEntry) {
	s.colMu.Lock()
	s.entries = append(s.entries, entry)
	s.colMu.Unlock()
}

func (s *sduScanner) isExcluded(name, relPath string) bool {
	for _, pat := range s.opts.excludes {
		if ok, _ := filepath.Match(pat, name); ok {
			return true
		}
		if ok, _ := filepath.Match(pat, relPath); ok {
			return true
		}
	}
	return false
}

func (s *sduScanner) entryOwnSize(info os.FileInfo) int64 {
	if s.opts.apparent {
		return info.Size()
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return int64(st.Blocks) * 512
	}
	return info.Size()
}

func (s *sduScanner) fileSize(info os.FileInfo) int64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Nlink > 1 {
		key := inodeKey{
			dev: uint64(st.Dev),
			ino: uint64(st.Ino),
		}
		s.inoMu.Lock()
		_, seen := s.seenIno[key]
		if !seen {
			s.seenIno[key] = struct{}{}
		}
		s.inoMu.Unlock()
		if seen {
			return 0
		}
	}
	return s.entryOwnSize(info)
}

// parseSize 解析如 "10M"、"500K"、"1.5G"、"1024" 的大小表达式（基于 1024 进制）。
func parseSize(raw string) (int64, error) {
	s := strings.TrimSpace(strings.ToUpper(raw))
	if s == "" {
		return 0, fmt.Errorf("大小不能为空")
	}

	idx := len(s)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && c != '.' && c != '-' && c != '+' {
			idx = i
			break
		}
	}
	numStr := strings.TrimSpace(s[:idx])
	unitStr := strings.TrimSpace(s[idx:])
	if numStr == "" {
		return 0, fmt.Errorf("缺少数值: %q", raw)
	}

	val, err := strconv.ParseFloat(numStr, 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) {
		return 0, fmt.Errorf("无法解析数值 %q", raw)
	}
	if val < 0 {
		return 0, fmt.Errorf("大小不能为负数: %q", raw)
	}

	var mul float64 = 1
	switch unitStr {
	case "", "B":
		mul = 1
	case "K", "KB", "KIB":
		mul = 1024
	case "M", "MB", "MIB":
		mul = 1024 * 1024
	case "G", "GB", "GIB":
		mul = 1024 * 1024 * 1024
	case "T", "TB", "TIB":
		mul = 1024 * 1024 * 1024 * 1024
	default:
		return 0, fmt.Errorf("不支持的单位 %q（支持 B/K/M/G/T）", unitStr)
	}

	return int64(val * mul), nil
}

func formatSize(bytes int64) string {
	if bytes < 1024 {
		return fmt.Sprintf("%dB", bytes)
	}
	units := []string{"K", "M", "G", "T", "P"}
	val := float64(bytes) / 1024
	for i, u := range units {
		if val < 1024 || i == len(units)-1 {
			if val >= 100 {
				return fmt.Sprintf("%.0f%s", val, u)
			}
			return fmt.Sprintf("%.1f%s", val, u)
		}
		val /= 1024
	}
	return fmt.Sprintf("%dB", bytes)
}

func renderBar(pct float64) string {
	const width = 12
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	filled := int((pct*width + 50) / 100)
	if pct > 0 && filled == 0 {
		filled = 1
	}
	if filled > width {
		filled = width
	}
	return "[" + strings.Repeat("█", filled) + strings.Repeat("░", width-filled) + "]"
}
