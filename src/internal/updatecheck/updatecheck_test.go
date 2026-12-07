package updatecheck

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The comparison is the rule the CLI's stderr notice and the dashboard's footer
// line both obey, so a case that surprises here surprises in both places at once
// — which is the point of having one rule.
func TestNewerAvailable(t *testing.T) {
	tests := []struct {
		current string
		latest  string
		want    bool
	}{
		{"0.3.0", "0.4.0", true},
		{"0.3.0", "0.3.0", false},
		{"0.4.0", "0.3.0", false},
		{"0.1.0-dev", "0.1.0", true}, // dev prerelease sorts below the release
		{"0.3.0", "", false},         // nothing cached means nothing to say
		{"not-a-version", "0.4.0", false},
		{"0.3.0", "not-a-version", false},
		{"0.3.0", "v0.4.0", true}, // tolerate a v prefix
	}
	for _, tt := range tests {
		if got := NewerAvailable(tt.current, tt.latest); got != tt.want {
			t.Errorf("NewerAvailable(%q, %q) = %v, want %v", tt.current, tt.latest, got, tt.want)
		}
	}
}

// The cache is written by the CLI and read by whoever wants to know, so the
// round trip has to survive the directory not existing yet.
func TestStateRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "update-check.json")

	// Missing file → zero state (stale, triggers a refresh).
	state := Load(path)
	if !state.CheckedAt.IsZero() || state.Latest != "" {
		t.Fatalf("expected zero state for missing file, got %+v", state)
	}

	want := State{CheckedAt: time.Now().Truncate(time.Second), Latest: "0.4.0"}
	Save(path, want)

	got := Load(path)
	if !got.CheckedAt.Equal(want.CheckedAt) || got.Latest != want.Latest {
		t.Errorf("round trip mismatch: got %+v, want %+v", got, want)
	}
}

// A cache that cannot be parsed must read as "nothing is known" rather than
// propagate an error into a UI or a command that has better things to do.
func TestLoadCorruptFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "update-check.json")
	Save(path, State{Latest: "0.4.0"})

	if err := os.WriteFile(path, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	state := Load(path)
	if state.Latest != "" || !state.CheckedAt.IsZero() {
		t.Errorf("expected zero state for corrupt file, got %+v", state)
	}
}

// Both readers resolve the same location: if these two ever pointed at
// different files, one of them would silently stop seeing updates.
func TestPathIsUnderApiaryCacheDir(t *testing.T) {
	path, err := Path()
	if err != nil {
		t.Skipf("no user cache dir in this environment: %v", err)
	}
	if want := filepath.Join("apiary", "update-check.json"); !strings.HasSuffix(path, want) {
		t.Errorf("Path() = %q, want it to end in %q", path, want)
	}
}
