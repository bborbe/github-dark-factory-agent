// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Command github-dark-factory-agent is the canonical AI-heavy agent: one Claude
// invocation per phase, all logic in the prompt + allowed tools.
//
// This binary is the Kafka entry point — spawned as a K8s Job by
// task/executor with TASK_CONTENT + TASK_ID + PHASE + KAFKA_BROKERS env.
// For local CLI mode (file-based), see cmd/run-task/main.go.
//
// Reference implementation for AI-heavy agents using the agent framework
// (lib.NewAgent + claude.NewAgentStep). Other agents (trade-analysis,
// pr-reviewer) follow the same shape — copy this main.go and swap
// prompts/tools.
package main

import (
	"context"
	"os"
	"strconv"
	"time"

	agentlib "github.com/bborbe/agent"
	claudelib "github.com/bborbe/agent/claude"
	delivery "github.com/bborbe/agent/delivery"
	"github.com/bborbe/agent/envparse"
	libmetrics "github.com/bborbe/agent/metrics"
	"github.com/bborbe/cqrs/base"
	"github.com/bborbe/errors"
	libkafka "github.com/bborbe/kafka"
	githubapp "github.com/bborbe/maintainer/githubapp"
	libsentry "github.com/bborbe/sentry"
	"github.com/bborbe/service"
	libtime "github.com/bborbe/time"
	"github.com/bborbe/vault/pkg/domain"
	"github.com/golang/glog"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/push"

	dfpkg "github.com/bborbe/github-dark-factory-agent/pkg"
	"github.com/bborbe/github-dark-factory-agent/pkg/factory"
	"github.com/bborbe/github-dark-factory-agent/pkg/githubauth"
)

// agentName is the identity string used for Prometheus metric grouping and logging.
const agentName = "github-dark-factory-agent"

func main() {
	app := &application{}
	os.Exit(service.Main(context.Background(), app, &app.SentryDSN, &app.SentryProxy))
}

type application struct {
	SentryDSN   string `required:"false" arg:"sentry-dsn"   env:"SENTRY_DSN"   usage:"SentryDSN"    display:"length"`
	SentryProxy string `required:"false" arg:"sentry-proxy" env:"SENTRY_PROXY" usage:"Sentry Proxy" display:"length"`

	// Claude Code CLI configuration
	ClaudeConfigDir claudelib.ClaudeConfigDir `required:"false" arg:"claude-config-dir" env:"CLAUDE_CONFIG_DIR" usage:"Claude Code config directory"`

	// Agent directory (contains .claude/ with CLAUDE.md and commands)
	AgentDir claudelib.AgentDir `required:"false" arg:"agent-dir" env:"AGENT_DIR" usage:"Agent directory with .claude/ config" default:"agent"`

	// Allowed tools (comma-separated)
	AllowedToolsRaw string `required:"false" arg:"allowed-tools" env:"ALLOWED_TOOLS" usage:"Comma-separated list of allowed tools"`

	// Task content from agent pipeline
	TaskContent string `required:"true" arg:"task-content" env:"TASK_CONTENT" usage:"Raw task markdown from vault"`

	// Environment context passed to prompt (comma-separated KEY=VALUE pairs)
	EnvContextRaw string `required:"false" arg:"env-context" env:"ENV_CONTEXT" usage:"Comma-separated KEY=VALUE pairs for prompt context"`

	// Environment variables passed to Claude CLI process (comma-separated KEY=VALUE pairs).
	// Use this for ad-hoc / less-common env vars. The three load-bearing Anthropic provider
	// vars below have dedicated arg slots so they don't have to be packed into this string.
	ClaudeEnvRaw string `required:"false" arg:"claude-env" env:"CLAUDE_ENV" usage:"Comma-separated KEY=VALUE pairs for Claude CLI environment"`

	// Anthropic-compatible provider routing. Setting AnthropicBaseURL + AnthropicAuthToken
	// routes the claude CLI to an alt-provider (e.g. MiniMax via https://api.minimax.io/anthropic).
	// AnthropicModel drives both the `--model` CLI flag and the ANTHROPIC_MODEL env var seen by
	// the claude subprocess. Non-empty values override the same keys in ClaudeEnvRaw.
	AnthropicBaseURL   string                `required:"false" arg:"anthropic-base-url"   env:"ANTHROPIC_BASE_URL"   usage:"Anthropic-compatible API base URL"`
	AnthropicAuthToken string                `required:"false" arg:"anthropic-auth-token" env:"ANTHROPIC_AUTH_TOKEN" usage:"Bearer token for ANTHROPIC_BASE_URL"                                  display:"length"`
	AnthropicModel     claudelib.ClaudeModel `required:"false" arg:"anthropic-model"      env:"ANTHROPIC_MODEL"      usage:"Model name; also exposed to the claude subprocess as ANTHROPIC_MODEL"                  default:"sonnet"`

	// Branch for Kafka result delivery
	Branch base.Branch `required:"false" arg:"branch" env:"BRANCH" usage:"branch"`

	// TopicPrefix is an explicit Kafka topic prefix, independent of Branch.
	TopicPrefix base.TopicPrefix `required:"false" arg:"topic-prefix" env:"TOPIC_PREFIX" usage:"Explicit Kafka topic prefix; empty means unprefixed topics"`

	// Phase to run (framework requires explicit phase)
	Phase domain.TaskPhase `required:"false" arg:"phase" env:"PHASE" usage:"Agent phase: planning | execution | ai_review" default:"execution"`

	// GitHub token for authenticated clones + REST API calls (planning phase).
	// Used as the raw fallback credential when GitHub App creds are absent
	// (local cmd/run-task path where the operator exports `gh auth token`).
	GhToken string `required:"false" arg:"gh-token" env:"GH_TOKEN" usage:"GitHub token for clone + PR inspection (raw fallback when App creds unset)" display:"length"`

	// GitHub App authentication. When APP_ID, INSTALLATION_ID, and a PEM (file
	// or inline) are all set, the pod mints a short-lived installation access
	// token at startup and forwards it to every git/gh subprocess as GH_TOKEN.
	// The cluster pod sets these (GH_TOKEN is empty there); locally they are
	// absent and the agent falls back to the raw GhToken above.
	AppID          int64  `required:"false" arg:"app-id"          env:"APP_ID"          usage:"GitHub App ID (numeric); enables App auth when set with INSTALLATION_ID + PEM"`
	InstallationID int64  `required:"false" arg:"installation-id" env:"INSTALLATION_ID" usage:"GitHub App Installation ID (numeric)"`
	PEMKeyFile     string `required:"false" arg:"pem-key-file"    env:"PEM_KEY_FILE"    usage:"Path to the GitHub App private key (PEM file mounted from k8s Secret)"`
	PEMKey         string `required:"false" arg:"pem-key"         env:"PEM_KEY"         usage:"GitHub App private key (PEM) as env var content; mutually exclusive with PEM_KEY_FILE" display:"length"`

	// Workdir paths for bare-clone cache and per-task worktrees. Both are
	// REQUIRED here, with no compiled-in default.
	//
	// The pod runs as the image's unprivileged `node` user against a root-owned
	// `/`, so the former `default:"/repos"` / `default:"/work"` resolved to an
	// unwritable root: every `git worktree add` then failed with EACCES minutes
	// into the run, naming no cause. Startup validation now fails immediately
	// and names the variable. This binary is the pod entry point and requires
	// explicit, writable paths; cmd/run-task — the local CLI — keeps its
	// ~/.cache fallback, where a default is the point.
	ReposPath string `required:"true" arg:"repos-path" env:"REPOS_PATH" usage:"Root path for bare-clone cache (required; no default)"`
	WorkPath  string `required:"true" arg:"work-path"  env:"WORK_PATH"  usage:"Root path for per-task worktrees (required; no default)"`

	// Kafka delivery (optional — only active when TASK_ID is set)
	KafkaBrokers libkafka.Brokers        `required:"false" arg:"kafka-brokers" env:"KAFKA_BROKERS" usage:"Comma separated list of Kafka brokers"`
	TaskID       agentlib.TaskIdentifier `required:"false" arg:"task-id"       env:"TASK_ID"       usage:"Agent task identifier for publishing results back to task controller"`

	PushgatewayURL string `required:"false" arg:"pushgateway-url" env:"PUSHGATEWAY_URL" usage:"Prometheus PushGateway URL"                                         default:"http://pushgateway:9090"`
	TaskType       string `required:"false" arg:"task-type"       env:"TASK_TYPE"       usage:"Task type label for metric grouping"                                default:"unknown"`
	Cluster        string `required:"false" arg:"cluster"         env:"CLUSTER"         usage:"Cluster name stamped as the cluster label on github_api_* counters" default:"nuke"`
}

func (a *application) Run(ctx context.Context, _ libsentry.Client) error {
	registry := prometheus.NewRegistry()
	jobMetrics := libmetrics.NewJobMetrics(registry, libtime.NewCurrentDateTime())
	githubAPIRecorder := a.newGitHubAPIRecorder(registry)
	pusher := push.New(a.PushgatewayURL, libmetrics.BuildJobMetricsName(agentName)).
		Grouping("agent", agentName).
		Grouping("task_type", a.TaskType).
		Collector(registry)
	defer a.pushMetrics(ctx, pusher, githubAPIRecorder)
	start := libtime.NewCurrentDateTime().Now().Time()

	glog.V(2).Infof("github-dark-factory-agent started phase=%s", a.Phase)

	// Resolve the GitHub credential (App IAT or raw GH_TOKEN fallback) and make
	// it usable by every git/gh subprocess. See prepareAuth.
	resolvedToken, err := a.prepareAuth(ctx)
	if err != nil {
		jobMetrics.RecordRun(agentlib.AgentStatusFailed)
		jobMetrics.RecordDuration(time.Since(start))
		return err
	}

	deliverer := delivery.NewNoopResultDeliverer()
	if a.TaskID != "" {
		if len(a.KafkaBrokers) == 0 {
			jobMetrics.RecordRun(agentlib.AgentStatusFailed)
			jobMetrics.RecordDuration(time.Since(start))
			return errors.Errorf(ctx, "KAFKA_BROKERS must be set when TASK_ID is set")
		}
		syncProducer, err := factory.CreateSyncProducer(ctx, a.KafkaBrokers)
		if err != nil {
			jobMetrics.RecordRun(agentlib.AgentStatusFailed)
			jobMetrics.RecordDuration(time.Since(start))
			return errors.Wrap(ctx, err, "create sync producer")
		}
		defer func() {
			if err := syncProducer.Close(); err != nil {
				glog.Warningf("close sync producer failed: %v", err)
			}
		}()
		deliverer = factory.CreateKafkaResultDeliverer(
			syncProducer, a.TopicPrefix, a.TaskID, a.TaskContent,
			libtime.NewCurrentDateTime(),
		)
	}

	claudeEnv := a.buildClaudeEnv(resolvedToken)

	repoManager := factory.CreateRepoManager(a.ReposPath, a.WorkPath, resolvedToken)
	githubClient := factory.CreateGitHubClient(resolvedToken, githubAPIRecorder)
	claudeProber := factory.CreateClaudeProber(a.ClaudeConfigDir)
	provider := factory.CreateAgentProvider(
		a.ClaudeConfigDir,
		a.AgentDir,
		a.AnthropicModel,
		resolvedToken,
		githubAPIRecorder,
		claudeEnv,
		repoManager,
		githubClient,
		claudeProber,
		// Re-mint before the push: the installation token is minted once here at
		// startup and expires after 60 minutes, but a lifecycle run routinely
		// takes longer, so the final push would be refused as an invalid token.
		a.resolveAuth,
	)
	agent, err := provider.Get(ctx, agentlib.TaskType(a.TaskType))
	if err != nil {
		jobMetrics.RecordRun(agentlib.AgentStatusFailed)
		jobMetrics.RecordDuration(time.Since(start))
		return errors.Wrap(ctx, err, "select agent for task_type")
	}

	result, err := agent.Run(ctx, a.Phase, a.TaskContent, deliverer)
	if err != nil {
		jobMetrics.RecordRun(agentlib.AgentStatusFailed)
		jobMetrics.RecordDuration(time.Since(start))
		return errors.Wrap(ctx, err, "agent run failed")
	}
	jobMetrics.RecordRun(result.Status)
	jobMetrics.RecordDuration(time.Since(start))
	return finishRun(ctx, result, a.Phase)
}

// pushMetrics pushes the collected metrics at process exit. A push failure is
// logged, not returned: Run has already produced its result by then.
//
// The pushgateway replaces the group's series on every push, so the previous
// group's counter values are read back and added to this run's counters first:
// the pushed value is then cumulative across runs and increase() counts each
// run instead of reading a flat series. A failed read-back is logged and the
// run still pushes its own values.
func (a *application) pushMetrics(
	ctx context.Context,
	pusher *push.Pusher,
	recorder dfpkg.GitHubAPIRecorder,
) {
	if err := dfpkg.AccumulatePreviousCounters(
		ctx, nil, a.PushgatewayURL, a.pushGroupLabels(), recorder,
	); err != nil {
		glog.Warningf("accumulate previous github api counters failed: %v", err)
	}
	if err := pusher.PushContext(ctx); err != nil {
		glog.Warningf("prometheus push failed: %v", err)
		return
	}
	glog.V(2).Infof("prometheus push completed")
}

// pushGroupLabels returns the pushgateway grouping labels of this run's group,
// used to read the previous run's counter values back before the push.
func (a *application) pushGroupLabels() map[string]string {
	return map[string]string{
		"job":       libmetrics.BuildJobMetricsName(agentName),
		"agent":     agentName,
		"task_type": a.TaskType,
	}
}

// finishRun publishes the agent's result and then decides the Job's exit code.
// It exists as one call so Run stays within its funlen budget.
func finishRun(
	ctx context.Context,
	result *agentlib.Result,
	phase domain.TaskPhase,
) error {
	if err := agentlib.PrintResult(ctx, result); err != nil {
		return err
	}
	return exitErrorForStatus(ctx, result.Status, phase)
}

// exitErrorForStatus returns a non-nil error when the agent's published status
// must fail the Job, and nil when the Job may exit 0.
//
// A failed result is still published to the task, but the Job must also exit
// non-zero. The executor records a phase success on exit 0 alone (IsJobSucceeded
// in agent-task-executor's job_watcher), so returning nil here makes a failed run
// indistinguishable from a completed one: the failure is written as a phase
// success, and once the success grace expires the task is parked at human_review
// as though a human had parked it deliberately (2026-11-03, task ceb79961: a Job
// that published Status=failed for a git clone error exited 0 and parked the
// task).
//
// needs_input is deliberately NOT a failure: parking for a human answer is that
// status's intent, and it reaches the same park path on purpose.
func exitErrorForStatus(
	ctx context.Context,
	status agentlib.AgentStatus,
	phase domain.TaskPhase,
) error {
	if status == agentlib.AgentStatusFailed {
		return errors.Errorf(
			ctx,
			"agent reported status %q for phase %q",
			status,
			phase,
		)
	}
	return nil
}

// buildClaudeEnv assembles the Claude CLI subprocess env from the raw env
// pairs plus the Anthropic provider-routing overrides. resolvedToken, when
// non-empty, is threaded in as GH_TOKEN — the ai_review phase's Claude
// subprocess shells `gh pr view/diff`, and the runner strips pod env to an
// allowlist, so the token must be passed explicitly (os.Setenv in prepareAuth
// covers the dark-factory daemon path, not the Claude runner).
func (a *application) buildClaudeEnv(resolvedToken string) map[string]string {
	claudeEnv := envparse.KeyValuePairs(a.ClaudeEnvRaw)
	if claudeEnv == nil {
		claudeEnv = map[string]string{}
	}
	if a.AnthropicBaseURL != "" {
		claudeEnv["ANTHROPIC_BASE_URL"] = a.AnthropicBaseURL
	}
	if a.AnthropicAuthToken != "" {
		claudeEnv["ANTHROPIC_AUTH_TOKEN"] = a.AnthropicAuthToken
	}
	if a.AnthropicModel != "" {
		claudeEnv["ANTHROPIC_MODEL"] = a.AnthropicModel.String()
	}
	if resolvedToken != "" {
		claudeEnv["GH_TOKEN"] = resolvedToken
	}
	return claudeEnv
}

// prepareAuth resolves the GitHub credential and makes it usable by every
// git/gh subprocess: it exports GH_TOKEN (covering the dark-factory daemon,
// which inherits os.Environ() for its `git push`) and installs git's credential
// helper via `gh auth setup-git`. Returns the resolved token for the
// RepoManager / GitHub client / gh-token preflight wiring.
func (a *application) prepareAuth(ctx context.Context) (string, error) {
	resolvedToken, err := a.resolveAuth(ctx)
	if err != nil {
		return "", err
	}
	// resolvedToken is always non-empty here (resolveAuth errors otherwise), but
	// guard defensively — an empty GH_TOKEN would mislead the daemon subprocess.
	if resolvedToken != "" {
		if err := os.Setenv("GH_TOKEN", resolvedToken); err != nil {
			return "", errors.Wrap(ctx, err, "export GH_TOKEN")
		}
	}
	if err := githubauth.NewGhAuthSetupGit(resolvedToken).Setup(ctx); err != nil {
		return "", errors.Wrap(ctx, err, "gh auth setup-git")
	}
	// A file the daemon re-reads outlives the token bound into gh's helper: the
	// installation token expires after 60 minutes and the lifecycle daemon keeps
	// its startup environment, so a long run's own `git fetch` would use a dead
	// token (2026-11-03, bborbe/trading#433).
	if err := githubauth.NewFileBackedHelper(resolvedToken).Setup(ctx); err != nil {
		return "", errors.Wrap(ctx, err, "configure file-backed credential helper")
	}
	return resolvedToken, nil
}

// resolveAuth resolves the GitHub credential forwarded to every git/gh
// subprocess. It prefers GitHub App authentication: when APP_ID,
// INSTALLATION_ID, and a PEM (file or inline) are all set, it mints a
// short-lived installation access token via githubapp.MintIAT. Otherwise it
// falls back to the raw GH_TOKEN input — the local cmd/run-task path where the
// operator exports `gh auth token`. When neither is configured it returns a
// clear error, since the agent cannot clone or push without a credential.
//
// The token is a runtime value (not a config input), so it is returned to the
// caller rather than stored on the argument-parsed application struct —
// argument/v2 panics when reflecting over unexported struct fields at startup.
func (a *application) resolveAuth(ctx context.Context) (string, error) {
	hasPEMFile := a.PEMKeyFile != ""
	if a.useGitHubApp() {
		appCfg := githubapp.Config{AppID: a.AppID, InstallationID: a.InstallationID}
		if hasPEMFile {
			appCfg.PEMPath = a.PEMKeyFile
		} else {
			appCfg.PEM = []byte(a.PEMKey)
		}
		// Startup auth must not be killed by the task's work deadline: mint on a
		// fresh bounded context (keeps ctx values, drops the caller's
		// deadline/cancel) so a near-deadline task can't fail the token mint.
		mintCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		iat, err := githubapp.MintIAT(mintCtx, appCfg)
		if err != nil {
			return "", errors.Wrap(ctx, err, "mint github app iat")
		}
		glog.V(2).Infof(
			"github-dark-factory-agent auth mode=github-app app_id=%d installation_id=%d",
			a.AppID, a.InstallationID,
		)
		return iat, nil
	}
	if a.GhToken != "" {
		glog.V(2).Infof("github-dark-factory-agent auth mode=gh-token (raw GH_TOKEN fallback)")
		return a.GhToken, nil
	}
	return "", errors.Errorf(
		ctx,
		"github-dark-factory-agent auth: no credentials configured — set GitHub App creds (APP_ID, INSTALLATION_ID, PEM_KEY_FILE or PEM_KEY) or GH_TOKEN",
	)
}

// useGitHubApp reports whether App auth is fully configured: an App id, an
// installation id, and a PEM (file or inline).
func (a *application) useGitHubApp() bool {
	return a.AppID != 0 && a.InstallationID != 0 && (a.PEMKeyFile != "" || a.PEMKey != "")
}

// credentialLabel is the value stamped as the github_api_* credential label:
// the App id when App auth is in use, otherwise the literal "pat". A raw token
// is never used as a label.
func (a *application) credentialLabel() string {
	if a.useGitHubApp() {
		return strconv.FormatInt(a.AppID, 10)
	}
	return "pat"
}

// newGitHubAPIRecorder binds the GitHub API recorder to registry, stamping the
// service, credential, and cluster labels this process runs under. The pusher
// already collects registry, so the counters ride the existing push at exit.
func (a *application) newGitHubAPIRecorder(
	registry prometheus.Registerer,
) dfpkg.GitHubAPIRecorder {
	return dfpkg.NewGitHubAPIRecorder(registry, dfpkg.GitHubAPILabels{
		Service:    agentName,
		Credential: a.credentialLabel(),
		Cluster:    a.Cluster,
	})
}
