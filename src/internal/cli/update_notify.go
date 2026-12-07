package cli

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/creativeprojects/go-selfupdate"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/orlandoburli/apiary/internal/updatecheck"
	"github.com/orlandoburli/apiary/internal/version"
)

// updateCheckInterval is how often the CLI checks GitHub for a newer release.
// The cadence stays here, next to the only code that talks to the network;
// internal/updatecheck owns the cache format and the comparison rule, not the
// policy of when to refresh.
const updateCheckInterval = 24 * time.Hour

// updateCheckTimeout bounds the once-a-day network call so a slow or offline
// connection never stalls the CLI noticeably.
const updateCheckTimeout = 3 * time.Second

// The cache format and the "is this newer" rule live in internal/updatecheck so
// the dashboard's footer notice reads the very same file and can never disagree
// with the notice printed here. These names are kept as thin delegates — the
// call sites below read the same as they always did, and the package boundary
// is where the format is now defined.
type updateCheckState = updatecheck.State

func updateCheckStatePath() (string, error) { return updatecheck.Path() }

func loadUpdateCheckState(path string) updateCheckState { return updatecheck.Load(path) }

func saveUpdateCheckState(path string, state updateCheckState) { updatecheck.Save(path, state) }

func newerVersionAvailable(current, latest string) bool {
	return updatecheck.NewerAvailable(current, latest)
}

// maybeNotifyUpdate prints a stderr notice when a newer release is known to
// exist. At most once per updateCheckInterval it refreshes the cached latest
// version from GitHub. It never fails: any error just skips the notice.
//
// The check is skipped entirely for non-interactive sessions (scripts, cron,
// CI), for the daemon and update/version commands, and when
// APIARY_NO_UPDATE_CHECK is set.
func maybeNotifyUpdate(cmd *cobra.Command) {
	if os.Getenv("APIARY_NO_UPDATE_CHECK") != "" {
		return
	}
	if !term.IsTerminal(int(os.Stderr.Fd())) {
		return
	}
	switch topLevelCommand(cmd).Name() {
	// update/version already talk about versions; run/service are the daemon
	// (long-lived, logs to files); help/completion must stay machine-clean.
	case "update", "version", "run", "service", "help", "completion", cobra.ShellCompRequestCmd, cobra.ShellCompNoDescRequestCmd:
		return
	}

	path, err := updateCheckStatePath()
	if err != nil {
		return
	}
	state := loadUpdateCheckState(path)
	if time.Since(state.CheckedAt) >= updateCheckInterval {
		state = refreshUpdateCheckState(cmd.Context())
		saveUpdateCheckState(path, state)
	}
	if newerVersionAvailable(version.Version, state.Latest) {
		fmt.Fprintf(os.Stderr, "\nA new version of apiary is available: %s → %s\nRun 'apiary update' to install it.\n\n", version.Version, state.Latest)
	}
}

// topLevelCommand walks up from a (possibly nested) subcommand to the
// command directly under the root, e.g. `apiary service start` → service.
func topLevelCommand(cmd *cobra.Command) *cobra.Command {
	c := cmd
	for c.Parent() != nil && c.Parent() != c.Root() {
		c = c.Parent()
	}
	return c
}

// refreshUpdateCheckState queries GitHub for the latest release version.
// CheckedAt is stamped even on failure so an unreachable network is retried
// once per interval, not on every invocation.
func refreshUpdateCheckState(ctx context.Context) updateCheckState {
	if ctx == nil {
		ctx = context.Background()
	}
	state := updateCheckState{CheckedAt: time.Now()}
	ctx, cancel := context.WithTimeout(ctx, updateCheckTimeout)
	defer cancel()

	updater, err := newUpdater()
	if err != nil {
		return state
	}
	latest, found, err := updater.DetectLatest(ctx, selfupdate.ParseSlug(releaseSlug))
	if err == nil && found {
		state.Latest = latest.Version()
	}
	return state
}
