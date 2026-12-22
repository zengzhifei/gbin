package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/zengzhifei/gbin/internal/daemon"
)

// Ps 返回查看与管理全部运行中 gbin 服务（含开机自启）的框架管理命令。
func Ps(home string) *cobra.Command {
	return newPsCommand(home, daemon.NewAutostartManager)
}

func newPsCommand(home string, newMgr func(string) (*daemon.AutostartManager, error)) *cobra.Command {
	var (
		jsonOut bool
		stopPID int
		stopAll bool
	)

	cmd := &cobra.Command{
		Use:   "ps",
		Short: "查看、停止运行中的 gbin 服务及管理开机自启",
		Example: "  gbin ps                                            # 查看所有运行中的 gbin 服务\n" +
			"  gbin ps --json                                     # 以 JSON 格式输出运行中的服务列表\n" +
			"  gbin ps --stop 12345                               # 按 PID 停止指定 gbin 服务\n" +
			"  gbin ps --stop-all                                 # 停止全部运行中的 gbin 服务\n" +
			"  gbin ps autostart                                  # 查看已配置的开机自启服务\n" +
			"  gbin ps autostart add aiusage -- aiusage agy --web # 注册开机自启服务并立即启动\n" +
			"  gbin ps autostart rm aiusage                       # 停止并移除指定开机自启服务",
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			stopPIDSet := c.Flags().Changed("stop")
			if stopPIDSet && stopAll {
				return fmt.Errorf("--stop 与 --stop-all 不能同时使用")
			}
			if stopPIDSet && stopPID <= 0 {
				return fmt.Errorf("无效的进程 PID: %d", stopPID)
			}
			if jsonOut && (stopPIDSet || stopAll) {
				return fmt.Errorf("--json 不能与 --stop 或 --stop-all 同时使用")
			}

			stateRoot := daemon.StateRootFromHome(home)
			entries, err := daemon.ListAllFrom(stateRoot)
			if err != nil {
				return err
			}

			out := c.OutOrStdout()
			if stopPIDSet {
				for _, entry := range entries {
					if entry.PID == stopPID {
						if err := daemon.StopEntry(entry, 3*time.Second); err != nil {
							return fmt.Errorf("停止服务失败 (%s | PID %d): %w", entry.Service, entry.PID, err)
						}
						_, err := fmt.Fprintf(out, "已停止 %s 服务 (PID: %d, 地址: %s)\n", entry.Service, entry.PID, dashIfEmpty(entry.URL))
						return err
					}
				}
				return fmt.Errorf("未找到 PID 为 %d 的运行中 gbin 服务", stopPID)
			}

			if stopAll {
				if len(entries) == 0 {
					_, err := fmt.Fprintln(out, "当前没有运行中的 gbin 服务")
					return err
				}
				for _, entry := range entries {
					if err := daemon.StopEntry(entry, 3*time.Second); err != nil {
						return fmt.Errorf("停止服务失败 (%s | PID %d): %w", entry.Service, entry.PID, err)
					}
					_, _ = fmt.Fprintf(out, "已停止 %s 服务 (PID: %d, 地址: %s)\n", entry.Service, entry.PID, dashIfEmpty(entry.URL))
				}
				return nil
			}

			if jsonOut {
				if entries == nil {
					entries = []daemon.Entry{}
				}
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(entries)
			}

			if len(entries) == 0 {
				_, err := fmt.Fprintln(out, "当前没有运行中的 gbin 服务")
				return err
			}

			tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
			_, _ = fmt.Fprintln(tw, "服务\tPID\t模式\t访问地址\t详情\t启动时间\t日志")
			for _, entry := range entries {
				mode := "前台"
				if entry.Daemon {
					mode = "后台"
				}
				started := "-"
				if !entry.StartedAt.IsZero() {
					started = entry.StartedAt.Local().Format("2006-01-02 15:04:05")
				}
				_, _ = fmt.Fprintf(tw, "%s\t%d\t%s\t%s\t%s\t%s\t%s\n",
					entry.Service,
					entry.PID,
					mode,
					dashIfEmpty(entry.URL),
					dashIfEmpty(entry.Detail),
					started,
					dashIfEmpty(entry.LogFile),
				)
			}
			return tw.Flush()
		},
	}

	cmd.Flags().BoolVar(&jsonOut, "json", false, "以 JSON 格式输出结果")
	cmd.Flags().IntVar(&stopPID, "stop", 0, "按 PID 停止指定运行中的 gbin 服务")
	cmd.Flags().BoolVar(&stopAll, "stop-all", false, "停止全部运行中的 gbin 服务")

	cmd.AddCommand(newPsAutostartCommand(home, newMgr))
	return cmd
}

type autostartListItem struct {
	daemon.AutostartEntry
	Loaded bool `json:"loaded"`
}

func newPsAutostartCommand(home string, newMgr func(string) (*daemon.AutostartManager, error)) *cobra.Command {
	var rootJSON bool
	autostartCmd := &cobra.Command{
		Use:   "autostart",
		Short: "管理开机自启服务（macOS launchd / Linux systemd --user）",
		Example: "  gbin ps autostart                                             # 查看已配置的开机自启服务\n" +
			"  gbin ps autostart add aiusage -- aiusage agy --web            # 注册并立即启动开机自启服务\n" +
			"  gbin ps autostart add --keep-alive files -- httpfs ./dist -p 8080\n" +
			"  gbin ps autostart rm aiusage                                  # 停止并移除指定开机自启服务",
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			mgr, err := newMgr(home)
			if err != nil {
				return err
			}
			return printAutostartList(mgr, c.OutOrStdout(), rootJSON)
		},
	}
	autostartCmd.Flags().BoolVar(&rootJSON, "json", false, "以 JSON 格式输出结果")

	var listJSON bool
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "列出所有已配置的开机自启服务",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			mgr, err := newMgr(home)
			if err != nil {
				return err
			}
			return printAutostartList(mgr, c.OutOrStdout(), listJSON)
		},
	}
	listCmd.Flags().BoolVar(&listJSON, "json", false, "以 JSON 格式输出结果")

	var (
		keepAlive bool
		noStart   bool
		workDir   string
	)
	addCmd := &cobra.Command{
		Use:   "add [flags] <名称> [--] <gbin子命令> [参数...]",
		Short: "注册或更新一个开机自启服务（默认立即启动）",
		Example: "  gbin ps autostart add aiusage -- aiusage agy --web\n" +
			"  gbin ps autostart add --keep-alive files -- httpfs ./dist -p 8080\n" +
			"  gbin ps autostart add --no-start aiusage -- aiusage agy --web",
		Args: cobra.MinimumNArgs(2),
		RunE: func(c *cobra.Command, args []string) error {
			name := args[0]
			targetArgs := args[1:]
			// SetInterspersed(false) 会保留位置参数后的 "--"，兼容省略或显式写法。
			if len(targetArgs) > 0 && targetArgs[0] == "--" {
				targetArgs = targetArgs[1:]
			}
			mgr, err := newMgr(home)
			if err != nil {
				return err
			}
			entry, err := mgr.Add(daemon.AutostartAddOptions{
				Name:      name,
				Args:      targetArgs,
				WorkDir:   workDir,
				KeepAlive: keepAlive,
				NoStart:   noStart,
			})
			if err != nil {
				return err
			}

			status := "已注册并立即启动"
			if noStart {
				status = "已注册（下次登录时自动启动）"
			}
			out := c.OutOrStdout()
			_, err = fmt.Fprintf(out, "%s开机自启服务 %s\n  命令: gbin %s\n  配置: %s\n  日志: %s\n",
				status,
				entry.Name,
				strings.Join(entry.Args, " "),
				entry.UnitFile,
				entry.LogFile,
			)
			return err
		},
	}
	addCmd.Flags().BoolVar(&keepAlive, "keep-alive", false, "异常退出时自动拉起服务")
	addCmd.Flags().BoolVar(&noStart, "no-start", false, "仅写入开机自启配置，暂不立即启动")
	addCmd.Flags().StringVar(&workDir, "workdir", "", "服务运行时的工作目录（默认使用当前目录）")
	// 阻止 pflag 解析目标命令后的参数（如 --web、-p 8080）。
	addCmd.Flags().SetInterspersed(false)

	rmCmd := &cobra.Command{
		Use:     "rm <名称>",
		Short:   "停止并移除指定开机自启服务",
		Example: "  gbin ps autostart rm aiusage",
		Args:    cobra.ExactArgs(1),
		ValidArgsFunction: func(_ *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
			if len(args) > 0 {
				return nil, cobra.ShellCompDirectiveNoFileComp
			}
			mgr, err := newMgr(home)
			if err != nil {
				return nil, cobra.ShellCompDirectiveNoFileComp
			}
			entries, err := mgr.List()
			if err != nil {
				return nil, cobra.ShellCompDirectiveNoFileComp
			}
			var names []string
			for _, e := range entries {
				if strings.HasPrefix(e.Name, toComplete) {
					names = append(names, e.Name)
				}
			}
			return names, cobra.ShellCompDirectiveNoFileComp
		},
		RunE: func(c *cobra.Command, args []string) error {
			mgr, err := newMgr(home)
			if err != nil {
				return err
			}
			removed, err := mgr.Remove(args[0])
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(c.OutOrStdout(), "已停止并移除开机自启服务 %s (%s)\n", removed.Name, removed.UnitFile)
			return err
		},
	}

	autostartCmd.AddCommand(listCmd, addCmd, rmCmd)
	return autostartCmd
}

func printAutostartList(mgr *daemon.AutostartManager, out io.Writer, jsonOut bool) error {
	entries, err := mgr.List()
	if err != nil {
		return err
	}

	items := make([]autostartListItem, 0, len(entries))
	for _, entry := range entries {
		items = append(items, autostartListItem{
			AutostartEntry: entry,
			Loaded:         mgr.IsLoaded(entry),
		})
	}

	if jsonOut {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(items)
	}

	if len(items) == 0 {
		_, err := fmt.Fprintln(out, "未配置任何开机自启服务")
		return err
	}

	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "名称\t状态\t保活\t命令\t日志\t配置文件")
	for _, item := range items {
		status := "已配置"
		if item.Loaded {
			status = "已加载"
		}
		keep := "否"
		if item.KeepAlive {
			keep = "是"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\tgbin %s\t%s\t%s\n",
			item.Name,
			status,
			keep,
			strings.Join(item.Args, " "),
			dashIfEmpty(item.LogFile),
			dashIfEmpty(item.UnitFile),
		)
	}
	return tw.Flush()
}

func dashIfEmpty(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
