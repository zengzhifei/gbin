package commands_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"

	"github.com/zengzhifei/gbin/commands"
)

func runRuncmd(t *testing.T, c *cobra.Command, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	c.SetIn(strings.NewReader(""))
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage = true
	c.SilenceErrors = true
	c.SetArgs(args)
	err := c.Execute()
	return out.String(), err
}

func writeUserConfig(t *testing.T, runcmdCfg map[string]any) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	data, err := yaml.Marshal(map[string]any{"runcmd": runcmdCfg})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".gbin_config.yml"), data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestTaskInterpolationDotsCaseAndList(t *testing.T) {
	writeUserConfig(t, map[string]any{
		"demo":        []any{[]string{"program", "prefix-{}-suffix", "{}"}, []string{"other", "{}"}},
		"k8s.GetLogs": []string{"echo", "at-{}", "end"},
	})
	values := []string{"space ' $()", "{}", "last"}
	out, err := runRuncmd(t, commands.NewRuncmd(), append([]string{"--dry-run", "demo"}, values...)...)
	if err != nil {
		t.Fatal(err)
	}
	var got [][]string
	if err = json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	want := [][]string{{"program", "prefix-space ' $()-suffix", "{}"}, {"other", "last"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
	for _, bad := range [][]string{{"one"}, {"1", "2", "3", "4"}} {
		if _, err = runRuncmd(t, commands.NewRuncmd(), append([]string{"--dry-run", "demo"}, bad...)...); err == nil {
			t.Fatal("bad arity accepted")
		}
	}

	// 验证任务名中的点号和大小写被完整保留
	out, err = runRuncmd(t, commands.NewRuncmd(), "--dry-run", "k8s.GetLogs", "x y")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, [][]string{{"echo", "at-x y", "end"}}) {
		t.Fatalf("single step %v", got)
	}

	// 验证 runcmd list
	listOut, err := runRuncmd(t, commands.NewRuncmd(), "list")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(listOut, "demo\tprogram") || !strings.Contains(listOut, "k8s.GetLogs\techo at-{} end") {
		t.Fatalf("unexpected list output:\n%s", listOut)
	}
}

func TestTaskValidatesBeforeExecution(t *testing.T) {
	t.Setenv("GBIN_TEST_CHILD", "1")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "executed")
	writeUserConfig(t, map[string]any{
		"demo": []any{[]string{binary, "-test.run=^TestCommandChildProcess$", "--", "--record", marker}, []string{"other", "{}"}},
	})
	if _, err = runRuncmd(t, commands.NewRuncmd(), "demo"); err == nil || !strings.Contains(err.Error(), "not enough values") {
		t.Fatalf("expected preflight arity error: %v", err)
	}
	if _, err = os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("first step executed before validation: %v", err)
	}
}

func TestTaskNativePipeline(t *testing.T) {
	t.Setenv("GBIN_TEST_CHILD", "1")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := func(args ...string) []string {
		return append([]string{binary, "-test.run=^TestCommandChildProcess$", "--"}, args...)
	}
	writeUserConfig(t, map[string]any{
		"demo":  map[string]any{"pipeline": []any{child("{}"), child("--copy")}},
		"large": map[string]any{"pipeline": []any{child("--large"), child("--copy"), child("--copy")}},
		"mixed": []any{map[string]any{"pipeline": []any{child("{}"), child("--copy")}}, child("{}")},
	})

	payload := "空格 ' $(literal) | {}"
	out, err := runRuncmd(t, commands.NewRuncmd(), "demo", payload)
	if err != nil || out != payload {
		t.Fatalf("pipeline output %q, error %v", out, err)
	}
	out, err = runRuncmd(t, commands.NewRuncmd(), "--dry-run", "demo", payload)
	if err != nil || !strings.Contains(out, "pipeline") {
		t.Fatalf("pipeline preview %q %v", out, err)
	}
	out, err = runRuncmd(t, commands.NewRuncmd(), "large")
	if err != nil || out != strings.Repeat("管道数据|", 131072) {
		t.Fatalf("large pipeline length %d %v", len(out), err)
	}
	out, err = runRuncmd(t, commands.NewRuncmd(), "mixed", "first|", "second")
	if err != nil || out != "first|second" {
		t.Fatalf("mixed %q %v", out, err)
	}
}

func TestTaskPipelineFailureAndCancellation(t *testing.T) {
	t.Setenv("GBIN_TEST_CHILD", "1")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := func(arg string) []string { return []string{binary, "-test.run=^TestCommandChildProcess$", "--", arg} }
	for _, failed := range [][]string{child("--fail"), {filepath.Join(t.TempDir(), "missing-program")}} {
		marker := filepath.Join(t.TempDir(), "should-not-exist")
		writeUserConfig(t, map[string]any{
			"demo": []any{map[string]any{"pipeline": []any{child("--wait"), failed}}, []string{binary, "-test.run=^TestCommandChildProcess$", "--", "--record", marker}},
		})
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		c := commands.NewRuncmd()
		c.SetContext(ctx)
		start := time.Now()
		_, err := runRuncmd(t, c, "demo")
		cancel()
		if err == nil || time.Since(start) >= 3*time.Second {
			t.Fatalf("pipeline not cancelled promptly: %v", err)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("later step executed: %v", err)
		}
	}
	writeUserConfig(t, map[string]any{
		"wait": map[string]any{"pipeline": []any{child("--wait"), child("--copy")}},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	c := commands.NewRuncmd()
	c.SetContext(ctx)
	if _, err := runRuncmd(t, c, "wait"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cancellation: %v", err)
	}
}

func TestTaskRejectsInvalidPipelineBeforeExecution(t *testing.T) {
	t.Setenv("GBIN_TEST_CHILD", "1")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "unexpected")
	first := []string{binary, "-test.run=^TestCommandChildProcess$", "--", "--record", marker}
	for _, invalid := range []any{
		map[string]any{"pipeline": []any{[]string{"only-one"}}},
		map[string]any{"pipeline": []any{[]string{"a"}, []any{"b", 1}}},
		map[string]any{"pipeline": []any{[]string{"a"}, []string{""}}},
		map[string]any{"pipeline": []any{[]string{"a"}, []string{"{}"}}},
		map[string]any{"pipeline": []any{[]string{"a"}, []string{"b"}}, "typo": true},
	} {
		writeUserConfig(t, map[string]any{"demo": []any{first, invalid}})
		if _, err := runRuncmd(t, commands.NewRuncmd(), "demo"); err == nil {
			t.Fatalf("invalid plan accepted: %v", invalid)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("execution before validation: %v", err)
		}
	}
}

// TestCommandChildProcess 是 runcmd 原生管道和进程取消测试使用的真实子进程入口。
func TestCommandChildProcess(t *testing.T) {
	if os.Getenv("GBIN_TEST_CHILD") != "1" {
		return
	}
	var args []string
	for i, arg := range os.Args {
		if arg == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	if len(args) == 0 {
		os.Exit(1)
	}
	switch args[0] {
	case "--record":
		if len(args) < 2 {
			os.Exit(1)
		}
		if err := os.WriteFile(args[1], []byte("ok"), 0600); err != nil {
			os.Exit(1)
		}
	case "--copy":
		if _, err := io.Copy(os.Stdout, os.Stdin); err != nil {
			os.Exit(1)
		}
	case "--large":
		if _, err := os.Stdout.WriteString(strings.Repeat("管道数据|", 131072)); err != nil {
			os.Exit(1)
		}
	case "--fail":
		os.Exit(2)
	case "--wait":
		time.Sleep(10 * time.Second)
	default:
		if _, err := os.Stdout.WriteString(strings.Join(args, "")); err != nil {
			os.Exit(1)
		}
	}
	os.Exit(0)
}
