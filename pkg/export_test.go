// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"time"

	agentlib "github.com/bborbe/agent"
	claudelib "github.com/bborbe/agent/claude"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/bborbe/github-dark-factory-agent/pkg/git"
)

// NewExecutionStepWithTokenFileRefreshInterval exposes the execution step with a
// short token-file refresh interval, so the refresher loop can be exercised in
// a test without waiting the production 40 minutes.
func NewExecutionStepWithTokenFileRefreshInterval(
	repoManager git.RepoManager,
	runner ExecutionRunner,
	model claudelib.ClaudeModel,
	refreshToken func(ctx context.Context) (string, error),
	interval time.Duration,
) agentlib.Step {
	step, ok := NewExecutionStep(repoManager, runner, model, refreshToken).(*executionStep)
	if !ok {
		panic("NewExecutionStep no longer returns *executionStep — update this test seam")
	}
	step.tokenFileRefreshInterval = interval
	return step
}

// NewTestExecutionRunner exposes the production runner with an injectable
// binary + fast poll/timeout so tests can point it at a stub `dark-factory`
// script and drive the real daemon/spec-complete/push flow without claude.
func NewTestExecutionRunner(binary string, poll, timeout time.Duration) ExecutionRunner {
	return &darkFactoryRunner{binary: binary, pollInterval: poll, timeout: timeout}
}

// ReadSpecStatus exposes the spec-status frontmatter reader for tests.
func ReadSpecStatus(ctx context.Context, workdir, id string) string {
	return readSpecStatus(ctx, workdir, id)
}

// HasInProgressPrompts exposes the queue-empty check for tests.
func HasInProgressPrompts(workdir string) bool { return hasInProgressPrompts(workdir) }

// HasInboxPrompts exposes the generation-inbox check for tests.
func HasInboxPrompts(ctx context.Context, workdir string, specIDs []string) bool {
	return hasInboxPrompts(ctx, workdir, specIDs)
}

// CountCompletedPrompts exposes the completed-prompt counter for tests.
func CountCompletedPrompts(workdir string) int { return countCompletedPrompts(workdir) }

// FindFailedPrompt exposes the terminal-failure detector for tests.
func FindFailedPrompt(ctx context.Context, workdir string) (string, string) {
	return findFailedPrompt(ctx, workdir)
}

// FindStalledSpec exposes the stranded-spec detector for tests.
func FindStalledSpec(ctx context.Context, workdir string, specIDs []string) string {
	return findStalledSpec(ctx, workdir, specIDs)
}

// AnyPromptReferencesSpec exposes the prompt-to-spec link scan for tests.
func AnyPromptReferencesSpec(ctx context.Context, workdir, specID string) bool {
	return anyPromptReferencesSpec(ctx, workdir, specID)
}

// NewExecClaudeProber exposes the exec-backed prober with an injectable
// command so tests can drive the success / unauth / error branches without a
// real claude binary.
func NewExecClaudeProber(name string, args ...string) ClaudeProber {
	return &execClaudeProber{name: name, args: args, timeout: 30 * time.Second}
}

// NewGHTokenCheckStepWithURL exposes the concrete gh-token step constructor so
// tests can point the probe at an httptest server.
func NewGHTokenCheckStepWithURL(
	token, httpURL string,
	recorder GitHubAPIRecorder,
) agentlib.Step {
	return newGHTokenCheckStep(token, httpURL, recorder)
}

// NewGitHubClientWithBaseURL exposes the concrete GitHub client constructor so
// tests can point it at an httptest server.
func NewGitHubClientWithBaseURL(
	token, baseURL string,
	recorder GitHubAPIRecorder,
) GitHubClient {
	return newGitHubClient(token, baseURL, recorder)
}

// APIBaseFromEnv exposes the GITHUB_API_BASE_URL seam for tests.
func APIBaseFromEnv() string { return apiBaseFromEnv() }

// RateLimitURLFromEnv exposes the token-check URL derivation for tests.
func RateLimitURLFromEnv() string { return rateLimitURLFromEnv() }

// ResolveLifecycleTimeoutFromEnv exposes the LIFECYCLE_TIMEOUT env parser for
// tests.
func ResolveLifecycleTimeoutFromEnv(fallback time.Duration) time.Duration {
	return resolveLifecycleTimeoutFromEnv(fallback)
}

// ResolveLifecycleTimeout exposes the task-frontmatter override parser for
// tests.
func ResolveLifecycleTimeout(md *agentlib.Markdown) time.Duration {
	return resolveLifecycleTimeout(md)
}

// GitHubAPICallsTotalForTest exposes the calls counter vec so tests can read a
// specific series value with testutil.ToFloat64.
func GitHubAPICallsTotalForTest(rec GitHubAPIRecorder) *prometheus.CounterVec {
	r, ok := rec.(*githubAPIRecorder)
	if !ok {
		panic("GitHubAPICallsTotalForTest: recorder is not a *githubAPIRecorder")
	}
	return r.callsTotal
}

// GitHubAPIRateLimitedTotalForTest exposes the rate-limited counter vec so
// tests can read a specific series value with testutil.ToFloat64.
func GitHubAPIRateLimitedTotalForTest(rec GitHubAPIRecorder) *prometheus.CounterVec {
	r, ok := rec.(*githubAPIRecorder)
	if !ok {
		panic("GitHubAPIRateLimitedTotalForTest: recorder is not a *githubAPIRecorder")
	}
	return r.rateLimitedTotal
}

// StampTaskIntoSpecFile exposes the spec frontmatter stamper for tests.
func StampTaskIntoSpecFile(path, id string) error {
	return stampTaskIntoSpecFile(path, id)
}
