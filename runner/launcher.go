// Runner subprocess management. Each match (queued job whose labels fit
// this host) gets one runnerLauncher.Run() call: mint JIT config, exec
// the actions-runner binary with --jitconfig, wait for exit. Runner
// picks the one job, exits, auto-deregisters server-side.

package runner

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

type runnerLauncher struct {
	cfg    *Config
	gh     *ghClient
	logger *slog.Logger
	state  *daemonState
}

func newRunnerLauncher(cfg *Config, gh *ghClient, logger *slog.Logger, state *daemonState) *runnerLauncher {
	return &runnerLauncher{cfg: cfg, gh: gh, logger: logger, state: state}
}

// Run mints a JIT config for the given org and spawns ONE actions-runner
// subprocess with --jitconfig. Blocks until the runner exits.
func (r *runnerLauncher) Run(ctx context.Context, org string, repo Repo, job WorkflowJob) error {
	name := fmt.Sprintf("%s-%s-%s", r.cfg.HostName, org, randID(8))
	jit, err := r.gh.MintJITConfig(ctx, org, name, r.cfg.Labels, 1)
	if err != nil {
		return fmt.Errorf("mint jit: %w", err)
	}
	binary := r.runnerBinary()
	if _, err := os.Stat(binary); err != nil {
		return fmt.Errorf("runner binary %q: %w", binary, err)
	}
	if err := os.MkdirAll(r.cfg.WorkDir, 0o755); err != nil {
		return fmt.Errorf("mkdir work: %w", err)
	}

	r.state.StartJob(JobRecord{
		Org:          org,
		Repo:         repo.Name,
		WorkflowName: job.WorkflowName,
		JobName:      job.Name,
		JobID:        job.ID,
		RunnerName:   name,
		HTMLURL:      job.HTMLURL,
	})

	cmd := buildRunnerCommand(ctx, binary, r.cfg.RunnerDir, jit.EncodedJITConfig)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	r.logger.Info("runner.spawn",
		"org", org,
		"job", job.Name,
		"job_url", job.HTMLURL,
		"runner_name", name,
		"runner_id", jit.Runner.ID,
		"binary", binary,
	)
	if err := cmd.Start(); err != nil {
		r.state.EndJob(job.ID, true)
		return fmt.Errorf("start runner: %w", err)
	}
	err = cmd.Wait()
	if err != nil {
		// Non-zero exit is informational only — runner sometimes exits
		// non-zero when the job fails. Job failure is GitHub's concern.
		r.logger.Warn("runner.exit_nonzero", "org", org, "runner_name", name, "err", err.Error())
		r.state.EndJob(job.ID, true)
		return nil
	}
	r.logger.Info("runner.exit_ok", "org", org, "runner_name", name)
	r.state.EndJob(job.ID, false)
	return nil
}

// buildRunnerCommand builds the actions-runner subprocess with a strict
// allowlisted environment and passes the one-time JIT configuration via
// environment variables rather than raw argv (preventing exposure in
// world-readable /proc/<pid>/cmdline).
func buildRunnerCommand(ctx context.Context, binary, dir, encodedJIT string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, binary)
	cmd.Dir = dir
	env := append(sanitizedEnv(),
		"RUNNER_ALLOW_RUNASROOT=0",
		"DOTNET_CLI_TELEMETRY_OPTOUT=1",
		"DOTNET_NOLOGO=1",
	)
	if encodedJIT != "" {
		env = append(env,
			"RUNNER_JITCONFIG="+encodedJIT,
			"ACTIONS_RUNNER_INPUT_JITCONFIG="+encodedJIT,
		)
	}
	cmd.Env = env
	return cmd
}

func (r *runnerLauncher) runnerBinary() string {
	if r.cfg.RunnerBinary != "" {
		return r.cfg.RunnerBinary
	}
	switch runtime.GOOS {
	case "windows":
		return filepath.Join(r.cfg.RunnerDir, "run.cmd")
	default:
		return filepath.Join(r.cfg.RunnerDir, "run.sh")
	}
}

// runnerEnvAllowlist is the strict set of host environment variables forwarded
// to child actions-runner processes. Everything else (including host tokens,
// database DSNs, KMS keys, and kubeconfigs) is stripped by default.
var runnerEnvAllowlist = []string{
	"PATH",
	"HOME",
	"USER",
	"LANG",
	"LC_ALL",
	"TMPDIR",
	"GOPATH",
	"CARGO_HOME",
	"RUSTUP_HOME",
	"BUN_INSTALL",
}

// sanitizedEnv returns a strictly allowlisted subset of the host environment.
// Child actions-runner processes execute untrusted workflow code, so only
// explicit toolchain and locale variables are forwarded.
func sanitizedEnv() []string {
	out := make([]string, 0, len(runnerEnvAllowlist))
	for _, key := range runnerEnvAllowlist {
		if val, ok := os.LookupEnv(key); ok {
			out = append(out, key+"="+val)
		}
	}
	return out
}

func randID(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "xxxxxxxx"
	}
	return hex.EncodeToString(b)
}
