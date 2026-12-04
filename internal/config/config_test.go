package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

func TestLoadMissingAndEmptyConfig(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.yml")
	sections, err := LoadRaw(missing)
	if err != nil {
		t.Fatalf("missing file returned error: %v", err)
	}
	if len(sections) != 0 {
		t.Fatalf("expected empty sections, got %+v", sections)
	}

	empty := filepath.Join(dir, "empty.yml")
	if err := os.WriteFile(empty, []byte("# comment only\n"), 0600); err != nil {
		t.Fatal(err)
	}
	sections, err = LoadRaw(empty)
	if err != nil {
		t.Fatalf("empty file returned error: %v", err)
	}
	out, err := FormatYAML(sections)
	if err != nil || string(out) != "{}\n" {
		t.Fatalf("FormatYAML empty: %q %v", string(out), err)
	}

	var scdCfg struct {
		HistoryFile string `yaml:"history_file"`
	}
	if err := LoadSectionFrom(missing, "scd", &scdCfg); err != nil {
		t.Fatalf("missing section returned error: %v", err)
	}
	if scdCfg.HistoryFile != "" {
		t.Fatalf("expected zero value for missing section, got %+v", scdCfg)
	}
}

func TestLoadSectionPreservesCaseAndDotsAndReloads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yml")
	content := `scd:
  history_file: /tmp/custom.json
runcmd:
  k8s.Logs: [kubectl, logs, "{}"]
`
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}

	var scdCfg struct {
		HistoryFile string `yaml:"history_file"`
	}
	if err := LoadSectionFrom(path, "scd", &scdCfg); err != nil {
		t.Fatal(err)
	}
	if scdCfg.HistoryFile != "/tmp/custom.json" {
		t.Fatalf("history_file = %q", scdCfg.HistoryFile)
	}

	var tasks map[string]yaml.Node
	if err := LoadSectionFrom(path, "runcmd", &tasks); err != nil {
		t.Fatal(err)
	}
	if _, ok := tasks["k8s.Logs"]; !ok {
		t.Fatalf("expected exact key k8s.Logs preserved, got %#v", tasks)
	}

	raw, err := LoadRaw(path)
	if err != nil {
		t.Fatal(err)
	}
	formatted, err := FormatYAML(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(formatted), "k8s.Logs:") || !strings.Contains(string(formatted), "/tmp/custom.json") {
		t.Fatalf("unexpected formatted YAML:\n%s", string(formatted))
	}

	// Verify user file is untouched and updates are visible immediately on re-Load.
	if err := os.WriteFile(path, []byte("scd:\n  history_file: /tmp/two.json\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var scdCfg2 struct {
		HistoryFile string `yaml:"history_file"`
	}
	if err := LoadSectionFrom(path, "scd", &scdCfg2); err != nil || scdCfg2.HistoryFile != "/tmp/two.json" {
		t.Fatalf("reload failed: %+v %v", scdCfg2, err)
	}
}

func TestLoadRejectsInvalidYAMLAndSectionTypes(t *testing.T) {
	cases := []struct {
		name    string
		yaml    string
		section string
	}{
		{"syntax", "scd: [", "scd"},
		{"top-level-list", "- one\n- two\n", "scd"},
		{"section-type-mismatch", "scd: [not, a, map]\n", "scd"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yml")
			if err := os.WriteFile(path, []byte(tc.yaml), 0600); err != nil {
				t.Fatal(err)
			}
			var target struct {
				HistoryFile string `yaml:"history_file"`
			}
			if err := LoadSectionFrom(path, tc.section, &target); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}
