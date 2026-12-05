package commands

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/zengzhifei/gbin/internal/registry"
)

func init() {
	registry.Register(registry.Spec{
		New: NewXrun,
	})
}

const (
	xrunMaxScanTokenSize = 1024 * 1024
	xrunTagItemMaxRunes  = 32
	xrunWaitDelay        = 2 * time.Second
)

type xrunOptions struct {
	concurrency int
	times       int
	file        string
	shell       bool
	timeout     time.Duration
	interval    time.Duration
	failFast    bool
	tag         bool
	quiet       bool
	noSummary   bool
	dryRun      bool
}

type xrunTask struct {
	index int
	item  string
}

type xrunOutcome int

const (
	xrunOutcomeSuccess xrunOutcome = iota
	xrunOutcomeFailed
	xrunOutcomeTimedOut
	xrunOutcomeCanceled
)

type xrunResult struct {
	outcome  xrunOutcome
	duration time.Duration
	executed bool
}

// NewXrun 创建并发重复与批量执行命令。
func NewXrun() *cobra.Command {
	opts := xrunOptions{
		concurrency: 10,
	}

	c := &cobra.Command{
		Use:   "xrun [选项] <命令> [参数...]",
		Short: "并发重复或批量执行命令",
		Long: "并发执行重复任务或批量列表任务。\n" +
			"支持通过 -n 指定重复次数，或通过 -f / 管道逐行读取输入项并发执行。\n" +
			"占位符 {} 表示当前输入项（-n 模式下为序号），{#} 始终表示从 1 开始的任务序号；\n" +
			"列表模式下若未写 {}，会自动追加到命令末尾。传入单个命令字符串或指定 -s 时走 sh -c，多参数默认直接执行。",
		Example: "  gbin xrun -c 5 -n 20 -i 200ms \"curl -sf http://localhost:8080/health\"\n" +
			"  gbin xrun -c 4 -n 10 -- echo \"任务 {#}\"\n" +
			"  cat hosts.txt | gbin xrun -c 8 --tag ssh {} uptime\n" +
			"  gbin xrun -c 4 -f urls.txt -t 5s curl -fsSL {}\n" +
			"  gbin xrun -c 4 -f hosts.txt --fail-fast ping -c 1 {}",
		Args: cobra.MinimumNArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			return runXrun(c, opts, args)
		},
	}

	// 遇到第一个非 flag 参数（即目标命令）后停止解析 xrun 自身参数，避免透传参数中的 -c/-n/-f/-t 等被误解析。
	c.Flags().SetInterspersed(false)
	c.Flags().IntVarP(&opts.concurrency, "concurrency", "c", 10, "最大并发数")
	c.Flags().IntVarP(&opts.times, "times", "n", 0, "重复执行次数（与 -f / 管道互斥）")
	c.Flags().StringVarP(&opts.file, "file", "f", "", "从文件逐行读取输入项（- 表示标准输入）")
	c.Flags().BoolVarP(&opts.shell, "shell", "s", false, "强制通过 sh -c 执行命令")
	c.Flags().DurationVarP(&opts.timeout, "timeout", "t", 0, "单次任务超时时间（如 5s、1m，0 表示不限）")
	c.Flags().DurationVarP(&opts.interval, "interval", "i", 0, "相邻任务启动的最小时间间隔（如 200ms、1s，0 表示不限）")
	c.Flags().BoolVar(&opts.failFast, "fail-fast", false, "任一任务失败后立即取消其余未完成任务")
	c.Flags().BoolVar(&opts.tag, "tag", false, "为每行输出添加任务标识前缀")
	c.Flags().BoolVarP(&opts.quiet, "quiet", "q", false, "静默模式，不打印子命令输出")
	c.Flags().BoolVar(&opts.noSummary, "no-summary", false, "不打印结束统计汇总")
	c.Flags().BoolVar(&opts.dryRun, "dry-run", false, "仅打印展开后的执行计划，不实际执行")

	return c
}

func runXrun(c *cobra.Command, opts xrunOptions, args []string) error {
	if err := validateXrunOptions(opts); err != nil {
		return err
	}

	tasks, isListMode, err := loadXrunTasks(c, opts)
	if err != nil {
		return err
	}
	if len(tasks) == 0 {
		if !opts.noSummary {
			_, _ = fmt.Fprintln(c.ErrOrStderr(), "没有可执行的任务")
		}
		return nil
	}

	useShell := opts.shell || len(args) == 1
	hasItemPlaceholder := containsItemPlaceholder(args)

	if opts.dryRun {
		return printXrunDryRun(c.OutOrStdout(), tasks, args, isListMode, useShell, hasItemPlaceholder)
	}

	baseCtx := c.Context()
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	sigCtx, stopSig := signal.NotifyContext(baseCtx, os.Interrupt, syscall.SIGTERM)
	defer stopSig()

	workCtx, cancelWork := context.WithCancel(sigCtx)
	defer cancelWork()

	workerCount := opts.concurrency
	if workerCount > len(tasks) {
		workerCount = len(tasks)
	}

	results := make([]xrunResult, len(tasks))
	var nextIdx atomic.Int64
	var paceMu sync.Mutex
	var lastStart time.Time
	var outMu sync.Mutex
	var wg sync.WaitGroup

	waitPace := func(ctx context.Context) bool {
		if opts.interval <= 0 {
			return ctx.Err() == nil
		}
		paceMu.Lock()
		defer paceMu.Unlock()
		if ctx.Err() != nil {
			return false
		}
		if !lastStart.IsZero() {
			if wait := opts.interval - time.Since(lastStart); wait > 0 {
				timer := time.NewTimer(wait)
				select {
				case <-ctx.Done():
					timer.Stop()
					return false
				case <-timer.C:
				}
			}
		}
		lastStart = time.Now()
		return true
	}

	wallStart := time.Now()
	for w := 0; w < workerCount; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				idx := int(nextIdx.Add(1) - 1)
				if idx >= len(tasks) {
					return
				}
				task := tasks[idx]
				if !waitPace(workCtx) {
					results[idx] = xrunResult{outcome: xrunOutcomeCanceled}
					continue
				}

				res, stdoutBuf, stderrBuf := executeXrunTask(workCtx, opts.timeout, task, args, isListMode, useShell, hasItemPlaceholder)
				results[idx] = res

				if res.outcome == xrunOutcomeFailed || res.outcome == xrunOutcomeTimedOut {
					if opts.failFast {
						cancelWork()
					}
				}

				if !opts.quiet && (stdoutBuf.Len() > 0 || stderrBuf.Len() > 0) {
					tagPrefix := ""
					if opts.tag {
						tagPrefix = formatXrunTag(task, isListMode)
					}
					outMu.Lock()
					if stdoutBuf.Len() > 0 {
						_ = writeXrunOutput(c.OutOrStdout(), stdoutBuf.Bytes(), tagPrefix)
					}
					if stderrBuf.Len() > 0 {
						_ = writeXrunOutput(c.ErrOrStderr(), stderrBuf.Bytes(), tagPrefix)
					}
					outMu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	wallElapsed := time.Since(wallStart)

	var succeeded, failed, timedOut, canceled int
	var durations []time.Duration
	for _, r := range results {
		if r.executed {
			durations = append(durations, r.duration)
		}
		switch r.outcome {
		case xrunOutcomeSuccess:
			succeeded++
		case xrunOutcomeFailed:
			failed++
		case xrunOutcomeTimedOut:
			timedOut++
		case xrunOutcomeCanceled:
			canceled++
		}
	}

	if !opts.noSummary {
		printXrunSummary(c.ErrOrStderr(), len(tasks), succeeded, failed, timedOut, canceled, wallElapsed, durations)
	}

	if failed+timedOut > 0 {
		return fmt.Errorf("%d/%d 个任务执行失败", failed+timedOut, len(tasks))
	}
	if sigCtx.Err() != nil {
		return fmt.Errorf("已中断执行（完成 %d/%d 个任务）", succeeded, len(tasks))
	}
	return nil
}

func validateXrunOptions(opts xrunOptions) error {
	if opts.concurrency < 1 {
		return fmt.Errorf("并发数必须大于等于 1，当前为 %d", opts.concurrency)
	}
	if opts.times < 0 {
		return fmt.Errorf("重复次数不能为负数，当前为 %d", opts.times)
	}
	if opts.timeout < 0 {
		return fmt.Errorf("超时时间不能为负数，当前为 %s", opts.timeout)
	}
	if opts.interval < 0 {
		return fmt.Errorf("时间间隔不能为负数，当前为 %s", opts.interval)
	}
	if opts.times > 0 && opts.file != "" {
		return fmt.Errorf("-n/--times 与 -f/--file 不能同时使用")
	}
	return nil
}

func loadXrunTasks(c *cobra.Command, opts xrunOptions) ([]xrunTask, bool, error) {
	if opts.times > 0 {
		tasks := make([]xrunTask, opts.times)
		for i := 0; i < opts.times; i++ {
			idx := i + 1
			tasks[i] = xrunTask{
				index: idx,
				item:  strconv.Itoa(idx),
			}
		}
		return tasks, false, nil
	}

	var reader io.Reader
	if opts.file != "" {
		if opts.file == "-" {
			reader = c.InOrStdin()
		} else {
			f, err := os.Open(opts.file)
			if err != nil {
				return nil, true, fmt.Errorf("打开输入文件 %s 失败: %w", opts.file, err)
			}
			defer func() { _ = f.Close() }()
			reader = f
		}
	} else {
		in := c.InOrStdin()
		if f, ok := in.(*os.File); ok {
			fi, err := f.Stat()
			if err != nil {
				return nil, true, fmt.Errorf("检查标准输入失败: %w", err)
			}
			if fi.Mode()&os.ModeCharDevice != 0 {
				return nil, true, fmt.Errorf("请通过 -n 指定重复次数，或通过 -f / 管道提供输入列表")
			}
		}
		reader = in
	}

	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 0, 64*1024), xrunMaxScanTokenSize)

	var tasks []xrunTask
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		tasks = append(tasks, xrunTask{
			index: len(tasks) + 1,
			item:  line,
		})
	}
	if err := scanner.Err(); err != nil {
		return nil, true, fmt.Errorf("读取输入列表失败: %w", err)
	}
	return tasks, true, nil
}

func containsItemPlaceholder(args []string) bool {
	for _, arg := range args {
		if strings.Contains(arg, "{}") {
			return true
		}
	}
	return false
}

func expandXrunCommand(task xrunTask, args []string, isListMode, useShell, hasItemPlaceholder bool) (string, []string) {
	replacer := strings.NewReplacer(
		"{#}", strconv.Itoa(task.index),
		"{}", task.item,
	)

	if useShell {
		cmdLine := replacer.Replace(strings.Join(args, " "))
		if isListMode && !hasItemPlaceholder {
			cmdLine += " " + xrunShellQuote(task.item)
		}
		return "sh", []string{"-c", cmdLine}
	}

	expanded := make([]string, len(args))
	for i, arg := range args {
		expanded[i] = replacer.Replace(arg)
	}
	if isListMode && !hasItemPlaceholder {
		expanded = append(expanded, task.item)
	}
	return expanded[0], expanded[1:]
}

func xrunShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func printXrunDryRun(w io.Writer, tasks []xrunTask, args []string, isListMode, useShell, hasItemPlaceholder bool) error {
	for _, task := range tasks {
		prog, cmdArgs := expandXrunCommand(task, args, isListMode, useShell, hasItemPlaceholder)
		if useShell && len(cmdArgs) == 2 && cmdArgs[0] == "-c" {
			if _, err := fmt.Fprintf(w, "[#%d] %s -c %q\n", task.index, prog, cmdArgs[1]); err != nil {
				return err
			}
			continue
		}
		parts := append([]string{prog}, cmdArgs...)
		if _, err := fmt.Fprintf(w, "[#%d] %s\n", task.index, strings.Join(parts, " ")); err != nil {
			return err
		}
	}
	return nil
}

func executeXrunTask(
	workCtx context.Context,
	timeout time.Duration,
	task xrunTask,
	args []string,
	isListMode, useShell, hasItemPlaceholder bool,
) (xrunResult, *bytes.Buffer, *bytes.Buffer) {
	taskCtx := workCtx
	var cancel context.CancelFunc
	if timeout > 0 {
		taskCtx, cancel = context.WithTimeout(workCtx, timeout)
		defer cancel()
	}

	prog, cmdArgs := expandXrunCommand(task, args, isListMode, useShell, hasItemPlaceholder)
	proc := exec.CommandContext(taskCtx, prog, cmdArgs...)
	// 让每个子任务拥有独立进程组，超时或取消时可清理整棵子进程树（含 sh -c 派生的后台孙进程）。
	proc.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	proc.Cancel = func() error {
		if proc.Process == nil {
			return nil
		}
		err := syscall.Kill(-proc.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	proc.WaitDelay = xrunWaitDelay

	var stdoutBuf, stderrBuf bytes.Buffer
	proc.Stdout = &stdoutBuf
	proc.Stderr = &stderrBuf

	start := time.Now()
	err := proc.Run()
	elapsed := time.Since(start)

	if err == nil {
		return xrunResult{
			outcome:  xrunOutcomeSuccess,
			duration: elapsed,
			executed: true,
		}, &stdoutBuf, &stderrBuf
	}

	outcome := xrunOutcomeFailed
	if timeout > 0 && errors.Is(taskCtx.Err(), context.DeadlineExceeded) && workCtx.Err() == nil {
		outcome = xrunOutcomeTimedOut
	} else if workCtx.Err() != nil {
		outcome = xrunOutcomeCanceled
	}

	return xrunResult{
		outcome:  outcome,
		duration: elapsed,
		executed: true,
	}, &stdoutBuf, &stderrBuf
}

func formatXrunTag(task xrunTask, isListMode bool) string {
	if !isListMode {
		return fmt.Sprintf("[#%d] ", task.index)
	}
	return fmt.Sprintf("[#%d %s] ", task.index, truncateRunes(task.item, xrunTagItemMaxRunes))
}

func truncateRunes(s string, maxRunes int) string {
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	var b strings.Builder
	count := 0
	for _, r := range s {
		if count >= maxRunes {
			b.WriteString("...")
			break
		}
		b.WriteRune(r)
		count++
	}
	return b.String()
}

func writeXrunOutput(w io.Writer, data []byte, prefix string) error {
	if len(data) == 0 {
		return nil
	}
	if prefix == "" {
		if _, err := w.Write(data); err != nil {
			return err
		}
		if data[len(data)-1] != '\n' {
			_, err := w.Write([]byte("\n"))
			return err
		}
		return nil
	}

	var buf bytes.Buffer
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	for _, line := range lines {
		buf.WriteString(prefix)
		buf.WriteString(line)
		buf.WriteByte('\n')
	}
	_, err := w.Write(buf.Bytes())
	return err
}

func printXrunSummary(
	w io.Writer,
	total, succeeded, failed, timedOut, canceled int,
	wallElapsed time.Duration,
	durations []time.Duration,
) {
	parts := []string{
		fmt.Sprintf("共 %d 个", total),
		fmt.Sprintf("成功 %d", succeeded),
		fmt.Sprintf("失败 %d", failed),
	}
	if timedOut > 0 {
		parts = append(parts, fmt.Sprintf("超时 %d", timedOut))
	}
	if canceled > 0 {
		parts = append(parts, fmt.Sprintf("取消 %d", canceled))
	}
	parts = append(parts, fmt.Sprintf("总耗时 %s", formatXrunDuration(wallElapsed)))

	_, _ = fmt.Fprintf(w, "执行汇总: %s\n", strings.Join(parts, "，"))

	if len(durations) == 0 {
		return
	}
	sorted := make([]time.Duration, len(durations))
	copy(sorted, durations)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })

	var sum time.Duration
	for _, d := range sorted {
		sum += d
	}
	avg := sum / time.Duration(len(sorted))
	p95Idx := (len(sorted)*95+99)/100 - 1
	if p95Idx < 0 {
		p95Idx = 0
	}
	if p95Idx >= len(sorted) {
		p95Idx = len(sorted) - 1
	}

	_, _ = fmt.Fprintf(
		w,
		"单次耗时: 最小 %s / 平均 %s / P95 %s / 最大 %s\n",
		formatXrunDuration(sorted[0]),
		formatXrunDuration(avg),
		formatXrunDuration(sorted[p95Idx]),
		formatXrunDuration(sorted[len(sorted)-1]),
	)
}

func formatXrunDuration(d time.Duration) string {
	switch {
	case d < time.Millisecond:
		return d.Round(time.Microsecond).String()
	case d < time.Second:
		return d.Round(time.Millisecond).String()
	default:
		return d.Round(10 * time.Millisecond).String()
	}
}
