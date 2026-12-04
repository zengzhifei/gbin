package commands

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/zengzhifei/gbin/internal/config"
	"github.com/zengzhifei/gbin/internal/executil"
	"github.com/zengzhifei/gbin/internal/fsutil"
	"github.com/zengzhifei/gbin/internal/registry"
)

func init() {
	registry.Register(registry.Spec{
		New:       NewScd,
		ConfigDoc: scdConfigDoc,
	})
}

const scdConfigDoc = `# scd：智能目录跳转（可选配置）
# 不配置时默认使用 ~/.gbin/state/scd.json。
# 优先级：--history-file > 环境变量 GBIN_SCD_HISTORY_FILE > scd.history_file > 默认路径。
scd:
  history_file: /absolute/path/to/scd.json`

type scdConfig struct {
	HistoryFile string `yaml:"history_file"`
}

// NewScd 创建智能目录跳转命令：真实目录优先，找不到时按多段路径/边界关键词匹配历史，支持历史补全。
func NewScd() *cobra.Command {
	home, homeErr := config.Home()
	defaultHistory := filepath.Join(home, "state", "scd.json")

	cmd := &cobra.Command{
		Use:     "scd [目录或关键词]",
		Short:   "根据访问次数和最近访问时间匹配并切换目录",
		Example: "  gbin scd ./project\n  gbin scd --list 0\n  gbin scd --query project\n  gbin scd set-count 1 20",
		Long:    "选择目录并记录访问历史。安装 Shell 集成后会切换当前终端目录；直接运行二进制时只打印目标路径。",
		Args:    cobra.MaximumNArgs(1),
	}
	cmd.PersistentFlags().String("history-file", defaultHistory, "目录访问历史文件（环境变量：GBIN_SCD_HISTORY_FILE；配置：scd.history_file）")
	cmd.Flags().IntP("list", "l", 0, "列出前 N 条历史记录；0 表示全部")
	cmd.Flags().StringP("query", "q", "", "查询包含指定文本的历史记录")
	cmd.Flags().IntP("delete", "d", 0, "按编号删除历史记录（编号从 1 开始）")
	cmd.MarkFlagsMutuallyExclusive("list", "query", "delete")
	executil.EnableDirectoryChange(cmd)

	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		maintenance := cmd.Flags().Changed("list") || cmd.Flags().Changed("query") || cmd.Flags().Changed("delete")
		if maintenance && len(args) != 0 {
			return fmt.Errorf("directory cannot be combined with --list, --query or --delete")
		}
		path, err := resolveHistoryPath(cmd, homeErr, defaultHistory)
		if err != nil {
			return err
		}
		if cmd.Flags().Changed("list") || cmd.Flags().Changed("query") {
			entries, err := readDirectoryHistory(path)
			if err != nil {
				return err
			}
			limit, _ := cmd.Flags().GetInt("list")
			query, _ := cmd.Flags().GetString("query")
			return printDirectoryHistory(cmd.OutOrStdout(), entries, limit, query)
		}
		if cmd.Flags().Changed("delete") {
			id, _ := cmd.Flags().GetInt("delete")
			return deleteDirectoryRecord(path, id)
		}
		input := "."
		if len(args) == 1 {
			input = args[0]
		}
		target, err := visitDirectory(path, input)
		if err != nil {
			return err
		}
		return executil.ChangeDirectory(cmd, target)
	}

	// 动态 Tab 补全：提供仍存在于磁盘上的历史目录。
	cmd.ValidArgsFunction = func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		if len(args) > 0 {
			return nil, cobra.ShellCompDirectiveDefault
		}
		path, err := resolveHistoryPath(cmd, homeErr, defaultHistory)
		if err != nil {
			return nil, cobra.ShellCompDirectiveDefault
		}
		entries, err := readDirectoryHistory(path)
		if err != nil {
			return nil, cobra.ShellCompDirectiveDefault
		}
		needle := strings.ToLower(toComplete)
		var out []string
		for _, entry := range entries {
			if needle != "" && !strings.Contains(strings.ToLower(entry.Path), needle) {
				continue
			}
			if info, err := os.Stat(entry.Path); err == nil && info.IsDir() {
				out = append(out, entry.Path)
			}
		}
		return out, cobra.ShellCompDirectiveDefault
	}

	cmd.AddCommand(&cobra.Command{
		Use:   "set-count <编号> <次数>",
		Short: "修改历史记录的访问次数",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := strconv.Atoi(args[0])
			if err != nil {
				return err
			}
			count, err := strconv.Atoi(args[1])
			if err != nil {
				return err
			}
			if count < 0 {
				return fmt.Errorf("count must be nonnegative")
			}
			path, err := resolveHistoryPath(cmd, homeErr, defaultHistory)
			if err != nil {
				return err
			}
			return setDirectoryCount(path, id, count)
		},
	})
	return cmd
}

// resolveHistoryPath 按优先级解析历史文件路径：
// 显式 --history-file > 环境变量 GBIN_SCD_HISTORY_FILE > YAML scd.history_file > 默认路径。
func resolveHistoryPath(cmd *cobra.Command, homeErr error, defaultPath string) (string, error) {
	var raw string
	switch {
	case cmd.Flags().Changed("history-file"):
		val, err := cmd.Flags().GetString("history-file")
		if err != nil {
			return "", err
		}
		raw = val
	default:
		if envVal, ok := os.LookupEnv("GBIN_SCD_HISTORY_FILE"); ok {
			raw = envVal
		} else {
			var cfg scdConfig
			if err := config.LoadSection("scd", &cfg); err != nil {
				return "", err
			}
			if cfg.HistoryFile != "" {
				raw = cfg.HistoryFile
			} else {
				if homeErr != nil {
					return "", homeErr
				}
				raw = defaultPath
			}
		}
	}
	if strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("scd.history_file must be a nonempty path")
	}
	return filepath.Abs(raw)
}

type directoryRecord struct {
	Path    string `json:"path"`
	Count   int    `json:"count"`
	Visited int64  `json:"visited"`
}

func visitDirectory(path, input string) (string, error) {
	var target string
	err := updateDirectoryHistory(path, func(entries []directoryRecord) ([]directoryRecord, error) {
		var err error
		target, err = selectDirectory(input, entries)
		if err != nil {
			return nil, err
		}
		found := false
		for i := range entries {
			if entries[i].Path == target {
				entries[i].Count++
				entries[i].Visited = time.Now().Unix()
				found = true
				break
			}
		}
		if !found {
			entries = append(entries, directoryRecord{target, 1, time.Now().Unix()})
		}
		sortDirectoryRecords(entries)
		return entries, nil
	})
	return target, err
}

func deleteDirectoryRecord(path string, id int) error {
	return updateDirectoryHistory(path, func(entries []directoryRecord) ([]directoryRecord, error) {
		if id < 1 || id > len(entries) {
			return nil, fmt.Errorf("record ID %d is out of range", id)
		}
		return append(entries[:id-1], entries[id:]...), nil
	})
}

func setDirectoryCount(path string, id, count int) error {
	if count < 0 {
		return fmt.Errorf("count must be nonnegative")
	}
	return updateDirectoryHistory(path, func(entries []directoryRecord) ([]directoryRecord, error) {
		if id < 1 || id > len(entries) {
			return nil, fmt.Errorf("record ID %d is out of range", id)
		}
		entries[id-1].Count = count
		return entries, nil
	})
}

// selectDirectory 先展开 ~ 并检查真实目录；不存在时保留完整多段关键词并按路径段边界加权匹配历史。
func selectDirectory(input string, entries []directoryRecord) (string, error) {
	expanded := input
	if expanded == "~" || strings.HasPrefix(expanded, "~/") || strings.HasPrefix(expanded, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if len(expanded) == 1 {
			expanded = home
		} else {
			expanded = filepath.Join(home, expanded[2:])
		}
	}
	absolute, err := filepath.Abs(expanded)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(absolute)
	if err == nil {
		if !info.IsDir() {
			return "", fmt.Errorf("%s is not a directory", absolute)
		}
		return absolute, nil
	}
	if !os.IsNotExist(err) {
		return "", err
	}

	keyword := strings.ToLower(strings.Trim(strings.ReplaceAll(input, `\`, "/"), "/"))
	if keyword == "" {
		return "", fmt.Errorf("no existing directory matches %q", input)
	}
	candidates := []directoryRecord{}
	for _, entry := range entries {
		normPath := strings.ToLower(strings.TrimRight(filepath.ToSlash(entry.Path), "/"))
		if !strings.Contains(normPath, keyword) {
			continue
		}
		if info, err := os.Stat(entry.Path); err == nil && info.IsDir() {
			candidates = append(candidates, entry)
		}
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		na := strings.ToLower(strings.TrimRight(filepath.ToSlash(a.Path), "/"))
		nb := strings.ToLower(strings.TrimRight(filepath.ToSlash(b.Path), "/"))
		// 路径段边界精确后缀优先（如 /code/github/gbin 匹配 github/gbin 或 gbin，而 /a/foobar 不算精确匹配 bar）。
		ae := na == keyword || strings.HasSuffix(na, "/"+keyword)
		be := nb == keyword || strings.HasSuffix(nb, "/"+keyword)
		if ae != be {
			return ae
		}
		if a.Count != b.Count {
			return a.Count > b.Count
		}
		return a.Visited > b.Visited
	})
	if len(candidates) == 0 {
		return "", fmt.Errorf("no existing directory matches %q", input)
	}
	return candidates[0].Path, nil
}

func sortDirectoryRecords(entries []directoryRecord) {
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].Count != entries[j].Count {
			return entries[i].Count > entries[j].Count
		}
		return entries[i].Visited > entries[j].Visited
	})
}

func readDirectoryHistory(path string) ([]directoryRecord, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return []directoryRecord{}, nil
	}
	if err != nil {
		return nil, err
	}
	var entries []directoryRecord
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, fmt.Errorf("history %s: %w", path, err)
	}
	seen := map[string]bool{}
	for _, entry := range entries {
		if !filepath.IsAbs(entry.Path) || entry.Count < 0 || seen[entry.Path] {
			return nil, fmt.Errorf("invalid or duplicate history record in %s", path)
		}
		seen[entry.Path] = true
	}
	return entries, nil
}

func updateDirectoryHistory(path string, update func([]directoryRecord) ([]directoryRecord, error)) error {
	return fsutil.WithLock(path+".lock", func() error {
		entries, err := readDirectoryHistory(path)
		if err != nil {
			return err
		}
		entries, err = update(entries)
		if err != nil {
			return err
		}
		data, err := json.MarshalIndent(entries, "", "  ")
		if err != nil {
			return err
		}
		return fsutil.Write(path, append(data, '\n'), 0600)
	})
}

func printDirectoryHistory(w io.Writer, entries []directoryRecord, limit int, query string) error {
	query = strings.ToLower(query)
	printed := 0
	for i, entry := range entries {
		if !strings.Contains(strings.ToLower(entry.Path), query) {
			continue
		}
		if limit > 0 && printed >= limit {
			break
		}
		if _, err := fmt.Fprintf(w, "%d\t%s\t%d\t%d\n", i+1, entry.Path, entry.Count, entry.Visited); err != nil {
			return err
		}
		printed++
	}
	return nil
}
