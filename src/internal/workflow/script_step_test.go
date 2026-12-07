package workflow

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/orlandoburli/apiary/internal/config"
	"github.com/orlandoburli/apiary/internal/db"
	"github.com/orlandoburli/apiary/internal/model"
)

// fakeScriptRunner is a ScriptRunner that never spawns anything: it records the
// requests it was handed and replays scripted results keyed by step id.
type fakeScriptRunner struct {
	mu       sync.Mutex
	seen     []ScriptRequest
	results  map[string]ScriptResult
	fallback ScriptResult
}

func (f *fakeScriptRunner) RunScript(_ context.Context, req ScriptRequest) ScriptResult {
	f.mu.Lock()
	f.seen = append(f.seen, req)
	res, ok := f.results[req.StepID]
	f.mu.Unlock()
	if ok {
		return res
	}
	return f.fallback
}

func (f *fakeScriptRunner) requests() []ScriptRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ScriptRequest{}, f.seen...)
}

func testEngineWithScriptRunner(cfg *config.Config, store Store, exec StepExecutor, side SideEffects, runner ScriptRunner) *Engine {
	var seq atomic.Int64
	return NewEngine(func() *config.Config { return cfg }, store, exec,
		WithSideEffects(side),
		WithScriptRunner(runner),
		WithClock(func() time.Time { return time.Unix(1000, 0) }),
		WithIDGen(func(prefix string) string {
			return prefix + "-" + itoa(int(seq.Add(1)))
		}),
	)
}

// scriptStep builds a valid `type: script` step (validation requires a positive
// timeout, so every fixture carries one).
func newScriptStep(id, run string) config.StepConfig {
	return config.StepConfig{ID: id, Type: config.StepTypeScript, Run: run, Timeout: "1m"}
}

func TestScriptStep_PassesWithStdoutAsOutput(t *testing.T) {
	store := newFakeStore()
	runner := &fakeScriptRunner{results: map[string]ScriptResult{
		"build": {Stdout: "built ok\n", ExitCode: 0},
	}}
	exec := &fakeExecutor{}
	eng := testEngineWithScriptRunner(baseCfg(), store, exec, &fakeSide{}, runner)

	wf := config.WorkflowConfig{ID: "w", Steps: []config.StepConfig{newScriptStep("build", "make build")}}
	instID, success, err := eng.RunInstance(context.Background(), wf, model.InternalTask{ID: "C1"})
	if err != nil {
		t.Fatalf("RunInstance: %v", err)
	}
	if !success {
		t.Fatal("expected the instance to succeed when the script exits 0")
	}
	if got := store.instances[instID].State; got != db.InstanceStateDone {
		t.Errorf("instance state = %q, want done", got)
	}
	if len(store.stepOrder) != 1 {
		t.Fatalf("expected 1 step run, got %d", len(store.stepOrder))
	}
	sr := store.stepRuns[store.stepOrder[0]]
	if sr.State != db.StepStatePassed {
		t.Errorf("step run state = %q, want passed", sr.State)
	}
	if sr.Output != "built ok" {
		t.Errorf("step run output = %q, want %q (stdout, trailing whitespace trimmed)", sr.Output, "built ok")
	}
	// A script step must never reach the agent executor.
	if len(exec.seen) != 0 {
		t.Errorf("script step reached the agent executor: %+v", exec.seen)
	}

	reqs := runner.requests()
	if len(reqs) != 1 {
		t.Fatalf("expected 1 script request, got %d", len(reqs))
	}
	if reqs[0].Run != "make build" {
		t.Errorf("request Run = %q, want %q", reqs[0].Run, "make build")
	}
	if reqs[0].TaskID != "C1" || reqs[0].InstanceID != instID || reqs[0].StepID != "build" {
		t.Errorf("request identity = %+v, want task C1 / instance %s / step build", reqs[0], instID)
	}
	if reqs[0].Timeout != time.Minute {
		t.Errorf("request Timeout = %s, want 1m", reqs[0].Timeout)
	}
}

func TestScriptStep_NonZeroExitFailsWithStderrTail(t *testing.T) {
	store := newFakeStore()
	runner := &fakeScriptRunner{results: map[string]ScriptResult{
		"build": {Stdout: "compiling\n", Stderr: "main.go:12: undefined: foo\n", ExitCode: 3, Err: errors.New("exit status 3")},
	}}
	eng := testEngineWithScriptRunner(baseCfg(), store, &fakeExecutor{}, &fakeSide{}, runner)

	res := eng.runScriptStep(context.Background(), "inst-1", newScriptStep("build", "go build ./..."),
		model.InternalTask{ID: "C1"}, nil, wfScope{})

	if res.Success {
		t.Fatal("expected the step to fail on a non-zero exit")
	}
	if res.ExitCode != 3 {
		t.Errorf("ExitCode = %d, want 3", res.ExitCode)
	}
	if res.Err == nil {
		t.Fatal("expected an error naming the cause")
	}
	if !strings.Contains(res.Err.Error(), "exit code 3") {
		t.Errorf("Err = %q, want it to name the exit code", res.Err)
	}
	if !strings.Contains(res.Output, "--- stderr ---") || !strings.Contains(res.Output, "undefined: foo") {
		t.Errorf("Output = %q, want the stderr tail appended", res.Output)
	}
	if !strings.Contains(res.Output, "compiling") {
		t.Errorf("Output = %q, want stdout retained", res.Output)
	}

	sr := store.stepRuns[store.stepOrder[0]]
	if sr.State != db.StepStateFailed {
		t.Errorf("persisted state = %q, want failed", sr.State)
	}
	if sr.ExitCode != 3 {
		t.Errorf("persisted exit code = %d, want 3", sr.ExitCode)
	}
	if !strings.Contains(sr.Output, "undefined: foo") {
		t.Errorf("persisted output = %q, want the stderr tail", sr.Output)
	}
	// The dashboard reads lifecycle events, not only the daemon log.
	if events := store.eventsOfType("step.script"); len(events) != 1 {
		t.Fatalf("expected 1 step.script event, got %d", len(events))
	} else if events[0].Metadata["command"] != "go build ./..." || events[0].Metadata["exit_code"] != 3 {
		t.Errorf("step.script event metadata = %+v", events[0].Metadata)
	}
}

func TestScriptStep_FailureFailsTheInstance(t *testing.T) {
	store := newFakeStore()
	runner := &fakeScriptRunner{fallback: ScriptResult{Stderr: "boom", ExitCode: 1, Err: errors.New("exit status 1")}}
	eng := testEngineWithScriptRunner(baseCfg(), store, &fakeExecutor{}, &fakeSide{}, runner)

	wf := config.WorkflowConfig{ID: "w", Steps: []config.StepConfig{
		newScriptStep("build", "false"),
		{ID: "after", Agent: "backend-dev", DependsOn: []string{"build"}},
	}}
	instID, success, _ := eng.RunInstance(context.Background(), wf, model.InternalTask{ID: "C1"})
	if success {
		t.Fatal("expected the instance to fail")
	}
	if got := store.instances[instID].State; got != db.InstanceStateFailed {
		t.Errorf("instance state = %q, want failed", got)
	}
}

// TestScriptStep_ExitCodeVisibleToExpressions drives the scheduler directly so
// the StepState it records can be asserted: a failed step's exit_code is only
// readable by an expression while the run is in flight, and a full RunInstance
// settles before a test can look.
func TestScriptStep_ExitCodeVisibleToExpressions(t *testing.T) {
	store := newFakeStore()
	runner := &fakeScriptRunner{results: map[string]ScriptResult{
		"build": {Stderr: "boom", ExitCode: 3, Err: errors.New("exit status 3")},
	}}
	eng := testEngineWithScriptRunner(baseCfg(), store, &fakeExecutor{}, &fakeSide{}, runner)

	wf := config.WorkflowConfig{ID: "w", Steps: []config.StepConfig{newScriptStep("build", "make build")}}
	r := eng.initDAG("inst-1", wf, model.InternalTask{ID: "C1"}, nil, nil, 0)
	if outcome := eng.driveDAG(context.Background(), r); outcome != outcomeFailed {
		t.Fatalf("outcome = %v, want outcomeFailed", outcome)
	}

	if got := r.stepStates["build"].ExitCode; got != 3 {
		t.Fatalf("steps.build exit_code = %d, want 3", got)
	}
	for _, tc := range []struct {
		expr string
		want bool
	}{
		{"steps.build.exit_code == 3", true},
		{"steps.build.exit_code == 0", false},
	} {
		parsed, err := ParseExpr(tc.expr)
		if err != nil {
			t.Fatalf("parse %q: %v", tc.expr, err)
		}
		got, err := parsed.Eval(EvalContext{Steps: r.stepStates})
		if err != nil {
			t.Fatalf("eval %q: %v", tc.expr, err)
		}
		if got != tc.want {
			t.Errorf("%q = %v, want %v", tc.expr, got, tc.want)
		}
	}
}

func TestScriptStep_StructuredOutputOnlyWithOutputSchema(t *testing.T) {
	store := newFakeStore()
	runner := &fakeScriptRunner{fallback: ScriptResult{Stdout: `{"version":"1.2.3"}`, ExitCode: 0}}
	eng := testEngineWithScriptRunner(baseCfg(), store, &fakeExecutor{}, &fakeSide{}, runner)

	withSchema := newScriptStep("build", "cat version.json")
	withSchema.OutputSchema = &config.OutputSchema{Type: "object",
		Properties: map[string]config.SchemaField{"version": {Type: "string"}}}
	res := eng.runScriptStep(context.Background(), "inst-1", withSchema, model.InternalTask{ID: "C1"}, nil, wfScope{})
	if res.StructuredOutput["version"] != "1.2.3" {
		t.Fatalf("StructuredOutput = %+v, want version 1.2.3", res.StructuredOutput)
	}
	sr := store.stepRuns[store.stepOrder[0]]
	if !strings.Contains(sr.StructuredOutput, `"version":"1.2.3"`) {
		t.Errorf("persisted structured output = %q", sr.StructuredOutput)
	}

	// Without a declared schema, stdout must not become memory keys by accident.
	res = eng.runScriptStep(context.Background(), "inst-1", newScriptStep("build", "cat version.json"),
		model.InternalTask{ID: "C1"}, nil, wfScope{})
	if res.StructuredOutput != nil {
		t.Errorf("StructuredOutput = %+v, want nil for a step with no output schema", res.StructuredOutput)
	}
}

func TestScriptStep_UnparseableStdoutLeavesStructuredOutputNil(t *testing.T) {
	store := newFakeStore()
	runner := &fakeScriptRunner{fallback: ScriptResult{Stdout: "not json at all", ExitCode: 0}}
	eng := testEngineWithScriptRunner(baseCfg(), store, &fakeExecutor{}, &fakeSide{}, runner)

	step := newScriptStep("build", "echo hi")
	step.OutputSchema = &config.OutputSchema{Type: "object",
		Properties: map[string]config.SchemaField{"version": {Type: "string"}}}
	res := eng.runScriptStep(context.Background(), "inst-1", step, model.InternalTask{ID: "C1"}, nil, wfScope{})

	if res.StructuredOutput != nil {
		t.Fatalf("StructuredOutput = %+v, want nil (on_missing_output owns this case)", res.StructuredOutput)
	}
	if !res.Success {
		t.Error("unparseable stdout must not fail the step by itself")
	}
}

// TestScriptStep_UnparseableStdoutHonoursOnMissingOutput closes the loop: with
// nil structured output, the existing on_missing_output policy decides.
func TestScriptStep_UnparseableStdoutHonoursOnMissingOutput(t *testing.T) {
	t.Run("fail", func(t *testing.T) {
		store := newFakeStore()
		runner := &fakeScriptRunner{fallback: ScriptResult{Stdout: "not json", ExitCode: 0}}
		eng := testEngineWithScriptRunner(baseCfg(), store, &fakeExecutor{}, &fakeSide{}, runner)

		step := newScriptStep("build", "echo hi")
		step.OutputSchema = &config.OutputSchema{Type: "object",
			Properties: map[string]config.SchemaField{"version": {Type: "string"}}}
		step.OnMissingOutput = config.OnMissingOutputFail
		wf := config.WorkflowConfig{ID: "w", Steps: []config.StepConfig{step}}

		if _, success, _ := eng.RunInstance(context.Background(), wf, model.InternalTask{ID: "C1"}); success {
			t.Fatal("expected on_missing_output: fail to fail the step")
		}
		if events := store.eventsOfType("step.missing_output"); len(events) != 1 {
			t.Errorf("expected 1 step.missing_output event, got %d", len(events))
		}
	})

	t.Run("warn (default)", func(t *testing.T) {
		store := newFakeStore()
		runner := &fakeScriptRunner{fallback: ScriptResult{Stdout: "not json", ExitCode: 0}}
		eng := testEngineWithScriptRunner(baseCfg(), store, &fakeExecutor{}, &fakeSide{}, runner)

		step := newScriptStep("build", "echo hi")
		step.OutputSchema = &config.OutputSchema{Type: "object",
			Properties: map[string]config.SchemaField{"version": {Type: "string"}}}
		wf := config.WorkflowConfig{ID: "w", Steps: []config.StepConfig{step}}

		if _, success, _ := eng.RunInstance(context.Background(), wf, model.InternalTask{ID: "C1"}); !success {
			t.Fatal("expected the default warn policy to let the step pass")
		}
	})
}

// TestScriptStep_NilRunnerFailsClosed is the guard against the worst failure
// mode: an unwired runner must not let a script step fall through to the agent
// arm, where it would run as an agent with an empty agent id.
func TestScriptStep_NilRunnerFailsClosed(t *testing.T) {
	store := newFakeStore()
	exec := &fakeExecutor{}
	eng := testEngine(baseCfg(), store, exec, &fakeSide{}) // no script runner

	wf := config.WorkflowConfig{ID: "w", Steps: []config.StepConfig{newScriptStep("build", "make build")}}
	instID, success, _ := eng.RunInstance(context.Background(), wf, model.InternalTask{ID: "C1"})
	if success {
		t.Fatal("expected the instance to fail with no script runner wired")
	}
	if got := store.instances[instID].State; got != db.InstanceStateFailed {
		t.Errorf("instance state = %q, want failed", got)
	}
	if len(exec.seen) != 0 {
		t.Fatalf("script step ran as an agent step: %+v", exec.seen)
	}
	sr := store.stepRuns[store.stepOrder[0]]
	if sr.State != db.StepStateFailed {
		t.Errorf("step run state = %q, want failed", sr.State)
	}
	if !strings.Contains(sr.Output, "script runner") {
		t.Errorf("step run output = %q, want it to name the missing runner", sr.Output)
	}
}

// TestScriptStep_SummaryIsEmpty guards the memory document: a summary is
// injected into every later agent prompt, and a build log there would poison
// every downstream prompt.
func TestScriptStep_SummaryIsEmpty(t *testing.T) {
	store := newFakeStore()
	runner := &fakeScriptRunner{fallback: ScriptResult{Stdout: "PASS\nok  \tgithub.com/x  1.2s\n", ExitCode: 0}}
	eng := testEngineWithScriptRunner(baseCfg(), store, &fakeExecutor{}, &fakeSide{}, runner)

	res := eng.runScriptStep(context.Background(), "inst-1", newScriptStep("test", "go test ./..."),
		model.InternalTask{ID: "C1"}, nil, wfScope{})
	if res.Summary != "" {
		t.Errorf("Summary = %q, want empty", res.Summary)
	}
	if sr := store.stepRuns[store.stepOrder[0]]; sr.Summary != "" {
		t.Errorf("persisted summary = %q, want empty", sr.Summary)
	}
	if res.PublishPayload != "" || res.SpawnRequest != nil || len(res.SpawnRequests) != 0 || len(res.MemorizeRequests) != 0 {
		t.Errorf("a script step must have no write-back channel, got %+v", res)
	}
}

// TestScriptStep_EnvValuesRendered covers the only templated channel a script
// step has: `run:` is never templated, so values reach the command through env.
func TestScriptStep_EnvValuesRendered(t *testing.T) {
	store := newFakeStore()
	runner := &fakeScriptRunner{fallback: ScriptResult{ExitCode: 0}}
	eng := testEngineWithScriptRunner(baseCfg(), store, &fakeExecutor{}, &fakeSide{}, runner)

	step := newScriptStep("build", "make build")
	step.Env = map[string]string{
		"BRANCH":  "${{ input.branch }}",
		"MISSING": "${{ input.nope }}",
	}
	wf := config.WorkflowConfig{ID: "w", Steps: []config.StepConfig{step}}

	if _, _, err := eng.RunInstance(context.Background(), wf, model.InternalTask{
		ID: "C1", Input: map[string]any{"branch": "main"},
	}); err != nil {
		t.Fatalf("RunInstance: %v", err)
	}

	reqs := runner.requests()
	if len(reqs) != 1 {
		t.Fatalf("expected 1 script request, got %d", len(reqs))
	}
	if got := reqs[0].StepEnv["BRANCH"]; got != "main" {
		t.Errorf("StepEnv[BRANCH] = %q, want main", got)
	}
	// An unresolved placeholder stays visible rather than being blanked.
	if got := reqs[0].StepEnv["MISSING"]; got != "${{ input.nope }}" {
		t.Errorf("StepEnv[MISSING] = %q, want the placeholder left unchanged", got)
	}
	// The live workflow config must not be mutated by rendering.
	if step.Env["BRANCH"] != "${{ input.branch }}" {
		t.Errorf("authored step env was mutated: %q", step.Env["BRANCH"])
	}
}

// A script step's bound is its own timeout when it declares one, and the
// fleet default when it does not — so the bound is always there, even though
// writing one is optional.
func TestScriptStep_TimeoutResolution(t *testing.T) {
	cases := []struct {
		name    string
		timeout string
		want    time.Duration
	}{
		{"step timeout wins", "30s", 30 * time.Second},
		{"unset falls back to the fleet default", "", config.DefaultScriptTimeout},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeStore()
			runner := &fakeScriptRunner{fallback: ScriptResult{ExitCode: 0}}
			cfg := baseCfg()
			cfg.Settings.ScriptTimeout = "12m"
			eng := testEngineWithScriptRunner(cfg, store, &fakeExecutor{}, &fakeSide{}, runner)

			step := newScriptStep("build", "make build")
			step.Timeout = tc.timeout
			wf := config.WorkflowConfig{ID: "w", Steps: []config.StepConfig{step}}

			if _, _, err := eng.RunInstance(context.Background(), wf, model.InternalTask{ID: "C1"}); err != nil {
				t.Fatalf("RunInstance: %v", err)
			}

			reqs := runner.requests()
			if len(reqs) != 1 {
				t.Fatalf("expected 1 script request, got %d", len(reqs))
			}
			got := reqs[0].Timeout
			want := tc.want
			if tc.timeout == "" {
				want = 12 * time.Minute // the fleet's settings.script_timeout
			}
			if got != want {
				t.Errorf("timeout = %v, want %v", got, want)
			}
		})
	}
}
