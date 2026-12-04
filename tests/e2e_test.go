package e2e_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// 本文件编译真实二进制，在 bash/zsh/fish 真实子进程中运行端到端集成测试。
var testBinary string

func TestMain(m *testing.M) {
	root, err := filepath.Abs("..")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	dir, err := os.MkdirTemp("", "gbin-e2e-*")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	testBinary = filepath.Join(dir, "gbin")
	build := exec.Command("go", "build", "-o", testBinary, ".")
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build e2e binary: %s: %v\n", out, err)
		os.RemoveAll(dir)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// Exercise the installed executable and generated adapters, not just Go helpers.
func TestInstalledShellIntegration(t *testing.T) {
	binary := testBinary
	for _, shell := range []string{"bash", "zsh", "fish"} {
		t.Run(shell, func(t *testing.T) {
			shellPath, err := exec.LookPath(shell)
			if err != nil {
				t.Skip("shell not installed")
			}
			home := t.TempDir()
			// A newline at the end of a directory name must survive command substitution.
			target := filepath.Join(home, "target ' $(false) 空格\n")
			if err := os.Mkdir(target, 0700); err != nil {
				t.Fatal(err)
			}
			profile := filepath.Join(home, "profile")
			env := append(os.Environ(), "HOME="+home, "SHELL="+shellPath, "ZDOTDIR="+home)
			setup := exec.Command(binary, "install", "--shell", shell, "--profile", profile)
			setup.Env = env
			if out, err := setup.CombinedOutput(); err != nil {
				t.Fatalf("install: %s: %v", out, err)
			}
			script := `set -e
. "$1"
gbin scd "$2"
printf 'ROOT=%s\n' "$PWD"
cd /
scd "$2"
printf 'SHORT=%s\n' "$PWD"
scd -l 0
scd __complete set-count ''
saferm __complete ''
gbin __complete scd ''
case "$(scd --help)" in *completion*) echo "UNEXPECTED_COMPLETION"; exit 1 ;; esac
case "$(saferm --help)" in *completion*) echo "UNEXPECTED_COMPLETION"; exit 1 ;; esac
`
			flags := []string{"--noprofile", "--norc"}
			if shell == "zsh" {
				flags = []string{"-f"}
			}
			if shell == "fish" {
				flags = []string{"--no-config"}
				script = `source $argv[1]
if not gbin scd $argv[2]; exit 1; end
printf 'ROOT=%s\n' "$PWD"
cd /
if not scd $argv[2]; exit 1; end
printf 'SHORT=%s\n' "$PWD"
scd -l 0
scd __complete set-count ''
saferm __complete ''
gbin __complete scd ''
if string match -q '*completion*' (scd --help | string collect); echo "UNEXPECTED_COMPLETION"; exit 1; end
if string match -q '*completion*' (saferm --help | string collect); echo "UNEXPECTED_COMPLETION"; exit 1; end
`
			}
			args := append(flags, "-c", script)
			if shell != "fish" {
				args = append(args, "integration")
			}
			args = append(args, profile, target)
			run := exec.Command(shellPath, args...)
			run.Env = env
			var stdout, stderr bytes.Buffer
			run.Stdout, run.Stderr = &stdout, &stderr
			if err := run.Run(); err != nil {
				t.Fatalf("shell: %v\nstdout: %s\nstderr: %s", err, &stdout, &stderr)
			}
			if !strings.Contains(stdout.String(), "ROOT="+target+"\n") || !strings.Contains(stdout.String(), "SHORT="+target+"\n") {
				t.Fatalf("directory not changed: %q", stdout.String())
			}
			if strings.Contains(stderr.String(), "Error") || !strings.Contains(stderr.String(), "Completion ended") {
				t.Fatalf("completion protocol failed: %s", &stderr)
			}
			// Each jump visits once; completion must not change state.
			data, err := os.ReadFile(filepath.Join(home, ".gbin", "state", "scd.json"))
			if err != nil {
				t.Fatal(err)
			}
			var entries []struct {
				Count int `json:"count"`
			}
			if err := json.Unmarshal(data, &entries); err != nil {
				t.Fatal(err)
			}
			if len(entries) != 1 || entries[0].Count != 2 {
				t.Fatalf("completion changed history: %s", data)
			}

			// A broken user YAML must not block help, saferm, or uninstall recovery.
			cfgPath := filepath.Join(home, ".gbin_config.yml")
			if err := os.WriteFile(cfgPath, []byte("scd: ["), 0600); err != nil {
				t.Fatal(err)
			}
			help := exec.Command(binary, "scd", "--help")
			help.Env = env
			if out, err := help.CombinedOutput(); err != nil {
				t.Fatalf("help with broken YAML: %s: %v", out, err)
			}
			remove := exec.Command(binary, "uninstall")
			remove.Env = env
			if out, err := remove.CombinedOutput(); err != nil {
				t.Fatalf("uninstall: %s: %v", out, err)
			}
			if _, err := os.Stat(filepath.Join(home, ".gbin_config.yml")); err != nil {
				t.Fatal("user config removed:", err)
			}
		})
	}
}

// 使用临时 HOME 安装并在真实父 Shell 中通过 gbin alias set/rm 管理别名，验证立即生效与清理。
func TestAliasLifecycleInCurrentShell(t *testing.T) {
	binary := testBinary
	for _, shell := range []string{"bash", "zsh"} {
		t.Run(shell, func(t *testing.T) {
			sh, e := exec.LookPath(shell)
			if e != nil {
				t.Skip("shell unavailable")
			}
			home := t.TempDir()
			target := filepath.Join(home, "dir ' $() 中文")
			if err := os.Mkdir(target, 0700); err != nil {
				t.Fatal(err)
			}
			profile := filepath.Join(home, "profile")
			env := append(os.Environ(), "HOME="+home, "SHELL="+sh, "ZDOTDIR="+home)
			p := exec.Command(binary, "install", "--shell", shell, "--profile", profile)
			p.Env = env
			if out, e := p.CombinedOutput(); e != nil {
				t.Fatalf("install %s %v", out, e)
			}
			script := `set -e
. "$1"
gbin alias set s -- scd >/dev/null
gbin alias set up scd --list 10 >/dev/null
s "$2"
printf 'ALIAS=%s\n' "$PWD"
cd /
scd "$2"
printf 'SHORT=%s\n' "$PWD"
up >/dev/null
gbin alias set hop -- scd >/dev/null
gbin alias set up -- scd --query spaces >/dev/null
gbin alias set passthrough -- cat >/dev/null
gbin alias rm s >/dev/null
up >/dev/null
hop "$2"
printf 'RELOADED=%s\n' "$PWD"
if command -v s >/dev/null 2>&1; then echo STALE_ALIAS; exit 1; fi
printf 'stream-data\n' | passthrough
gbin alias list
`
			if shell == "bash" {
				script += `
complete -p hop
if ! declare -F _init_completion >/dev/null && ! declare -F _get_comp_words_by_ref >/dev/null; then
  _get_comp_words_by_ref() {
    cur="${COMP_WORDS[COMP_CWORD]}"
    prev="${COMP_WORDS[COMP_CWORD-1]-}"
    words=("${COMP_WORDS[@]}")
    cword="$COMP_CWORD"
  }
fi
COMP_WORDS=(hop set-c)
COMP_CWORD=1
_gbin_alias_hop
printf 'BASH_COMPREPLY=%s\n' "${COMPREPLY[*]}"
if complete -p s >/dev/null 2>&1; then echo STALE_COMPLETION; exit 1; fi
`
			} else if shell == "zsh" {
				script += `
printf 'ZSH_HOP_COMP=%s\n' "${_comps[hop]-}"
printf 'ZSH_PASS_COMP=%s\n' "${_comps[passthrough]-}"
if [[ -n "${_comps[s]-}" ]]; then echo STALE_COMPLETION; exit 1; fi
`
			}
			flags := []string{"--noprofile", "--norc"}
			if shell == "zsh" {
				flags = []string{"-f"}
			}
			args := append(flags, "-c", script, "alias-test", profile, target)
			p = exec.Command(sh, args...)
			p.Env = env
			out, e := p.CombinedOutput()
			if e != nil {
				t.Fatalf("shell %s %v", out, e)
			}
			wants := []string{"ALIAS=" + target, "SHORT=" + target, "RELOADED=" + target, "stream-data\n", "hop\tscd", "passthrough\tcat"}
			if shell == "bash" {
				wants = append(wants, "_gbin_alias_hop", "BASH_COMPREPLY=set-count")
			} else if shell == "zsh" {
				wants = append(wants, "ZSH_HOP_COMP=_gbin_alias_hop", "ZSH_PASS_COMP=_gbin_alias_passthrough")
			}
			for _, want := range wants {
				if !strings.Contains(string(out), want) {
					t.Fatalf("missing %q in %s", want, out)
				}
			}
			if strings.Contains(string(out), "STALE_ALIAS") || strings.Contains(string(out), "STALE_COMPLETION") {
				t.Fatalf("stale alias or completion remained after alias rm: %s", out)
			}
		})
	}
}
