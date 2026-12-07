package config

import (
	"os"
	"path/filepath"
	"testing"
)

// A script step's command is shell text, so the loader must leave it
// byte-for-byte alone.
//
// Expansion would resolve a `$VAR` against the DAEMON's environment at load
// time, so `run: echo "$BRANCH"` would print the daemon's BRANCH — or nothing
// — instead of the step's own env value, and a `$3` or `$$` in the command
// would be blanked into nonsense. The script's own shell does the
// substitution, at the right moment, in the script's environment.
func TestRunFieldSurvivesEnvExpansion(t *testing.T) {
	t.Setenv("APIARY_TEST_TOKEN", "secret123")

	dir := t.TempDir()
	path := filepath.Join(dir, "apiary.yaml")
	body := `version: "1"
workflows:
  - id: wf
    steps:
      - id: build
        type: script
        run: echo "$BRANCH" $APIARY_TEST_TOKEN ${APIARY_TEST_TOKEN} $3 $$ $HOME
        timeout: 10m
`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	want := `echo "$BRANCH" $APIARY_TEST_TOKEN ${APIARY_TEST_TOKEN} $3 $$ $HOME`
	got := cfg.Workflows[0].Steps[0].Run
	if got != want {
		t.Errorf("run after load = %q, want %q (the command must reach the shell untouched)", got, want)
	}
}

// The protection is scoped to `run`: everything else keeps its expansion, so
// source credentials and URLs still resolve from the daemon's environment.
func TestRunProtectionDoesNotLeakToOtherScalars(t *testing.T) {
	t.Setenv("APIARY_TEST_TOKEN", "secret123")

	dir := t.TempDir()
	path := filepath.Join(dir, "apiary.yaml")
	body := `version: "1"
sources:
  - id: src
    type: github
    config:
      repo: o/r
      api_key: ${APIARY_TEST_TOKEN}
workflows:
  - id: wf
    steps:
      - id: build
        type: script
        run: echo hi
        timeout: 10m
`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	if got := cfg.Sources[0].Config["api_key"]; got != "secret123" {
		t.Errorf("source api_key = %v, want the expanded value (only `run` is protected)", got)
	}
}
