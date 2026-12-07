package config

import (
	"os"
	"path/filepath"
	"testing"
)

// The chain is step → workflow → config dir: the agent and runner rungs of
// ResolveWorkingDir are deliberately absent, so a runner's working_dir must
// never leak into a script step.
func TestResolveScriptWorkingDir_Precedence(t *testing.T) {
	cfg := wdConfig("/cfg")

	if got := cfg.ResolveScriptWorkingDir("/wf/dir", "/step/dir"); got != "/step/dir" {
		t.Errorf("step dir = %q, want /step/dir", got)
	}
	if got := cfg.ResolveScriptWorkingDir("/wf/dir", ""); got != "/wf/dir" {
		t.Errorf("workflow dir = %q, want /wf/dir", got)
	}
	if got := cfg.ResolveScriptWorkingDir("", ""); got != "/cfg" {
		t.Errorf("default = %q, want the config dir /cfg (never the runner's /runner/dir)", got)
	}
	if got := cfg.ResolveScriptWorkingDir("", ""); got == "/" {
		t.Error("ResolveScriptWorkingDir must never fall back to the filesystem root")
	}
}

func TestResolveScriptWorkingDir_RelativeResolvedAgainstConfigDir(t *testing.T) {
	cfg := wdConfig("/home/dev/project/.apiary")

	if got := cfg.ResolveScriptWorkingDir("", "../src"); got != "/home/dev/project/src" {
		t.Errorf("step relative dir = %q, want /home/dev/project/src", got)
	}
	if got := cfg.ResolveScriptWorkingDir("worktrees/main", ""); got != "/home/dev/project/.apiary/worktrees/main" {
		t.Errorf("workflow relative dir = %q, want the config dir joined", got)
	}
}

func TestResolveScriptWorkingDir_ExpandsTilde(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory in this environment")
	}
	cfg := wdConfig("/cfg")

	want := filepath.Join(home, "code", "apiary")
	if got := cfg.ResolveScriptWorkingDir("", "~/code/apiary"); got != want {
		t.Errorf("ResolveScriptWorkingDir = %q, want %q", got, want)
	}
	if got := cfg.ResolveScriptWorkingDir("~", ""); got != filepath.Clean(home) {
		t.Errorf("bare ~ = %q, want %q", got, home)
	}
}
