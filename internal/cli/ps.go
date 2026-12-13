package cli

import (
	"encoding/json"
	"fmt"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/zengzhifei/gbin/internal/daemon"
)

// Ps 返回查看与管理全部运行中 gbin 服务的框架管理命令。
func Ps(home string) *cobra.Command {
	var (
		jsonOut bool
		stopPID int
		stopAll bool
	)

	cmd := &cobra.Command{
		Use:   "ps",
		Short: "查看或停止所有运行中的 gbin 服务（含前台与后台）",
		Example: "  gbin ps                 # 查看所有运行中的 gbin 服务\n" +
			"  gbin ps --json          # 以 JSON 格式输出运行中的服务列表\n" +
			"  gbin ps --stop 12345    # 按 PID 停止指定 gbin 服务\n" +
			"  gbin ps --stop-all      # 停止全部运行中的 gbin 服务",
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

	return cmd
}

func dashIfEmpty(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
