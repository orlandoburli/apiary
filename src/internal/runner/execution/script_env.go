package execution

import (
	"sort"
	"strings"
)

// ScriptEnv builds the environment for a script step's shell command: the
// non-secret system host variables plus the explicit overlay (overlay wins on
// key collisions). hostEnv is the raw environment in os.Environ() form.
//
// It is deliberately narrower than scopedEnv, which an agent subprocess uses:
// scopedEnv also retains providerEnvPrefixes (ANTHROPIC_*, OPENAI_*, …) because
// an agent CLI cannot reach its model without them. A deterministic build or
// test script has no business holding LLM credentials, and a script that can
// read them can echo them into a step output that later reaches a prompt.
// Unrelated host secrets are dropped here for exactly the same reason they are
// dropped for an agent (see the package comment in sandbox.go).
func ScriptEnv(hostEnv []string, overlay map[string]string) []string {
	seen := map[string]string{}
	for _, kv := range hostEnv {
		k, v, ok := strings.Cut(kv, "=")
		if ok && systemEnvAllow[k] {
			seen[k] = v
		}
	}
	for k, v := range overlay {
		seen[k] = v
	}
	names := make([]string, 0, len(seen))
	for k := range seen {
		names = append(names, k)
	}
	sort.Strings(names)
	env := make([]string, 0, len(names))
	for _, k := range names {
		env = append(env, k+"="+seen[k])
	}
	return env
}
