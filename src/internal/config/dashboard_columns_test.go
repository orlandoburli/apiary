package config

import (
	"os"
	"path/filepath"
	"testing"
)

// settings.dashboard.columns is read by the dashboard, so the shape an operator
// writes has to survive parsing: a per-column width that is distinguishable
// from an absent one, an explicit hidden flag, and a name the dashboard does
// not know — which must parse rather than fail the whole config.
func TestDashboardColumnsYAMLParses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "apiary.yaml")
	raw := `version: "1"
settings:
  dashboard:
    default_view: list
    columns:
      number: {width: 10}
      title:  {width: 40}
      step:   {hidden: true}
      status: {width: 20}
      when:   {width: 11}
      bogus:  {width: 5}
`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}

	cols := cfg.Settings.Dashboard.Columns
	if len(cols) != 6 {
		t.Fatalf("parsed %d columns, want 6: %+v", len(cols), cols)
	}
	if cfg.Settings.Dashboard.DefaultView != "list" {
		t.Errorf("default_view = %q, want it untouched by the new setting", cfg.Settings.Dashboard.DefaultView)
	}

	status := cols["status"]
	if status.Width == nil || *status.Width != 20 {
		t.Errorf("status width = %v, want 20", status.Width)
	}
	if status.Hidden {
		t.Error("status should not be hidden")
	}

	step := cols["step"]
	if step.Width != nil {
		t.Errorf("step width = %v, want nil: an entry that only hides a column sets no width", *step.Width)
	}
	if !step.Hidden {
		t.Error("step should be hidden")
	}

	// An unknown name parses — the dashboard is what ignores it — and must not
	// make the config invalid, or a typo would stop the daemon.
	if _, ok := cols["bogus"]; !ok {
		t.Error("an unknown column name should parse; the dashboard ignores it")
	}
	if errs := cfg.Validate(); len(errs) != 0 {
		t.Fatalf("an unknown column name must not fail validation, got: %v", errs)
	}
}

// An explicit zero is a width the operator wrote, and means "hide this column".
// It must stay distinguishable from a column that was never mentioned.
func TestDashboardColumnsZeroWidthIsExplicit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "apiary.yaml")
	raw := `version: "1"
settings:
  dashboard:
    columns:
      when: {width: 0}
`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	when := cfg.Settings.Dashboard.Columns["when"]
	if when.Width == nil {
		t.Fatal("an explicit width: 0 must parse as a width, not as an absent one")
	}
	if *when.Width != 0 {
		t.Errorf("width = %d, want 0", *when.Width)
	}

	// Nothing configured at all leaves the map nil, which is what the dashboard
	// reads as "the built-in layout".
	if cfg := LoadDefaults(); cfg.Settings.Dashboard.Columns != nil {
		t.Errorf("default columns = %+v, want nil", cfg.Settings.Dashboard.Columns)
	}
}
