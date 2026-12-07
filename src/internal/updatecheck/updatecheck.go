// Package updatecheck owns the on-disk cache of "what is the latest apiary
// release" and the rule for deciding whether it is newer than the running
// build.
//
// It exists so that every surface that talks about updates reads the same file
// and applies the same comparison. The CLI prints a stderr notice and the
// dashboard shows a footer line; two independent copies of the cache format and
// of "is this newer" is exactly how those two end up disagreeing about whether
// an update exists.
//
// The package is deliberately dumb about *when* to check — it holds no
// interval, makes no network calls and never refreshes anything. The caller
// that owns the network call (the CLI) also owns the cadence; a reader such as
// the dashboard only ever calls Load.
package updatecheck

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/Masterminds/semver/v3"
)

// State is the on-disk cache of the last update check.
type State struct {
	CheckedAt time.Time `json:"checked_at"`
	Latest    string    `json:"latest_version"`
}

// Path is where the cache lives: <user cache dir>/apiary/update-check.json.
func Path() (string, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "apiary", "update-check.json"), nil
}

// Load reads the cache at path. It never fails: a missing, unreadable or
// corrupt file reads as the zero State, which is "nothing is known" rather than
// an error the caller has to handle. Callers that refresh on a schedule treat
// the zero CheckedAt as stale.
func Load(path string) State {
	var state State
	data, err := os.ReadFile(path)
	if err != nil {
		return State{}
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return State{}
	}
	return state
}

// Save writes state to path, creating the directory if needed. Best-effort:
// every error is swallowed, because a cache that cannot be written (read-only
// HOME, no disk) must not break the command that happened to be running.
func Save(path string, state State) {
	data, err := json.Marshal(state)
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	_ = os.WriteFile(path, data, 0o600)
}

// NewerAvailable reports whether latest is a strictly newer semver than
// current. Unknown or unparsable versions never notify, so an unversioned dev
// build simply stays quiet rather than being told to update to something it
// cannot be compared against.
func NewerAvailable(current, latest string) bool {
	if latest == "" {
		return false
	}
	cur, err := semver.NewVersion(current)
	if err != nil {
		return false
	}
	lat, err := semver.NewVersion(latest)
	if err != nil {
		return false
	}
	return lat.GreaterThan(cur)
}
