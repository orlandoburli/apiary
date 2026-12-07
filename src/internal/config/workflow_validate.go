package config

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// supported output_schema property types (JSON Schema subset).
var supportedSchemaTypes = map[string]bool{
	"object":  true,
	"string":  true,
	"number":  true,
	"integer": true,
	"boolean": true,
	"array":   true,
}

// validateWorkflows checks all workflow definitions for structural errors. It is
// called from Config.Validate(). Errors are accumulated (not fail-fast) so a
// single run surfaces every problem.
func (c *Config) validateWorkflows() []error {
	var errs []error
	if len(c.Workflows) == 0 {
		return errs
	}

	agentIDs := c.agentIDSet()
	sourceIDs := c.sourceIDSet()

	// First pass: index workflows by ID and detect ID-level problems so later
	// passes (sub-workflow references) can rely on the map.
	wfByID := make(map[string]WorkflowConfig, len(c.Workflows))
	seen := map[string]bool{}
	for i, wf := range c.Workflows {
		if wf.ID == "" {
			errs = append(errs, fmt.Errorf("workflows[%d]: id is required", i))
			continue
		}
		if seen[wf.ID] {
			errs = append(errs, fmt.Errorf("workflows[%d]: duplicate id %q", i, wf.ID))
		}
		seen[wf.ID] = true
		wfByID[wf.ID] = wf
	}

	for i, wf := range c.Workflows {
		errs = append(errs, c.validateWorkflow(i, wf, agentIDs, sourceIDs, wfByID)...)
	}
	errs = append(errs, validateWorkflowReferenceCycles(wfByID)...)

	return errs
}

// validateWorkflow validates a single workflow definition.
func (c *Config) validateWorkflow(
	idx int,
	wf WorkflowConfig,
	agentIDs, sourceIDs map[string]bool,
	wfByID map[string]WorkflowConfig,
) []error {
	var errs []error
	ctx := fmt.Sprintf("workflows[%d] %q", idx, wf.ID)
	errs = append(errs, validateWorkflowContract(ctx, wf)...)

	// Resume policy.
	switch wf.Resume {
	case "", ResumeAllowed, ResumeForbidden, ResumeAuto:
	default:
		errs = append(errs, fmt.Errorf("%s: invalid resume %q (want allowed|forbidden|auto)", ctx, wf.Resume))
	}

	// Result comment mode.
	switch wf.ResultComment {
	case "", ResultCommentOnComplete, ResultCommentPerStep, ResultCommentOff,
		ResultCommentOnFail, ResultCommentAlways:
	default:
		errs = append(errs, fmt.Errorf("%s: invalid result_comment %q (want on_complete|per_step|off|on_fail|always)", ctx, wf.ResultComment))
	}

	// Trigger source reference.
	if wf.Trigger != nil && wf.Trigger.Match.Source != "" && !sourceIDs[wf.Trigger.Match.Source] {
		errs = append(errs, fmt.Errorf("%s: trigger source %q not defined", ctx, wf.Trigger.Match.Source))
	}

	// Trigger event axis (on: pr_* / item).
	if wf.Trigger != nil {
		errs = append(errs, c.validateTriggerEvents(ctx, *wf.Trigger)...)
	}

	if len(wf.Steps) == 0 {
		errs = append(errs, fmt.Errorf("%s: at least one step is required", ctx))
		return errs
	}

	// Index step IDs (detect duplicates).
	stepIDs := map[string]bool{}
	for i, s := range wf.Steps {
		if s.ID == "" {
			errs = append(errs, fmt.Errorf("%s: steps[%d]: id is required", ctx, i))
			continue
		}
		if stepIDs[s.ID] {
			errs = append(errs, fmt.Errorf("%s: duplicate step id %q", ctx, s.ID))
		}
		stepIDs[s.ID] = true
	}

	// Per-step structural validation.
	for i, s := range wf.Steps {
		errs = append(errs, c.validateStep(ctx, i, s, wf, agentIDs, stepIDs, wfByID)...)
	}
	requiredClasses := map[string]bool{}
	for _, class := range c.Settings.Approvals.RequireFor {
		requiredClasses[class] = true
	}
	for i, step := range wf.Steps {
		if step.ActionClass == "" {
			continue
		}
		switch step.ActionClass {
		case "push", "deploy", "destructive", "external_publication":
		default:
			errs = append(errs, fmt.Errorf("%s: step %q has invalid action_class %q", ctx, step.ID, step.ActionClass))
		}
		if !requiredClasses[step.ActionClass] {
			continue
		}
		guarded := i > 0 && wf.Steps[i-1].StepType() == StepTypeApproval && len(wf.Steps[i-1].Approvers) > 0
		for _, dep := range append(append([]string{}, step.DependsOn...), step.SeqDependsOn...) {
			for _, candidate := range wf.Steps {
				if candidate.ID == dep && candidate.StepType() == StepTypeApproval && len(candidate.Approvers) > 0 {
					guarded = true
				}
			}
		}
		if !guarded {
			errs = append(errs, fmt.Errorf("%s: step %q action_class %q requires a preceding approval step", ctx, step.ID, step.ActionClass))
		}
	}

	// Graph: depends_on references + cycle detection + back-edge ancestry.
	errs = append(errs, validateStepGraph(ctx, wf, stepIDs)...)

	// resume: auto requires every step to be idempotent. A script step counts
	// too: a re-runnable shell command is exactly what `idempotent` exists for,
	// and an auto-resume that re-ran a non-idempotent script would double its
	// side effects silently.
	if wf.Resume == ResumeAuto {
		for _, s := range wf.Steps {
			if (s.StepType() == StepTypeAgent || s.StepType() == StepTypeScript) && !s.Idempotent {
				errs = append(errs, fmt.Errorf("%s: resume: auto requires all steps idempotent, but step %q is not", ctx, s.ID))
			}
		}
	}

	return errs
}

// validateTriggerEvents validates the event axis of a trigger: the on: value
// whitelist, event-only fields on item triggers, comment_contains scoping, and
// that some configured source can actually poll PR events (via the injected
// SourceSupportsPREvents capability hook — skipped when nil, mirroring
// SourceSupportsDependencyWait).
func (c *Config) validateTriggerEvents(ctx string, t TriggerConfig) []error {
	var errs []error

	valid := t.EventKind() == TriggerOnItem
	for _, k := range TriggerEventKinds {
		if t.EventKind() == k {
			valid = true
		}
	}
	if !valid {
		errs = append(errs, fmt.Errorf("%s: trigger on %q not supported (valid: item, %s)",
			ctx, t.On, strings.Join(TriggerEventKinds, ", ")))
		return errs
	}

	if t.MaxPending < 0 {
		errs = append(errs, fmt.Errorf("%s: trigger max_pending must be >= 0", ctx))
	}

	if !t.IsEventTrigger() {
		// Event-only fields are a config mistake on an item trigger: they would
		// silently never apply.
		if t.CommentMatches != "" {
			errs = append(errs, fmt.Errorf("%s: trigger comment_matches requires on: %s", ctx, TriggerOnPRComment))
		}
		if len(t.Authors) > 0 || len(t.AuthorsAssociation) > 0 {
			errs = append(errs, fmt.Errorf("%s: trigger authors/authors_association are only valid on an event trigger (on: %s)",
				ctx, strings.Join(TriggerEventKinds, "|")))
		}
		if len(t.IgnoreAuthors) > 0 {
			errs = append(errs, fmt.Errorf("%s: trigger ignore_authors is only valid on an event trigger (on: %s)",
				ctx, strings.Join(TriggerEventKinds, "|")))
		}
		if len(t.PRAuthors) > 0 {
			errs = append(errs, fmt.Errorf("%s: trigger pr_authors is only valid on an event trigger (on: %s)",
				ctx, strings.Join(TriggerEventKinds, "|")))
		}
		if t.MaxDispatches != 0 {
			errs = append(errs, fmt.Errorf("%s: trigger max_dispatches is only valid on an event trigger", ctx))
		}
		return errs
	}

	if t.CommentMatches != "" {
		if t.EventKind() != TriggerOnPRComment {
			errs = append(errs, fmt.Errorf("%s: trigger comment_matches is only valid with on: %s", ctx, TriggerOnPRComment))
		}
		if _, err := regexp.Compile(t.CommentMatches); err != nil {
			errs = append(errs, fmt.Errorf("%s: trigger comment_matches %q: invalid regexp: %w", ctx, t.CommentMatches, err))
		}
	}
	if t.MaxPending != 0 {
		errs = append(errs, fmt.Errorf("%s: trigger max_pending is only valid on an item trigger", ctx))
	}
	if t.MaxDispatches < 0 {
		errs = append(errs, fmt.Errorf("%s: trigger max_dispatches must be >= 0", ctx))
	}
	if t.Once {
		errs = append(errs, fmt.Errorf("%s: trigger once is not valid on an event trigger (each event dispatches exactly once already)", ctx))
	}
	for _, a := range t.AuthorsAssociation {
		if !validAuthorAssociations[strings.ToUpper(a)] {
			errs = append(errs, fmt.Errorf("%s: trigger authors_association value %q not supported (e.g. OWNER, MEMBER, COLLABORATOR)", ctx, a))
		}
	}

	// The trigger's source (or, when unscoped, at least one configured source)
	// must be able to poll PR events.
	if SourceSupportsPREvents != nil && len(c.Sources) > 0 {
		supported := false
		for _, src := range c.Sources {
			if t.Match.Source != "" && src.ID != t.Match.Source {
				continue
			}
			if SourceSupportsPREvents(src.Type) {
				supported = true
				break
			}
		}
		if !supported {
			where := "no configured source supports it"
			if t.Match.Source != "" {
				where = fmt.Sprintf("source %q does not support it", t.Match.Source)
			}
			errs = append(errs, fmt.Errorf("%s: trigger on: %s requires a source whose adapter can poll PR events, but %s", ctx, t.EventKind(), where))
		}
	}

	return errs
}

// validateStep validates one step according to its type.
func (c *Config) validateStep(
	ctx string,
	i int,
	s StepConfig,
	wf WorkflowConfig,
	agentIDs, stepIDs map[string]bool,
	wfByID map[string]WorkflowConfig,
) []error {
	var errs []error
	sctx := fmt.Sprintf("%s: step %q", ctx, s.ID)

	switch s.StepType() {
	case StepTypeAgent:
		errs = append(errs, c.validateAgentStep(sctx, s, agentIDs, stepIDs)...)
	case StepTypeSplit:
		errs = append(errs, validateSplitStep(sctx, s, stepIDs)...)
	case StepTypeApproval:
		errs = append(errs, validateApprovalStep(sctx, s)...)
	case StepTypeForeach:
		errs = append(errs, c.validateForeachStep(sctx, s, wf, agentIDs)...)
	case StepTypeWorkflow:
		errs = append(errs, validateWorkflowStep(sctx, s, wf, wfByID)...)
	case StepTypeWaitFor:
		errs = append(errs, c.validateWaitForStep(sctx, s)...)
	case StepTypeParallel:
		errs = append(errs, c.validateParallelStep(sctx, s, wf, agentIDs, wfByID)...)
	case StepTypeScript:
		errs = append(errs, c.validateScriptStep(sctx, s, stepIDs)...)
	default:
		errs = append(errs, fmt.Errorf("%s: unknown step type %q", sctx, s.Type))
	}

	// Expression syntax applies to any step type (condition/fail_when survive
	// lowering on every step), so lint here rather than in a per-type validator.
	errs = append(errs, lintStepExprs(sctx, s)...)

	// Prompt templates resolve a fixed set of expression roots at step start.
	// An unknown root (the common `${{ inputs.x }}` typo in a non-sub-workflow)
	// would otherwise sit in the agent's prompt unrendered, so fail it at load.
	errs = append(errs, lintStepPromptRoots(sctx, s, wf, wfByID)...)

	// pull_request_from reads the step's structured output, which only an agent
	// or a script step produces: a script that opens a PR with `gh pr create`
	// and prints the URL, followed by a wait_for {kind: ci}, is a deterministic
	// pipeline that needs the link just as much as an agent does — linkPullRequest
	// is type-agnostic.
	if s.PullRequestFrom != "" && s.StepType() != StepTypeAgent && s.StepType() != StepTypeScript {
		errs = append(errs, fmt.Errorf("%s: pull_request_from is only valid on an agent or script step", sctx))
	}

	// A run field on a step that never runs a command is a config mistake that
	// would silently never apply: the step does whatever its own type does and
	// the command is ignored, which reads as "the script ran and did nothing".
	// It is the same class of mistake as a prompt on a script step.
	if s.Run != "" && s.StepType() != StepTypeScript {
		errs = append(errs, fmt.Errorf("%s: run is only valid on a script step (this step is a %s step)", sctx, s.StepType()))
	}

	// on_conflict applies to any step type, so validate it here rather than in a
	// per-type validator. It is only meaningful on a wait_for step (the sole
	// producer of a conflict) and otherwise mirrors on_fail (goto + max_retries).
	if s.OnConflict != nil && s.OnConflict.Goto != "" {
		if s.StepType() != StepTypeWaitFor {
			errs = append(errs, fmt.Errorf("%s: on_conflict is only valid on a wait_for step", sctx))
		}
		if !stepIDs[s.OnConflict.Goto] {
			errs = append(errs, fmt.Errorf("%s: on_conflict.goto references unknown step %q", sctx, s.OnConflict.Goto))
		}
		if s.OnConflict.MaxRetries < 1 {
			errs = append(errs, fmt.Errorf("%s: on_conflict.max_retries must be >= 1 when goto is set", sctx))
		}
	}

	// An approval outcome may jump to a step, exactly like on_fail.goto. This is
	// the only place that knows the workflow's step ids, so the reference is
	// checked here rather than in the per-type validator.
	if s.StepType() == StepTypeApproval {
		for _, o := range s.ApprovalOutcomes {
			if o.Goto != "" && !stepIDs[o.Goto] {
				errs = append(errs, fmt.Errorf("%s: outcome %q goto references unknown step %q", sctx, o.Value, o.Goto))
			}
		}
	}

	return errs
}

// validateAgentStep validates a type: agent step.
func (c *Config) validateAgentStep(sctx string, s StepConfig, agentIDs, stepIDs map[string]bool) []error {
	var errs []error

	if s.Agent == "" {
		errs = append(errs, fmt.Errorf("%s: agent step requires an agent field", sctx))
	} else if !agentIDs[s.Agent] {
		errs = append(errs, fmt.Errorf("%s: agent %q not defined", sctx, s.Agent))
	}

	if s.OutputSchema != nil {
		errs = append(errs, validateOutputSchema(sctx, s.OutputSchema)...)
	}

	switch s.OnMissingOutput {
	case "", OnMissingOutputWarn, OnMissingOutputFail, OnMissingOutputIgnore:
	default:
		errs = append(errs, fmt.Errorf("%s: invalid on_missing_output %q (want warn|fail|ignore)", sctx, s.OnMissingOutput))
	}

	// pull_request_from must name a field the step actually emits, otherwise the
	// PR link silently never appears.
	if s.PullRequestFrom != "" && s.OutputSchema != nil {
		if _, declared := s.OutputSchema.Properties[s.PullRequestFrom]; !declared {
			errs = append(errs, fmt.Errorf("%s: pull_request_from references %q, which the step's output schema does not declare", sctx, s.PullRequestFrom))
		}
	}

	switch s.Spawn {
	case "", SpawnAuto, SpawnAwait:
	default:
		errs = append(errs, fmt.Errorf("%s: invalid spawn %q (want auto|await)", sctx, s.Spawn))
	}

	switch s.Materialize {
	case MaterializeOff, MaterializeSubIssue:
	default:
		errs = append(errs, fmt.Errorf("%s: invalid materialize %q (want sub_issue)", sctx, s.Materialize))
	}

	// materialize: sub_issue creates children via APIARY_SPAWN, which can never
	// complete under spawn: await (a materialized child runs no inline workflow to
	// await) — flag the combination rather than letting it hang at runtime.
	if s.Materialize == MaterializeSubIssue && s.Spawn == SpawnAwait {
		errs = append(errs, fmt.Errorf("%s: materialize: sub_issue is incompatible with spawn: await", sctx))
	}

	// memory.memorize and memory.recall take closed enums.
	if s.Memory != nil {
		switch s.Memory.Memorize {
		case "", MemorizeAuto, MemorizeOff:
		default:
			errs = append(errs, fmt.Errorf("%s: invalid memory.memorize %q (want auto|off)", sctx, s.Memory.Memorize))
		}
		for _, tier := range s.Memory.Recall {
			switch tier {
			case MemoryTierTask, MemoryTierGlobal:
			default:
				errs = append(errs, fmt.Errorf("%s: invalid memory.recall tier %q (want task|global)", sctx, tier))
			}
		}
	}

	// memory.write requires output_schema with matching top-level fields.
	if w := s.MemoryWriteFields(); len(w) > 0 {
		if s.OutputSchema == nil {
			errs = append(errs, fmt.Errorf("%s: memory.write requires output_schema", sctx))
		} else {
			for _, field := range w {
				if _, ok := s.OutputSchema.Properties[field]; !ok {
					errs = append(errs, fmt.Errorf("%s: memory.write field %q not present in output_schema properties", sctx, field))
				}
			}
		}
	}

	// on_pass.next must reference an existing step.
	if s.OnPass != nil && s.OnPass.Next != "" && !stepIDs[s.OnPass.Next] {
		errs = append(errs, fmt.Errorf("%s: on_pass.next references unknown step %q", sctx, s.OnPass.Next))
	}

	// on_fail.goto must reference an existing step and set max_retries >= 1.
	if s.OnFail != nil && s.OnFail.Goto != "" {
		if !stepIDs[s.OnFail.Goto] {
			errs = append(errs, fmt.Errorf("%s: on_fail.goto references unknown step %q", sctx, s.OnFail.Goto))
		}
		if s.OnFail.MaxRetries < 1 {
			errs = append(errs, fmt.Errorf("%s: on_fail.max_retries must be >= 1 when goto is set", sctx))
		}
	}

	return errs
}

// validateScriptStep validates a type: script step. A script step is an agent
// step minus the model: the same output contract (output_schema,
// on_missing_output, memory.write, pull_request_from) and the same routing
// edges, with a command in place of a prompt.
func (c *Config) validateScriptStep(sctx string, s StepConfig, stepIDs map[string]bool) []error {
	var errs []error

	if s.Run == "" {
		errs = append(errs, fmt.Errorf("%s: script step requires a run field", sctx))
	}
	if s.Agent != "" {
		errs = append(errs, fmt.Errorf("%s: script step must not have an agent field", sctx))
	}
	// A prompt is rendered and handed to a model; a script step never calls one,
	// so a prompt here is a config mistake that would silently never apply.
	if s.Prompt != "" || s.SummaryPrompt != "" {
		errs = append(errs, fmt.Errorf("%s: script step must not have a prompt or summary_prompt (a script step runs a command; it has no prompt to render)", sctx))
	}

	if s.OutputSchema != nil {
		errs = append(errs, validateOutputSchema(sctx, s.OutputSchema)...)
	}

	switch s.OnMissingOutput {
	case "", OnMissingOutputWarn, OnMissingOutputFail, OnMissingOutputIgnore:
	default:
		errs = append(errs, fmt.Errorf("%s: invalid on_missing_output %q (want warn|fail|ignore)", sctx, s.OnMissingOutput))
	}

	// pull_request_from must name a field the step actually emits, otherwise the
	// PR link silently never appears.
	if s.PullRequestFrom != "" && s.OutputSchema != nil {
		if _, declared := s.OutputSchema.Properties[s.PullRequestFrom]; !declared {
			errs = append(errs, fmt.Errorf("%s: pull_request_from references %q, which the step's output schema does not declare", sctx, s.PullRequestFrom))
		}
	}

	// memory.write requires output_schema with matching top-level fields.
	if w := s.MemoryWriteFields(); len(w) > 0 {
		if s.OutputSchema == nil {
			errs = append(errs, fmt.Errorf("%s: memory.write requires output_schema", sctx))
		} else {
			for _, field := range w {
				if _, ok := s.OutputSchema.Properties[field]; !ok {
					errs = append(errs, fmt.Errorf("%s: memory.write field %q not present in output_schema properties", sctx, field))
				}
			}
		}
	}

	// A shell command must always have a bound: ParsedTimeout returns 0 for
	// unset and for garbage alike, and a script with no bound can hang a
	// worker forever. A step that declares none gets the fleet default
	// (settings.script_timeout, itself defaulting to 5m), so the bound is
	// always there without every step having to spell it out. A declared
	// timeout must be a positive duration — "0s" is not a way to say
	// "unbounded", it is a way to say "kill it immediately".
	if s.Timeout != "" {
		if d, err := time.ParseDuration(s.Timeout); err != nil || d <= 0 {
			errs = append(errs, fmt.Errorf("%s: script step timeout %q must be a positive duration (e.g. 15m)", sctx, s.Timeout))
		}
	}

	// An env key becomes an environment variable name, and a name cannot be
	// empty, contain "=" (it would terminate the name where the value begins) or
	// carry whitespace.
	for key := range s.Env {
		if key == "" || strings.ContainsAny(key, "= \t\n\r\v\f") {
			errs = append(errs, fmt.Errorf("%s: invalid env key %q (must be non-empty and contain no \"=\" or whitespace)", sctx, key))
		}
	}

	// on_pass.next / on_fail.goto reference checks, deliberately duplicated from
	// validateAgentStep rather than hoisted into validateStep: hoisting would make
	// previously-accepted configs start failing — a split step whose on_fail.goto
	// names a typo'd id is legal today, and this change must stay additive.
	// Hoisting them is a follow-up.
	if s.OnPass != nil && s.OnPass.Next != "" && !stepIDs[s.OnPass.Next] {
		errs = append(errs, fmt.Errorf("%s: on_pass.next references unknown step %q", sctx, s.OnPass.Next))
	}

	if s.OnFail != nil && s.OnFail.Goto != "" {
		if !stepIDs[s.OnFail.Goto] {
			errs = append(errs, fmt.Errorf("%s: on_fail.goto references unknown step %q", sctx, s.OnFail.Goto))
		}
		if s.OnFail.MaxRetries < 1 {
			errs = append(errs, fmt.Errorf("%s: on_fail.max_retries must be >= 1 when goto is set", sctx))
		}
	}

	return errs
}

// lintStepExprs statically parses every condition expression a step can carry
// (lowered condition:/fail_when:, split branch if:, foreach inner step) so a
// malformed expression — e.g. C-style `&&` instead of `and` — fails validate
// instead of surfacing as a silent skip at runtime (#180). LintExpr is
// injected by the cli package; when nil the check is skipped.
func lintStepExprs(sctx string, s StepConfig) []error {
	if LintExpr == nil {
		return nil
	}
	var errs []error
	if s.Condition != "" {
		if err := LintExpr(s.Condition); err != nil {
			errs = append(errs, fmt.Errorf("%s: condition (if:) %q: %w", sctx, s.Condition, err))
		}
	}
	if s.FailWhen != "" {
		if err := LintExpr(s.FailWhen); err != nil {
			errs = append(errs, fmt.Errorf("%s: fail_when (reject_when:) %q: %w", sctx, s.FailWhen, err))
		}
	}
	for j, b := range s.Branches {
		if b.If == "" {
			continue
		}
		if err := LintExpr(b.If); err != nil {
			errs = append(errs, fmt.Errorf("%s: branches[%d] if %q: %w", sctx, j, b.If, err))
		}
	}
	if s.Step != nil {
		errs = append(errs, lintStepExprs(sctx+" (inner step)", *s.Step)...)
	}
	return errs
}

// promptRootRe matches a plain `${{ <root>.<path> }}` prompt accessor. It is
// deliberately narrower than the expression grammar: an operator or a bare
// alias in the placeholder is not a text substitution and is ignored.
var promptRootRe = regexp.MustCompile(`\$\{\{\s*([A-Za-z_][A-Za-z0-9_]*)(?:\.[A-Za-z0-9_-]+)+\s*\}\}`)

// lintStepPromptRoots rejects unknown expression roots in a step's prompt
// templates. It mirrors the roots the engine's renderer understands. `inputs.*`
// is valid only where a sub-workflow binding exists; foreach inner steps may
// additionally use their item alias.
func lintStepPromptRoots(sctx string, s StepConfig, wf WorkflowConfig, wfByID map[string]WorkflowConfig) []error {
	allowed := promptRootsFor(wf, wfByID)
	var errs []error
	errs = append(errs, lintPromptText(sctx, "prompt", s.Prompt, allowed)...)
	errs = append(errs, lintPromptText(sctx, "summary_prompt", s.SummaryPrompt, allowed)...)

	// A foreach inner step is not routed through validateStep, so check it here.
	if s.StepType() == StepTypeForeach && s.Step != nil {
		inner := promptAliasRoots(allowed, s.As)
		ictx := sctx + " (inner step)"
		errs = append(errs, lintPromptText(ictx, "prompt", s.Step.Prompt, inner)...)
		errs = append(errs, lintPromptText(ictx, "summary_prompt", s.Step.SummaryPrompt, inner)...)
	}
	return errs
}

// promptRootsFor returns the expression roots a prompt template may use. The
// `inputs` root is a sub-workflow binding, so it is accepted only for a
// workflow that declares inputs or is referenced by another workflow's
// `type: workflow` step.
func promptRootsFor(wf WorkflowConfig, wfByID map[string]WorkflowConfig) map[string]bool {
	allowed := map[string]bool{
		"cell": true, "event": true, "input": true,
		"memory": true, "steps": true, "task": true,
	}
	if workflowHasSubworkflowBinding(wf, wfByID) {
		allowed["inputs"] = true
	}
	return allowed
}

// promptAliasRoots copies allowed and adds the foreach item aliases (the
// authored `as:` name and the default "item").
func promptAliasRoots(allowed map[string]bool, as string) map[string]bool {
	out := make(map[string]bool, len(allowed)+2)
	for k := range allowed {
		out[k] = true
	}
	out["item"] = true
	if as != "" {
		out[as] = true
	}
	return out
}

// workflowHasSubworkflowBinding reports whether wf is a reusable sub-workflow:
// it declares inputs, or some workflow invokes it through a `type: workflow`
// step.
func workflowHasSubworkflowBinding(wf WorkflowConfig, wfByID map[string]WorkflowConfig) bool {
	if len(wf.Inputs) > 0 {
		return true
	}
	for _, other := range wfByID {
		for _, s := range other.Steps {
			if s.StepType() == StepTypeWorkflow && s.Workflow == wf.ID {
				return true
			}
		}
	}
	return false
}

// lintPromptText flags every distinct unknown root in one prompt field.
func lintPromptText(sctx, field, text string, allowed map[string]bool) []error {
	if text == "" {
		return nil
	}
	seen := map[string]bool{}
	var errs []error
	for _, m := range promptRootRe.FindAllStringSubmatch(text, -1) {
		root := m[1]
		if allowed[root] || seen[root] {
			continue
		}
		seen[root] = true
		errs = append(errs, fmt.Errorf("%s: %s uses unknown expression root %q in %q (valid roots: cell, event, input, memory, steps, task%s)",
			sctx, field, root, m[0], inputsRootHint(allowed)))
	}
	return errs
}

func inputsRootHint(allowed map[string]bool) string {
	if allowed["inputs"] {
		return ", inputs"
	}
	return ""
}

// validateSplitStep validates a type: split step.
func validateSplitStep(sctx string, s StepConfig, stepIDs map[string]bool) []error {
	var errs []error

	if s.Agent != "" {
		errs = append(errs, fmt.Errorf("%s: split step must not have an agent field", sctx))
	}
	if len(s.Branches) == 0 {
		errs = append(errs, fmt.Errorf("%s: split step requires at least one branch", sctx))
		return errs
	}

	fallbacks := 0
	for j, b := range s.Branches {
		if b.Goto == "" {
			errs = append(errs, fmt.Errorf("%s: branches[%d]: goto is required", sctx, j))
		} else if !stepIDs[b.Goto] {
			errs = append(errs, fmt.Errorf("%s: branches[%d]: goto references unknown step %q", sctx, j, b.Goto))
		}
		if b.IsFallback() {
			fallbacks++
		}
	}

	// A single-match split (multi: false) must have exactly one fallback.
	if !s.Multi && fallbacks != 1 {
		errs = append(errs, fmt.Errorf("%s: split with multi: false requires exactly one else/fallback branch (found %d)", sctx, fallbacks))
	}

	return errs
}

// validateApprovalStep validates a type: approval step.
func validateApprovalStep(sctx string, s StepConfig) []error {
	var errs []error

	if s.Agent != "" {
		errs = append(errs, fmt.Errorf("%s: approval step must not have an agent field", sctx))
	}
	if s.Message == "" {
		errs = append(errs, fmt.Errorf("%s: approval step requires a message", sctx))
	}
	// A step with neither resume_on nor approvers is the operator gate: it parks
	// and waits for a local answer from the dashboard or `apiary approve`. That is
	// the natural shape for a tool one person runs on their own machine, so it is
	// legal — EvaluateApproval already returns ApprovalWait for it, and nothing
	// but a local response or the timeout un-parks it. WorkflowWarnings flags the
	// timeout-less case rather than failing the config.
	for name, raw := range map[string]string{"remind_after": s.RemindAfter, "escalate_after": s.EscalateAfter} {
		if raw != "" {
			if d, err := time.ParseDuration(raw); err != nil || d <= 0 {
				errs = append(errs, fmt.Errorf("%s: invalid %s %q", sctx, name, raw))
			}
		}
	}
	seen := map[string]bool{}
	if s.RequiredApprovals < 0 || (s.RequiredApprovals > 0 && s.RequiredApprovals > len(s.Approvers)) {
		errs = append(errs, fmt.Errorf("%s: required_approvals cannot exceed the number of approvers", sctx))
	}
	approverSet := map[string]bool{}
	delegateOwner := map[string]string{}
	for _, approver := range s.Approvers {
		approverSet[approver] = true
	}
	for approver, delegates := range s.Delegates {
		if !approverSet[approver] {
			errs = append(errs, fmt.Errorf("%s: delegate owner %q is not an approver", sctx, approver))
		}
		if len(delegates) == 0 {
			errs = append(errs, fmt.Errorf("%s: delegate owner %q has no delegates", sctx, approver))
		}
		for _, delegate := range delegates {
			if owner, exists := delegateOwner[delegate]; exists && owner != approver {
				errs = append(errs, fmt.Errorf("%s: delegate %q is assigned to multiple approvers", sctx, delegate))
			}
			delegateOwner[delegate] = approver
		}
	}
	for _, field := range s.ApprovalFields {
		if field.Name == "" {
			errs = append(errs, fmt.Errorf("%s: approval field name is required", sctx))
			continue
		}
		if seen[field.Name] {
			errs = append(errs, fmt.Errorf("%s: duplicate approval field %q", sctx, field.Name))
		}
		seen[field.Name] = true
		switch field.Type {
		case "", "string", "text", "boolean", "number", "choice":
		default:
			errs = append(errs, fmt.Errorf("%s: approval field %q has invalid type %q", sctx, field.Name, field.Type))
		}
		if field.Type == "choice" && len(field.Options) == 0 {
			errs = append(errs, fmt.Errorf("%s: choice field %q requires options", sctx, field.Name))
		}
	}
	// Outcomes are the gate's answers. Their values are what a response carries
	// and what memory keys off, so ambiguity here is a config error rather than
	// a runtime surprise. The routing itself (goto) is checked by validateStep,
	// which is the only place that knows the workflow's step ids.
	outcomeSeen := map[string]bool{}
	for _, o := range s.ApprovalOutcomes {
		value := strings.TrimSpace(o.Value)
		if value == "" {
			errs = append(errs, fmt.Errorf("%s: approval outcome value is required", sctx))
			continue
		}
		key := strings.ToLower(value)
		if outcomeSeen[key] {
			errs = append(errs, fmt.Errorf("%s: duplicate approval outcome %q", sctx, value))
		}
		outcomeSeen[key] = true
	}
	if s.Timeout != "" {
		if _, err := time.ParseDuration(s.Timeout); err != nil {
			errs = append(errs, fmt.Errorf("%s: invalid timeout %q: %v", sctx, s.Timeout, err))
		}
	}

	return errs
}

// validateForeachStep validates a type: foreach step.
func (c *Config) validateForeachStep(sctx string, s StepConfig, wf WorkflowConfig, agentIDs map[string]bool) []error {
	var errs []error

	if s.Items == "" {
		errs = append(errs, fmt.Errorf("%s: foreach step requires items", sctx))
	} else if !foreachItemsResolveToArray(s.Items, wf) {
		errs = append(errs, fmt.Errorf("%s: foreach items %q does not resolve to an array field in a prior step's output_schema", sctx, s.Items))
	}

	if s.Concurrency != 0 && (s.Concurrency < 1 || s.Concurrency > 16) {
		errs = append(errs, fmt.Errorf("%s: foreach concurrency must be between 1 and 16", sctx))
	}
	if s.MaxItems != 0 && (s.MaxItems < 1 || s.MaxItems > 200) {
		errs = append(errs, fmt.Errorf("%s: foreach max_items must be between 1 and 200", sctx))
	}

	if s.Step == nil {
		errs = append(errs, fmt.Errorf("%s: foreach step requires an inner step", sctx))
		return errs
	}
	// The inner step must be an agent step.
	inner := *s.Step
	if inner.Type != "" && inner.Type != StepTypeAgent {
		errs = append(errs, fmt.Errorf("%s: foreach inner step must be type agent, got %q", sctx, inner.Type))
	}
	if inner.Agent == "" {
		errs = append(errs, fmt.Errorf("%s: foreach inner step requires an agent field", sctx))
	} else if !agentIDs[inner.Agent] {
		errs = append(errs, fmt.Errorf("%s: foreach inner step agent %q not defined", sctx, inner.Agent))
	}
	if inner.OutputSchema != nil {
		errs = append(errs, validateOutputSchema(sctx+" (inner step)", inner.OutputSchema)...)
	}

	return errs
}

// validateParallelStep validates a type: parallel step (emitted by the v2
// lowering pass for parallel: groups).
func (c *Config) validateParallelStep(
	sctx string,
	s StepConfig,
	wf WorkflowConfig,
	agentIDs map[string]bool,
	wfByID map[string]WorkflowConfig,
) []error {
	var errs []error

	if s.Agent != "" {
		errs = append(errs, fmt.Errorf("%s: parallel step must not have an agent field", sctx))
	}
	if len(s.SubSteps) == 0 {
		errs = append(errs, fmt.Errorf("%s: parallel step requires at least one child step", sctx))
	}

	// Join policy: all (default) | any | ${{ expr }}. The ${{ }} wrapper is
	// required so a typo like "anyy" is caught at load time; the expression
	// body is parsed via LintExpr (injected by the cli package, skipped when nil).
	switch s.Join {
	case "", JoinAll, JoinAny:
	default:
		j := strings.TrimSpace(s.Join)
		if !strings.HasPrefix(j, "${{") || !strings.HasSuffix(j, "}}") {
			errs = append(errs, fmt.Errorf("%s: invalid join %q (want all, any, or a ${{ expr }} expression)", sctx, s.Join))
		} else if LintExpr != nil {
			if err := LintExpr(j); err != nil {
				errs = append(errs, fmt.Errorf("%s: join %q: %w", sctx, s.Join, err))
			}
		}
	}

	// Children: unique ids, then per-type structural validation scoped to the
	// sibling id set.
	childIDs := map[string]bool{}
	for j, child := range s.SubSteps {
		if child.ID == "" {
			errs = append(errs, fmt.Errorf("%s: children[%d]: id is required", sctx, j))
			continue
		}
		if childIDs[child.ID] {
			errs = append(errs, fmt.Errorf("%s: duplicate child step id %q", sctx, child.ID))
		}
		childIDs[child.ID] = true
	}
	for j, child := range s.SubSteps {
		errs = append(errs, validateParallelChildKind(sctx, child)...)
		errs = append(errs, c.validateStep(sctx, j, child, wf, agentIDs, childIDs, wfByID)...)
	}

	return errs
}

// validateParallelChildKind rejects the child kinds a parallel group cannot
// run. The group executes each child by its own type, but only agent and
// wait_for children are supported: an approval child would need a second,
// independent park regime inside a group that is already parked as a unit, and
// a nested group (parallel:/steps:/for_each: inside a parallel child) is never
// lowered — the lowering pass flattens only leaf children, so the node would
// reach the engine with its authored v2 fields intact and run as an agent step.
//
// Before this check both cases failed at runtime in milliseconds with no usable
// diagnostic, and under the default join: all they failed their passing
// siblings with them (#425).
func validateParallelChildKind(sctx string, child StepConfig) []error {
	var errs []error
	cctx := fmt.Sprintf("%s: child %q", sctx, child.ID)

	switch child.StepType() {
	case StepTypeAgent, StepTypeWaitFor:
	default:
		errs = append(errs, fmt.Errorf("%s: a parallel group cannot contain a %s step (only agent and wait_for children are supported)",
			cctx, child.StepType()))
	}

	switch {
	case len(child.ParallelSteps) > 0:
		errs = append(errs, fmt.Errorf("%s: nested parallel: groups are not supported", cctx))
	case child.ForEachExpr != "":
		errs = append(errs, fmt.Errorf("%s: for_each: is not supported inside a parallel group", cctx))
	case len(child.SubSteps) > 0 && child.Type == "":
		errs = append(errs, fmt.Errorf("%s: nested steps: groups are not supported inside a parallel group", cctx))
	}

	return errs
}

// validateWorkflowStep validates a type: workflow (sub-workflow) step.
func validateWorkflowStep(sctx string, s StepConfig, parent WorkflowConfig, wfByID map[string]WorkflowConfig) []error {
	var errs []error

	if s.Agent != "" {
		errs = append(errs, fmt.Errorf("%s: workflow step must not have an agent field", sctx))
	}
	if s.Uses != "" && s.Workflow == "" {
		errs = append(errs, fmt.Errorf("%s: local uses reference %q was not resolved; load the config with config.Load", sctx, s.Uses))
		return errs
	}
	if s.Workflow == "" {
		errs = append(errs, fmt.Errorf("%s: workflow step requires a workflow reference", sctx))
		return errs
	}
	if s.Workflow == parent.ID {
		errs = append(errs, fmt.Errorf("%s: workflow step cannot reference its own workflow", sctx))
		return errs
	}
	child, ok := wfByID[s.Workflow]
	if !ok {
		errs = append(errs, fmt.Errorf("%s: workflow %q not defined", sctx, s.Workflow))
		return errs
	}
	if s.Timeout != "" {
		if _, err := time.ParseDuration(s.Timeout); err != nil {
			errs = append(errs, fmt.Errorf("%s: invalid timeout %q: %v", sctx, s.Timeout, err))
		}
	}
	for name, value := range s.With {
		input, exists := child.Inputs[name]
		if !exists {
			errs = append(errs, fmt.Errorf("%s: with.%s is not declared by workflow %q", sctx, name, child.ID))
			continue
		}
		if !isWorkflowExpression(value) && !WorkflowValueMatchesType(value, input.Type) {
			errs = append(errs, fmt.Errorf("%s: with.%s does not match input type %q", sctx, name, input.Type))
		}
	}
	for name, input := range child.Inputs {
		_, provided := s.With[name]
		if input.Required && input.Default == nil && !provided {
			errs = append(errs, fmt.Errorf("%s: required input %q for workflow %q is missing", sctx, name, child.ID))
		}
	}

	return errs
}

// validateWaitForStep validates a type: wait_for step.
func (c *Config) validateWaitForStep(sctx string, s StepConfig) []error {
	var errs []error

	if s.Agent != "" {
		errs = append(errs, fmt.Errorf("%s: wait_for step must not have an agent field", sctx))
	}

	if s.WaitFor == nil {
		errs = append(errs, fmt.Errorf("%s: wait_for step requires a wait_for config block", sctx))
		return errs
	}

	cfg := s.WaitFor

	// Validate kind
	switch cfg.Kind {
	case "", WaitKindCI:
		// Default is "ci", which is valid
	case WaitKindDependency:
		// A dependency wait needs a source whose adapter can enumerate a task's
		// blockers. The capability check is injected by cli (config cannot import
		// the source package); nil — configs built in code, isolated tests —
		// skips it, mirroring KnownAdapters.
		if SourceSupportsDependencyWait != nil && len(c.Sources) > 0 {
			supported := false
			for _, src := range c.Sources {
				if SourceSupportsDependencyWait(src.Type) {
					supported = true
					break
				}
			}
			if !supported {
				errs = append(errs, fmt.Errorf("%s: wait_for kind \"dependency\" requires a source whose adapter can list a task's blockers, but no configured source supports it", sctx))
			}
		}
	default:
		errs = append(errs, fmt.Errorf("%s: wait_for step kind %q not supported (valid: ci, dependency)", sctx, cfg.Kind))
	}

	// ci_source names the source that hosts the PR whose CI this step waits on.
	// It only makes sense for a CI wait, must name a source that exists, and
	// that source's adapter must be able to poll CI for a pull request by
	// number — otherwise the wait would fail at runtime for a reason the config
	// already reveals (#444).
	if cfg.CISource != "" {
		switch {
		case cfg.Kind != "" && cfg.Kind != WaitKindCI:
			errs = append(errs, fmt.Errorf("%s: wait_for ci_source is only valid with kind \"ci\"", sctx))
		case len(c.Sources) > 0:
			var srcType string
			for _, src := range c.Sources {
				if src.ID == cfg.CISource {
					srcType = src.Type
					break
				}
			}
			if srcType == "" {
				errs = append(errs, fmt.Errorf("%s: wait_for ci_source %q is not a configured source", sctx, cfg.CISource))
			} else if SourceCapabilities != nil && !SourceCapabilities(srcType).PRCIWait {
				errs = append(errs, fmt.Errorf("%s: wait_for ci_source %q (type %q) cannot poll CI for a pull request", sctx, cfg.CISource, srcType))
			}
		}
	}

	// dependency-only fields are rejected on other kinds.
	if cfg.Kind != WaitKindDependency {
		if len(cfg.SatisfiedWhen) > 0 {
			errs = append(errs, fmt.Errorf("%s: wait_for satisfied_when is only valid with kind \"dependency\"", sctx))
		}
		if cfg.BlockerLinkType != "" {
			errs = append(errs, fmt.Errorf("%s: wait_for blocker_link_type is only valid with kind \"dependency\"", sctx))
		}
	}
	for _, cond := range cfg.SatisfiedWhen {
		if cond != BlockerSatisfiedMerged && cond != BlockerSatisfiedDone {
			errs = append(errs, fmt.Errorf("%s: wait_for satisfied_when value %q not supported (valid: merged, done)", sctx, cond))
		}
	}

	// Validate on_timeout
	if cfg.OnTimeout != "" && cfg.OnTimeout != OnTimeoutHold && cfg.OnTimeout != OnTimeoutFail {
		errs = append(errs, fmt.Errorf("%s: invalid wait_for on_timeout %q (valid: hold, fail)", sctx, cfg.OnTimeout))
	}

	// Validate check_interval
	if cfg.CheckInterval != "" {
		if _, err := time.ParseDuration(cfg.CheckInterval); err != nil {
			errs = append(errs, fmt.Errorf("%s: invalid wait_for check_interval %q: %v", sctx, cfg.CheckInterval, err))
		}
	}

	// Validate max_duration
	if cfg.MaxDuration != "" {
		if _, err := time.ParseDuration(cfg.MaxDuration); err != nil {
			errs = append(errs, fmt.Errorf("%s: invalid wait_for max_duration %q: %v", sctx, cfg.MaxDuration, err))
		}
	}

	return errs
}

// validateOutputSchema validates the supported JSON Schema subset.
func validateOutputSchema(sctx string, sch *OutputSchema) []error {
	var errs []error
	if sch.Type != "object" {
		errs = append(errs, fmt.Errorf("%s: output_schema type must be \"object\", got %q", sctx, sch.Type))
	}
	for name, field := range sch.Properties {
		errs = append(errs, validateSchemaField(fmt.Sprintf("%s: output_schema.%s", sctx, name), field)...)
	}
	for _, req := range sch.Required {
		if _, ok := sch.Properties[req]; !ok {
			errs = append(errs, fmt.Errorf("%s: output_schema required field %q not present in properties", sctx, req))
		}
	}
	return errs
}

// validateSchemaField validates one property type within an output schema.
func validateSchemaField(fctx string, f SchemaField) []error {
	var errs []error
	if !supportedSchemaTypes[f.Type] {
		errs = append(errs, fmt.Errorf("%s: unsupported type %q", fctx, f.Type))
		return errs
	}
	if len(f.Enum) > 0 && f.Type != "string" {
		errs = append(errs, fmt.Errorf("%s: enum is only supported on string fields", fctx))
	}
	if f.Type == "array" {
		if f.Items == nil {
			errs = append(errs, fmt.Errorf("%s: array field requires items", fctx))
		} else {
			errs = append(errs, validateSchemaField(fctx+".items", *f.Items)...)
		}
	}
	if f.Type == "object" {
		for name, sub := range f.Properties {
			errs = append(errs, validateSchemaField(fmt.Sprintf("%s.%s", fctx, name), sub)...)
		}
	}
	return errs
}

// WorkflowWarnings returns non-fatal advisories about workflow definitions. A
// workflow with no trigger that is never referenced as a sub-workflow can never
// run, which is almost always a mistake worth surfacing.
func (c *Config) WorkflowWarnings() []string {
	if len(c.Workflows) == 0 {
		return nil
	}

	referenced := map[string]bool{}
	for _, wf := range c.Workflows {
		for _, s := range wf.Steps {
			if s.StepType() == StepTypeWorkflow && s.Workflow != "" {
				referenced[s.Workflow] = true
			}
		}
	}

	var warnings []string
	for _, wf := range c.Workflows {
		if wf.ID == "" {
			continue
		}
		if wf.Trigger == nil && !referenced[wf.ID] {
			warnings = append(warnings, fmt.Sprintf(
				"workflow %q has no trigger and is not referenced as a sub-workflow; it will never run on its own (start it with `apiary dispatch %s`)",
				wf.ID, wf.ID))
		}
		for _, s := range flattenSteps(wf.Steps) {
			// abort_on can still end the wait from the source side, so only a gate
			// with no external exit at all parks truly indefinitely.
			if !s.IsOperatorGate() || s.Timeout != "" || (s.AbortOn != nil && !s.AbortOn.IsEmpty()) {
				continue
			}
			// Don't name a request id here: it is <instance-id>:<step-id> and the
			// instance does not exist until the workflow runs. Point at the command
			// that lists the real ids instead.
			warnings = append(warnings, fmt.Sprintf(
				"workflow %q step %q waits for a local answer and has no timeout; it parks indefinitely until answered (`apiary approvals` lists what is waiting)",
				wf.ID, s.ID))
		}
	}
	return warnings
}

// agentIDSet returns the set of defined agent IDs.
func (c *Config) agentIDSet() map[string]bool {
	set := make(map[string]bool, len(c.Agents))
	for _, a := range c.Agents {
		set[a.ID] = true
	}
	return set
}

// sourceIDSet returns the set of defined source IDs.
func (c *Config) sourceIDSet() map[string]bool {
	set := make(map[string]bool, len(c.Sources))
	for _, s := range c.Sources {
		set[s.ID] = true
	}
	return set
}
