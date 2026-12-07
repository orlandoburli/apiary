package config

import (
	"testing"
	"time"
)

// scriptCfg builds a minimal config holding one workflow with the given steps.
func scriptCfg(steps ...StepConfig) *Config {
	return &Config{
		Version: "1",
		Agents:  []AgentConfig{{ID: "eng", Model: "m"}},
		Workflows: []WorkflowConfig{{
			ID:    "wf",
			Steps: steps,
		}},
	}
}

// scriptStep is a valid script step: a run command and a positive timeout.
func scriptStep() StepConfig {
	return StepConfig{ID: "build", Type: StepTypeScript, Run: "make build", Timeout: "10m"}
}

func TestScriptStep_Valid(t *testing.T) {
	if errs := scriptCfg(scriptStep()).Validate(); len(errs) != 0 {
		t.Fatalf("valid script step rejected: %v", errs)
	}
}

func TestScriptStep_RequiresRun(t *testing.T) {
	s := scriptStep()
	s.Run = ""
	if errs := scriptCfg(s).Validate(); !errsContain(errs, "script step requires a run field") {
		t.Fatalf("script step without run accepted: %v", errs)
	}
}

// A script step has no agent to run, so naming one is a config mistake that
// would silently never apply.
func TestScriptStep_RejectsAgent(t *testing.T) {
	s := scriptStep()
	s.Agent = "eng"
	if errs := scriptCfg(s).Validate(); !errsContain(errs, "script step must not have an agent field") {
		t.Fatalf("script step with agent accepted: %v", errs)
	}
}

func TestScriptStep_RejectsPrompts(t *testing.T) {
	for name, mutate := range map[string]func(*StepConfig){
		"prompt":         func(s *StepConfig) { s.Prompt = "do the thing" },
		"summary_prompt": func(s *StepConfig) { s.SummaryPrompt = "summarize" },
	} {
		s := scriptStep()
		mutate(&s)
		if errs := scriptCfg(s).Validate(); !errsContain(errs, "must not have a prompt or summary_prompt") {
			t.Errorf("script step with %s accepted: %v", name, errs)
		}
	}
}

// A script step's timeout is optional — an unset one gets the fleet default
// (settings.script_timeout, itself 5m) — but a declared one must be a
// positive duration. "0s" is not a way to say "unbounded"; it is a way to say
// "kill it immediately".
func TestScriptStep_TimeoutIsOptionalButMustBePositiveWhenDeclared(t *testing.T) {
	for _, timeout := range []string{"soon", "0s", "-5m"} {
		s := scriptStep()
		s.Timeout = timeout
		if errs := scriptCfg(s).Validate(); !errsContain(errs, "must be a positive duration") {
			t.Errorf("timeout %q accepted: %v", timeout, errs)
		}
	}

	s := scriptStep()
	s.Timeout = ""
	if errs := scriptCfg(s).Validate(); errsContain(errs, "timeout") {
		t.Errorf("an unset timeout rejected: %v", errs)
	}

	s = scriptStep()
	s.Timeout = "90s"
	if errs := scriptCfg(s).Validate(); errsContain(errs, "timeout") {
		t.Errorf("valid timeout rejected: %v", errs)
	}
}

// The fleet-wide default is what makes an unset timeout safe: 5m, overridable
// once in settings rather than in every step.
func TestScriptTimeoutDuration_DefaultAndOverride(t *testing.T) {
	if DefaultScriptTimeout != 5*time.Minute {
		t.Errorf("DefaultScriptTimeout = %v, want 5m", DefaultScriptTimeout)
	}
	if got := (&Settings{}).ScriptTimeoutDuration(); got != DefaultScriptTimeout {
		t.Errorf("unset script_timeout = %v, want %v", got, DefaultScriptTimeout)
	}
	if got := (&Settings{ScriptTimeout: "20m"}).ScriptTimeoutDuration(); got != 20*time.Minute {
		t.Errorf("script_timeout 20m = %v, want 20m", got)
	}
	// An unparseable value falls back to the default rather than disabling the
	// bound: a shell command with no bound can hang a worker forever.
	if got := (&Settings{ScriptTimeout: "soon"}).ScriptTimeoutDuration(); got != DefaultScriptTimeout {
		t.Errorf("unparseable script_timeout = %v, want the default %v", got, DefaultScriptTimeout)
	}
}

// A `run` on a step that never runs a command would silently never apply: the
// step does whatever its own type does and the command is ignored, which reads
// as "the script ran and did nothing".
func TestRunIsRejectedOnNonScriptSteps(t *testing.T) {
	for _, typ := range []string{StepTypeAgent, StepTypeSplit, StepTypeApproval, StepTypeWaitFor, StepTypeWorkflow} {
		s := scriptStep()
		s.Type = typ
		s.Agent = "architect"
		s.Run = "./build.sh"
		if errs := scriptCfg(s).Validate(); !errsContain(errs, "run is only valid on a script step") {
			t.Errorf("a %s step with a run accepted: %v", typ, errs)
		}
	}
}

func TestScriptStep_RejectsInvalidEnvKeys(t *testing.T) {
	for _, key := range []string{"", "A=B", "WITH SPACE", "TAB\tKEY"} {
		s := scriptStep()
		s.Env = map[string]string{key: "value"}
		if errs := scriptCfg(s).Validate(); !errsContain(errs, "invalid env key") {
			t.Errorf("env key %q accepted: %v", key, errs)
		}
	}

	s := scriptStep()
	s.Env = map[string]string{"APIARY_TASK_TITLE": "${{ task.title }}"}
	if errs := scriptCfg(s).Validate(); errsContain(errs, "env") {
		t.Errorf("valid env key rejected: %v", errs)
	}
}

func TestScriptStep_OnFailGotoMustReferenceKnownStep(t *testing.T) {
	s := scriptStep()
	s.OnFail = &StepOutcome{Goto: "nope", MaxRetries: 2}
	if errs := scriptCfg(s).Validate(); !errsContain(errs, "on_fail.goto references unknown step") {
		t.Fatalf("unknown on_fail.goto accepted: %v", errs)
	}
}

// A script that opens a PR with `gh pr create` and prints the URL is a genuine
// deterministic pipeline, so pull_request_from must be accepted — and must
// still name a field the step declares.
func TestScriptStep_PullRequestFrom(t *testing.T) {
	s := scriptStep()
	s.PullRequestFrom = "pr_url"
	s.OutputSchema = &OutputSchema{
		Type:       "object",
		Properties: map[string]SchemaField{"pr_url": {Type: "string"}},
	}
	if errs := scriptCfg(s).Validate(); errsContain(errs, "pull_request_from") {
		t.Fatalf("declared pull_request_from rejected on a script step: %v", errs)
	}

	s.PullRequestFrom = "pr_link"
	if errs := scriptCfg(s).Validate(); !errsContain(errs, `pull_request_from references "pr_link"`) {
		t.Fatalf("undeclared pull_request_from accepted: %v", errs)
	}
}

func TestScriptStep_ResumeAutoRequiresIdempotent(t *testing.T) {
	cfg := scriptCfg(scriptStep())
	cfg.Workflows[0].Resume = ResumeAuto
	if errs := cfg.Validate(); !errsContain(errs, "resume: auto requires all steps idempotent") {
		t.Fatalf("non-idempotent script step accepted under resume: auto: %v", errs)
	}

	cfg = scriptCfg(scriptStep())
	cfg.Workflows[0].Resume = ResumeAuto
	cfg.Workflows[0].Steps[0].Idempotent = true
	if errs := cfg.Validate(); errsContain(errs, "idempotent") {
		t.Fatalf("idempotent script step rejected under resume: auto: %v", errs)
	}
}
