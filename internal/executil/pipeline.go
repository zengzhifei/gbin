package executil

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"

	"github.com/spf13/cobra"
)

// pipelineWriter 串行化各进程的诊断输出；调用方的 Writer 不一定支持并发写入。
// stdout 和 stderr 共用同一把锁，因此即使两者指向同一个缓冲区也不会出现数据竞争。
type pipelineWriter struct {
	mu  *sync.Mutex
	dst io.Writer
}

func (w pipelineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.dst.Write(p)
}

// RunPipeline 通过操作系统管道流式连接 argv，不启动 Shell，也不把全部输出存入内存。
// 任一程序启动或执行失败都会取消其余程序，并等待已启动的进程退出，避免留下孤儿进程。
func RunPipeline(cmd *cobra.Command, stages [][]string) error {
	if len(stages) == 0 {
		return fmt.Errorf("管道不能为空")
	}
	ctx, cancel := context.WithCancel(cmd.Context())
	defer cancel()
	var mu sync.Mutex
	processes := make([]*exec.Cmd, len(stages))
	var pipes []*os.File
	// 父进程必须关闭自己持有的管道两端，接收方才能在生产者结束时读到 EOF。
	closePipes := func() {
		for _, p := range pipes {
			_ = p.Close()
		}
	}
	defer closePipes()
	var stderr io.Writer = pipelineWriter{&mu, cmd.ErrOrStderr()}
	if _, ok := cmd.ErrOrStderr().(*os.File); ok {
		stderr = cmd.ErrOrStderr()
	}
	for i, argv := range stages {
		if len(argv) == 0 || argv[0] == "" {
			return fmt.Errorf("管道第 %d 段缺少程序名", i+1)
		}
		p := exec.CommandContext(ctx, argv[0], argv[1:]...)
		p.Stderr = stderr
		processes[i] = p
	}
	processes[0].Stdin = cmd.InOrStdin()
	if _, ok := cmd.OutOrStdout().(*os.File); ok {
		processes[len(processes)-1].Stdout = cmd.OutOrStdout()
	} else {
		processes[len(processes)-1].Stdout = pipelineWriter{&mu, cmd.OutOrStdout()}
	}
	for i := 0; i < len(processes)-1; i++ {
		read, write, err := os.Pipe()
		if err != nil {
			return err
		}
		pipes = append(pipes, read, write)
		processes[i].Stdout = write
		processes[i+1].Stdin = read
	}
	for i, p := range processes {
		if err := p.Start(); err != nil {
			cancel()
			closePipes()
			// Start 失败的程序不能 Wait；只回收此前已经成功启动的程序。
			for _, started := range processes[:i] {
				_ = started.Wait()
			}
			return fmt.Errorf("启动管道第 %d 段 %s: %w", i+1, stages[i][0], err)
		}
	}
	closePipes()
	// 同时等待各段，才能及时发现任意位置的失败并取消其他段，而不被慢进程挡住。
	results := make(chan error, len(processes))
	for i, p := range processes {
		go func() {
			err := p.Wait()
			if err != nil {
				err = fmt.Errorf("管道第 %d 段 %s: %w", i+1, stages[i][0], err)
			}
			results <- err
		}()
	}
	var first error
	for range processes {
		if err := <-results; err != nil && first == nil {
			first = err
			cancel()
		}
	}
	if err := cmd.Context().Err(); err != nil {
		return err
	}
	return first
}
