// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	agentlib "github.com/bborbe/agent"
	claudelib "github.com/bborbe/agent/claude"
	"github.com/bborbe/errors"
	domain "github.com/bborbe/vault-cli/pkg/domain"
	"github.com/golang/glog"

	"github.com/bborbe/github-dark-factory-agent/pkg/git"
	"github.com/bborbe/github-dark-factory-agent/pkg/githubauth"
)

// resultSectionHeading is the body section the execution phase produces. Its
// presence is the idempotency marker: a re-triggered execution phase with
// ## Result already written routes straight to ai_review without re-running
// the (expensive, side-effecting) dark-factory lifecycle.
const resultSectionHeading = "## Result"

// executionFlags are the per-invocation dark-factory config overrides the
// execution step passes to the lifecycle runner. They are supplied via --set /
// dedicated CLI flags and NEVER written to the branch — a committed
// .dark-factory.yaml divergence conflicts workflow:direct's `git merge
// origin/master` (design Part 5).
//
//   - backend=local           run claude in-process, no nested docker (no DinD)
//   - autoGeneratePrompts=true generate prompts from the approved spec
//   - --auto-approve-prompts   audit + approve each generated prompt headlessly
//   - --skip-preflight         the pod is the sandbox; no baseline gate needed
//   - --skip-healthcheck       claude auth is verified by the claude-auth preflight step
//
// Accepted risk — --auto-approve-prompts blast radius. This flag does NOT
// blindly approve generated prompts: it triggers dark-factory's spec-078
// audit-then-approve, so each auto-generated prompt is AUDITED headlessly and
// only approved if the audit passes (fail-closed — a failing audit stops the
// spec, and the execution step escalates). This is the intended bookend design:
// the human pre-approves the SPEC on the draft PR before the agent ever runs, so
// what gets auto-approved is bounded to prompts derived from a human-approved
// spec. The blast radius is bounded by four independent gates:
//
//	(a) the human pre-approving the SPEC on the draft PR (first bookend);
//	(b) the spec-078 fail-closed audit gate on every generated prompt;
//	(c) this agent's ai_review diff-vs-spec sanity check before human_review;
//	(d) the human's draft→ready flip on the PR (final bookend).
//
// The execution pod is single-tenant and ephemeral, so a rogue prompt cannot
// reach beyond this one PR branch. dark-factory has no per-prompt-id allowlist
// (--auto-approve-prompt-ids does not exist); the audit gate IS the allowlist.
var executionFlags = []string{
	"--set", "backend=local",
	// hideGit=true is REQUIRED: RepoManager checks out a git WORKTREE (`.git` is a
	// file pointer), and dark-factory refuses to run from a worktree CWD unless
	// hideGit=true (spec 084 worktree gate). Verified via local E2E 2026-07-13.
	"--set", "hideGit=true",
	"--set", "autoGeneratePrompts=true",
	"--auto-approve-prompts",
	"--skip-preflight",
	"--skip-healthcheck",
}

// specStatusVerifying / specStatusCompleted are the two terminal-ish spec
// states the execution step accepts after the lifecycle drains. Any other
// state means a prompt failed DoD/audit (spec-078 fail-closed) and the spec
// never reached verification — the step escalates.
const (
	specStatusVerifying = "verifying"
	specStatusCompleted = "completed"
)

// LifecycleResult reports what one dark-factory lifecycle run produced. The
// production runner derives it by reading spec frontmatter after the prompt
// queue drains; the step turns it into ## Result and the spec-complete /
// push follow-up.
type LifecycleResult struct {
	// PromptsExecuted is the number of prompts dark-factory completed this run.
	PromptsExecuted int
	// SpecStatuses maps each requested spec id to its status after the queue
	// drained (e.g. "verifying", "completed").
	SpecStatuses map[string]string
}

// ExecutionRunner is the injectable seam over the dark-factory lifecycle and
// the git push. The production impl shells `dark-factory` / `git` via os/exec
// with the worktree as cwd, inheriting the pod env (HOME for claude auth,
// GH_TOKEN for push). Faking it lets the step's routing / escalation /
// idempotency logic be unit-tested without a real claude or network.
//
//counterfeiter:generate -o ../mocks/execution-runner.go --fake-name ExecutionRunner . ExecutionRunner
type ExecutionRunner interface {
	// RunLifecycle drives generate → auto-approve → execute → auto-verify for
	// the given specs in workdir with backend:local (flags), blocking until the
	// prompt queue drains, then returns the per-spec status. It never pushes
	// (autoRelease:false) — the step drives the push separately.
	RunLifecycle(
		ctx context.Context,
		workdir string,
		specIDs, flags []string,
	) (*LifecycleResult, error)
	// CompleteSpec drives `dark-factory spec complete <specID>` (verifying →
	// completed). Required because workflow:direct only auto-marks the spec
	// `verifying`; without this the watcher re-emits the task forever.
	CompleteSpec(ctx context.Context, workdir, specID string) error
	// CommitSpecChanges commits the specs/ working-tree changes that CompleteSpec
	// leaves uncommitted (`dark-factory spec complete` rewrites the tree but does
	// not commit — it runs after the daemon stops). Must run before PushBranch, or
	// the completion is never pushed and the watcher re-emits the task forever.
	CommitSpecChanges(ctx context.Context, workdir string) error
	// PushBranch pushes the per-prompt commits on HEAD to origin/<branch>.
	PushBranch(ctx context.Context, workdir, branch string) error
}

// ExecutionOutput is the typed contract for the ## Result section. Round-trips
// with agentlib.MarshalSectionTyped + agentlib.ExtractSection[ExecutionOutput].
type ExecutionOutput struct {
	Repo            string   `json:"repo"`
	Branch          string   `json:"branch"`
	SpecsCompleted  []string `json:"specs_completed"`
	PromptsExecuted int      `json:"prompts_executed"`
	CommitsPushed   bool     `json:"commits_pushed"`
	// BranchHead is the remote commit this result refers to — the adopted head
	// on a re-run, or the pushed head on a normal run.
	BranchHead string `json:"branch_head,omitempty"`
	// Adopted is true when the result was adopted from an already-pushed branch
	// instead of produced by a lifecycle run (PromptsExecuted is 0 then).
	Adopted bool `json:"adopted,omitempty"`
}

// executionStep implements agentlib.Step. It clones the draft-PR branch's
// worktree, drives the dark-factory backend:local lifecycle end to end,
// completes the spec, pushes the per-prompt commits, writes ## Result, and
// routes to ai_review.
type executionStep struct {
	repoManager git.RepoManager
	runner      ExecutionRunner
	// model is the fleet model injected at construction (from the pod's
	// ANTHROPIC_MODEL). It is forwarded to the daemon as `--set model=<model>`
	// so backend:local never falls back to its built-in Claude default when a
	// repo's .dark-factory.yaml omits `model:` (empty = no override).
	model claudelib.ClaudeModel
	// refreshToken re-mints the GitHub credential. The token is minted once at
	// startup and GitHub App installation tokens expire after 60 minutes, while
	// the execution phase routinely runs longer than that — so a push at the end
	// of a long run is refused with "Invalid username or token. Password
	// authentication is not supported for Git operation". Calling this
	// immediately before the push turns that into a success. Nil disables the
	// refresh (local / raw-GH_TOKEN paths, and tests).
	refreshToken func(ctx context.Context) (string, error)
	// tokenFileRefreshInterval overrides how often the token file is rewritten
	// during the lifecycle. Zero means defaultTokenFileRefreshInterval; tests set
	// it short so the loop can be exercised without waiting 40 minutes.
	tokenFileRefreshInterval time.Duration
}

// NewExecutionStep wires the execution step with its IO seams — the repo manager
// (worktree) and the dark-factory/git lifecycle runner — plus the fleet model
// forwarded to the daemon so backend:local uses it instead of its Claude default,
// and the credential refresher used before the push.
func NewExecutionStep(
	repoManager git.RepoManager,
	runner ExecutionRunner,
	model claudelib.ClaudeModel,
	refreshToken func(ctx context.Context) (string, error),
) agentlib.Step {
	return &executionStep{
		repoManager:  repoManager,
		runner:       runner,
		model:        model,
		refreshToken: refreshToken,
	}
}

// refreshTokenForPush re-mints the GitHub credential and exports it into the
// process env, which is what the push actually reads: PushBranch inherits
// os.Environ(). The installation token is minted once at startup and expires
// after 60 minutes, while a lifecycle run routinely takes longer — measured
// 2026-11-02 on bborbe/attention-controller#166, minted 14:54Z, push attempted
// 16:07Z, refused with "Invalid username or token. Password authentication is
// not supported for Git operation" after the implementation itself succeeded.
//
// A refresh failure is never fatal: on a short run the existing token is still
// valid, and failing the step here would turn a working push into a failed run.
func (s *executionStep) refreshTokenForPush(ctx context.Context) {
	if s.refreshToken == nil {
		return
	}
	token, err := s.refreshToken(ctx)
	if err != nil {
		glog.Warningf("refresh GH_TOKEN before push failed, keeping the existing one: %v", err)
		return
	}
	if token == "" {
		return
	}
	if err := os.Setenv("GH_TOKEN", token); err != nil {
		glog.Warningf("export refreshed GH_TOKEN failed: %v", err)
	}
	// The push resolves its credential from the file-backed helper, NOT from
	// GH_TOKEN: that helper replaced gh's env-reading one. Refreshing only the env
	// would leave the push reading a stale file — the same expired-token failure
	// this refresh exists to prevent, reintroduced by the helper.
	if err := githubauth.WriteTokenFile(ctx, token); err != nil {
		glog.Warningf("rewrite token file before push failed, keeping the existing one: %v", err)
	}
}

// defaultTokenFileRefreshInterval is well inside the 60-minute installation-token
// TTL, so the file the credential helper reads is never near expiry. It is a
// field default rather than a const so tests can drive the loop at a short
// interval instead of waiting 40 minutes.
const defaultTokenFileRefreshInterval = 40 * time.Minute

// startTokenFileRefresher rewrites the token file on an interval for as long as
// the returned stop function has not been called.
//
// The file-backed credential helper makes a refresh effective for the already
// running daemon — git re-reads the file at every credential lookup, whereas an
// environment variable was copied at exec time. This is the writer that keeps
// that file fresh: without it the file would hold the startup token and expire
// exactly like the env var it replaced.
//
// A refresh failure is never fatal: the current file is still valid until the
// next tick, and failing the run here would turn a working run into a failed one.
func (s *executionStep) startTokenFileRefresher(ctx context.Context) func() {
	if s.refreshToken == nil {
		return func() {}
	}
	interval := s.tokenFileRefreshInterval
	if interval <= 0 {
		interval = defaultTokenFileRefreshInterval
	}
	refreshCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-refreshCtx.Done():
				return
			case <-ticker.C:
				token, err := s.refreshToken(refreshCtx)
				if err != nil {
					glog.Warningf(
						"refresh GH_TOKEN during lifecycle failed, keeping the current token file: %v",
						err,
					)
					continue
				}
				if token == "" {
					continue
				}
				if err := githubauth.WriteTokenFile(refreshCtx, token); err != nil {
					glog.Warningf("rewrite token file during lifecycle failed: %v", err)
				}
			}
		}
	}()
	return func() {
		cancel()
		// Wait for the goroutine so a WriteTokenFile cannot still be in flight
		// when the caller returns, and a panic in RunLifecycle cannot leak it.
		<-done
	}
}

// daemonFlags returns the static executionFlags plus a `--set model=<model>`
// override derived from the injected fleet model. The daemon resolves its model
// from --set > .dark-factory.yaml `model:` > a built-in Claude default; the fleet
// routes agents to a specific provider model (e.g. MiniMax) but the daemon does
// NOT read ANTHROPIC_MODEL for its own selection, so a repo config that omits
// `model:` silently falls back to Claude (a ToU violation, and the source of the
// wrong-byte-count prompt that failed the PR #40 marker run). An empty model
// leaves the flag off, preserving prior behavior for tests and local runs.
func (s *executionStep) daemonFlags(specIDs []string) []string {
	flags := append([]string{}, executionFlags...)
	if m := strings.TrimSpace(s.model.String()); m != "" {
		flags = append(flags, "--set", "model="+m)
	}
	// Scope the daemon to the specs this task matched, so one run does not
	// generate/execute (and open PRs for) unrelated approved specs that share the
	// repo. Each PR the daemon opens then belongs to a spec this run stamped with
	// the task id, so it carries a `Task:` line.
	if len(specIDs) > 0 {
		flags = append(flags, "--set", "specScope="+strings.Join(specIDs, ","))
	}
	return flags
}

// Name implements agentlib.Step.
func (s *executionStep) Name() string { return "df-execution" }

// ShouldRun always returns true. Idempotency lives INSIDE Run (## Result
// present → re-route) so the routing decision is never silently skipped —
// putting it in ShouldRun would short-circuit the phase to done.
func (s *executionStep) ShouldRun(_ context.Context, _ *agentlib.Markdown) (bool, error) {
	return true, nil
}

// Run drives the dark-factory lifecycle and routes to ai_review, or returns a
// failure result per the escalation doctrine (no assignee/status mutation, no
// ## Failure, no auto-fix loop).
func (s *executionStep) Run(
	ctx context.Context,
	md *agentlib.Markdown,
) (*agentlib.Result, error) {
	// Idempotency: a prior run already produced ## Result → re-route without
	// re-running the (expensive, side-effecting) lifecycle.
	if _, ok := md.FindSection(resultSectionHeading); ok {
		glog.V(2).
			Infof("execution: %s already present — routing to ai_review", resultSectionHeading)
		return advanceToAIReview(), nil
	}

	plan, err := agentlib.ExtractSection[PlanOutput](ctx, md, planSectionHeading)
	if err != nil {
		return failed("execution: read " + planSectionHeading + ": " + err.Error()), nil
	}
	if len(plan.MatchedSpecs) == 0 {
		return failed(
			"execution: " + planSectionHeading + " lists no specs — planning did not run",
		), nil
	}

	cloneURL, _ := md.Frontmatter.String("clone_url")
	ref, _ := md.Frontmatter.String("ref")
	branch, _ := md.Frontmatter.String("branch")
	taskID, _ := md.Frontmatter.String("task_identifier")
	if missing := firstEmpty(map[string]string{
		"clone_url":       cloneURL,
		"ref":             ref,
		"branch":          branch,
		"task_identifier": taskID,
	}); missing != "" {
		return needsInput("execution: required frontmatter field missing: " + missing), nil
	}

	return s.runLifecycle(ctx, md, plan, lifecycleParams{
		cloneURL: cloneURL,
		ref:      ref,
		branch:   branch,
		taskID:   taskID,
	})
}

// lifecycleParams carries the frontmatter-derived inputs for one execution run.
type lifecycleParams struct {
	cloneURL string
	ref      string
	branch   string
	taskID   string
}

// resolveLifecycleTimeout reads the task frontmatter `lifecycle_timeout_minutes`
// (an integer number of minutes) and returns the corresponding duration, or zero
// if absent/invalid (caller keeps its default runner). Per-task override wins
// over the env/built-in default that the step's default runner already carries.
func resolveLifecycleTimeout(md *agentlib.Markdown) time.Duration {
	mins, ok := md.Frontmatter.Int("lifecycle_timeout_minutes")
	if !ok || mins <= 0 {
		return 0
	}
	return time.Duration(mins) * time.Minute
}

// runLifecycle ensures the worktree, drives dark-factory, completes the spec,
// pushes, writes ## Result, and routes.
func (s *executionStep) runLifecycle(
	ctx context.Context,
	md *agentlib.Markdown,
	plan *PlanOutput,
	p lifecycleParams,
) (*agentlib.Result, error) {
	// Adopt an already-pushed branch head. A crash after PushBranch but before
	// ## Result is delivered leaves the remote branch ahead of the task's ref;
	// re-running would repeat the whole (expensive, side-effecting) LLM job and
	// then fail non-fast-forward. When the branch moved AND the moved head still
	// descends from ref, the work is already pushed — write ## Result citing the
	// remote head and route on without running the lifecycle.
	adopted, adoptResult := s.adoptPushedHead(ctx, md, plan, p)
	if adoptResult != nil {
		return adoptResult, nil
	}
	if adopted {
		return advanceToAIReview(), nil
	}

	worktree, err := s.repoManager.EnsureWorktree(ctx, p.cloneURL, p.ref, p.taskID)
	if err != nil {
		if git.IsGitAuthFailure(err) {
			return needsInput(
				"execution: clone failed (authentication required — set GH_TOKEN and re-trigger)",
			), nil
		}
		return failed("execution: ensure worktree: " + err.Error()), nil
	}

	// Stamp the dispatching task's identifier into each matched spec's frontmatter
	// so dark-factory's generator inherits it onto every prompt and the resulting
	// PR body carries `Task: <uuid>`. Without it the PR names the spec but not the
	// task, and the task-link check has nothing to bind to.
	if err := stampTaskIntoSpecs(ctx, worktree, plan.MatchedSpecs, p.taskID); err != nil {
		return failed("execution: stamp task into specs: " + err.Error()), nil
	}

	specIDs := specIDsFromPaths(plan.MatchedSpecs)
	runner := s.runner
	// Per-task `lifecycle_timeout_minutes:` frontmatter override: build a
	// runner with that timeout for THIS run only (default/env runner untouched).
	if t := resolveLifecycleTimeout(md); t > 0 {
		runner = NewExecutionRunnerWithTimeout(t)
		glog.V(2).Infof("execution: lifecycle timeout overridden by task frontmatter: %s", t)
	}
	// Deferred, not called inline: a panic in RunLifecycle must not leak the
	// goroutine, and keeping it alive through the push is harmless.
	stopTokenRefresh := s.startTokenFileRefresher(ctx)
	defer stopTokenRefresh()
	result, err := runner.RunLifecycle(ctx, worktree, specIDs, s.daemonFlags(specIDs))
	if err != nil {
		// A dark-factory / DoD / audit failure (spec-078 fail-closed). Escalate;
		// NO auto-fix loop, NO assignee mutation.
		return failed("execution: dark-factory lifecycle failed: " + err.Error()), nil
	}

	completed, escalation := s.completeSpecs(ctx, worktree, specIDs, result)
	if escalation != nil {
		return escalation, nil
	}

	// Commit the spec-completion moves before pushing: `dark-factory spec complete`
	// rewrites the tree without committing, so PushBranch (bare `git push HEAD`)
	// would otherwise leave the PR with approved-not-completed specs and the
	// watcher would re-emit the task forever.
	if err := s.runner.CommitSpecChanges(ctx, worktree); err != nil {
		return failed("execution: commit spec completions: " + err.Error()), nil
	}

	s.refreshTokenForPush(ctx)

	if err := s.runner.PushBranch(ctx, worktree, p.branch); err != nil {
		return failed("execution: push branch " + p.branch + ": " + err.Error()), nil
	}

	// Vault-first: write ## Result BEFORE routing.
	output := ExecutionOutput{
		Repo:            plan.Repo,
		Branch:          p.branch,
		SpecsCompleted:  completed,
		PromptsExecuted: result.PromptsExecuted,
		CommitsPushed:   true,
		BranchHead:      s.headAfterPush(ctx, p),
		Adopted:         false,
	}
	section, err := agentlib.MarshalSectionTyped(ctx, resultSectionHeading, output)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "marshal ## Result section")
	}
	md.ReplaceSection(section)

	glog.V(2).Infof(
		"execution: wrote %s for %s specs=%v prompts=%d",
		resultSectionHeading, plan.Repo, completed, result.PromptsExecuted,
	)
	return advanceToAIReview(), nil
}

// adoptPushedHead reports whether the remote branch has moved past the task's
// ref, and writes ## Result for that head when the move is safe to adopt.
//
// Adoption is deliberately narrow: the moved head must descend from ref, so a
// branch someone else force-pushed (or a different task's work) is never
// claimed as this task's result. That case returns needs-input naming both
// shas instead.
func (s *executionStep) adoptPushedHead(
	ctx context.Context,
	md *agentlib.Markdown,
	plan *PlanOutput,
	p lifecycleParams,
) (bool, *agentlib.Result) {
	remoteHead, err := s.repoManager.RemoteBranchHead(ctx, p.cloneURL, p.branch)
	if err != nil {
		return false, failed("execution: read remote branch head " + p.branch + ": " + err.Error())
	}
	// Nothing pushed yet, or the branch still sits exactly at ref: a normal run.
	if remoteHead == "" || remoteHead == p.ref {
		return false, nil
	}

	descends, err := s.repoManager.IsAncestor(ctx, p.cloneURL, p.ref, remoteHead)
	if err != nil {
		return false, failed(
			"execution: check ancestry " + p.ref + " -> " + remoteHead + ": " + err.Error(),
		)
	}
	if !descends {
		return false, needsInput(
			"execution: branch " + p.branch + " moved to " + remoteHead +
				", which does not descend from ref " + p.ref +
				" — refusing to adopt work this task did not push",
		)
	}

	// V(1): the adopt event is an operator-relevant skip, but this repo keeps
	// every log line V-gated (go-glog convention). The replay runs at -v=2, so
	// V(1) stays visible there; ## Result (adopted/prompts_executed=0) is the
	// durable evidence and does not depend on verbosity at all.
	glog.V(1).Infof(
		"execution: adopting already-pushed branch head %s for %s (ref %s) — skipping lifecycle",
		remoteHead,
		p.branch,
		p.ref,
	)

	output := ExecutionOutput{
		Repo:            plan.Repo,
		Branch:          p.branch,
		SpecsCompleted:  specIDsFromPaths(plan.MatchedSpecs),
		PromptsExecuted: 0,
		CommitsPushed:   true,
		BranchHead:      remoteHead,
		Adopted:         true,
	}
	section, err := agentlib.MarshalSectionTyped(ctx, resultSectionHeading, output)
	if err != nil {
		return false, failed(
			"execution: marshal adopted " + resultSectionHeading + ": " + err.Error(),
		)
	}
	md.ReplaceSection(section)
	return true, nil
}

// headAfterPush reports the remote head after a successful push, so ## Result
// cites the commit it actually produced. A read failure is not fatal here — the
// push already succeeded, and an empty field is a missing citation, not a
// failed run.
func (s *executionStep) headAfterPush(ctx context.Context, p lifecycleParams) string {
	head, err := s.repoManager.RemoteBranchHead(ctx, p.cloneURL, p.branch)
	if err != nil {
		glog.Warningf("execution: read remote head after push: %v", err)
		return ""
	}
	return head
}

// completeSpecs drives `dark-factory spec complete` for every matched spec left
// in the `verifying` state, tolerating specs that already auto-completed. It
// returns the completed spec ids, or an escalation result when any spec never
// reached a terminal state (a prompt failed DoD/audit — spec-078 fail-closed).
func (s *executionStep) completeSpecs(
	ctx context.Context,
	worktree string,
	specIDs []string,
	result *LifecycleResult,
) ([]string, *agentlib.Result) {
	completed := make([]string, 0, len(specIDs))
	for _, specID := range specIDs {
		status := strings.TrimSpace(result.SpecStatuses[specID])
		switch status {
		case specStatusCompleted:
			completed = append(completed, specID)
		case specStatusVerifying:
			if err := s.runner.CompleteSpec(ctx, worktree, specID); err != nil {
				return nil, failed(
					fmt.Sprintf("execution: spec complete %s: %v", specID, err),
				)
			}
			completed = append(completed, specID)
		default:
			// Not verifying/completed → a prompt failed DoD or audit; the spec
			// never reached verification. Fail closed, no auto-fix.
			return nil, failed(fmt.Sprintf(
				"execution: spec %s did not reach verification (status=%q) — prompt failed DoD/audit",
				specID,
				status,
			))
		}
	}
	return completed, nil
}

// advanceToAIReview is the success terminal for the execution phase.
func advanceToAIReview() *agentlib.Result {
	return &agentlib.Result{
		Status:    agentlib.AgentStatusDone,
		NextPhase: string(domain.TaskPhaseAIReview),
	}
}

// specIDsFromPaths turns repo-relative spec paths ("specs/in-progress/001-x.md")
// into dark-factory spec ids ("001-x") suitable for `spec complete`.
func specIDsFromPaths(paths []string) []string {
	ids := make([]string, 0, len(paths))
	for _, p := range paths {
		base := filepath.Base(p)
		ids = append(ids, strings.TrimSuffix(base, filepath.Ext(base)))
	}
	return ids
}

// firstEmpty returns the first key whose value is empty (after trimming), or ""
// when all values are non-empty. Iteration order is deterministic across the
// fixed key set only for the message; any missing field is a task-body defect.
func firstEmpty(fields map[string]string) string {
	// Deterministic order for a stable "first missing wins" message.
	for _, key := range []string{"clone_url", "ref", "branch", "task_identifier"} {
		if strings.TrimSpace(fields[key]) == "" {
			return key
		}
	}
	return ""
}

// stampTaskIntoSpecs writes `task: <taskID>` into each matched spec's frontmatter
// when the key is absent, leaving a spec that already carries one untouched. It
// is idempotent: a re-run of the execution phase re-reads the same spec and does
// not duplicate the key.
func stampTaskIntoSpecs(
	ctx context.Context,
	worktree string,
	specPaths []string,
	taskID string,
) error {
	id := strings.TrimSpace(taskID)
	if id == "" {
		// Run() already requires task_identifier; an empty id here is a
		// test-only path. Skip rather than fail the lifecycle.
		return nil
	}
	for _, rel := range specPaths {
		if err := stampTaskIntoSpecFile(filepath.Join(worktree, rel), id); err != nil {
			return errors.Wrapf(ctx, err, "stamp task into %s", rel)
		}
	}
	return nil
}

// stampTaskIntoSpecFile inserts a `task: <id>` line at the top of a spec's YAML
// frontmatter when the block does not already declare `task:`. The edit is a
// line insert, not a YAML round-trip: it preserves every existing key verbatim,
// so a spec written by any dark-factory version keeps its fields. A file with no
// frontmatter is left unchanged.
func stampTaskIntoSpecFile(path, id string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			// The spec was matched at planning time; if it is gone now there is
			// nothing to stamp. Never fail the lifecycle over a missing spec.
			return nil
		}
		return errors.Wrapf(context.Background(), err, "read %s", path)
	}
	lines := strings.Split(string(data), "\n")
	if len(lines) < 2 || strings.TrimSpace(lines[0]) != "---" {
		return nil
	}
	closeIdx := -1
	for i := 1; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if trimmed == "---" {
			closeIdx = i
			break
		}
		if strings.HasPrefix(trimmed, "task:") {
			return nil
		}
	}
	if closeIdx < 0 {
		return nil
	}
	stamped := make([]string, 0, len(lines)+1)
	stamped = append(stamped, lines[0], "task: "+id)
	stamped = append(stamped, lines[1:]...)
	// #nosec G703 -- path is a matched spec under the worktree, built by
	// stampTaskIntoSpecs from a glob of specs/in-progress; not user input.
	return os.WriteFile(path, []byte(strings.Join(stamped, "\n")), 0o600)
}
