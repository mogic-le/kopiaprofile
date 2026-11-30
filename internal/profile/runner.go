package profile

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/mogic-le/kopiaprofile/internal/config"
	"github.com/mogic-le/kopiaprofile/internal/lock"
	"github.com/mogic-le/kopiaprofile/internal/monitor"
	"github.com/mogic-le/kopiaprofile/internal/secrets"
	"github.com/mogic-le/kopiaprofile/internal/types"
	"github.com/mogic-le/kopiaprofile/internal/wrapper"
)

// Phase identifies the lifecycle point of a hook.
type Phase string

const (
	PhaseBefore    Phase = "before"
	PhaseAfter     Phase = "after"
	PhaseAfterFail Phase = "after-fail"
	PhaseFinally   Phase = "finally"
)

// RunOptions configure a single profile run.
type RunOptions struct {
	Profile   config.Profile
	Command   []string // kopia subcommand + args, e.g. ["snapshot", "create"]
	Writer    io.Writer
	ErrWriter io.Writer
	Logger    *slog.Logger
	// SkipHooks disables run-before/run-after/run-after-fail/run-finally.
	SkipHooks bool
	// SkipLock disables the per-profile file lock.
	SkipLock bool
	// Stdin lets the caller pipe data to kopia (e.g. pg_dump).
	Stdin io.Reader
	// Timeout aborts the kopia invocation after the given duration.
	Timeout time.Duration
	// DryRun only prints the kopia command that would be executed.
	DryRun bool
	// PasswordSource overrides profile.Password. If nil, the profile's
	// own password configuration is used.
	PasswordSource secrets.Loader
	// MonitorManager is invoked with the result of the run. May be nil.
	MonitorManager *monitor.Manager

	// PreCommands, if non-empty, are run in order BEFORE the main kopia
	// command and before any run-before hook. Used by the `copy` action
	// to connect to the source repository first, and by `snapshot` to
	// sync the global ignore-rule policy. Multiple, separately-invoked
	// commands rather than one combined invocation: kopia's own "policy
	// set --clear-ignore --add-ignore=..." silently drops every
	// --add-ignore when --clear-ignore is present in the SAME
	// invocation - clearing and adding must be two separate kopia
	// processes. The runner blocks on each in sequence and treats a
	// non-zero exit as fatal (aborting before the next PreCommand or
	// the main command).
	PreCommands [][]string
	// PrePassword is the KOPIA_PASSWORD to set for the PreCommand.
	// Use a different password than the main one when the source and
	// target repositories have different passwords.
	PrePassword string
	// PreKopiaConfigDir is the --config-file directory used for the
	// pre-command. Defaults to the main profile's KopiaConfigDir
	// if empty. The `copy` action uses this to keep the source's
	// kopia.config isolated from the target's.
	PreKopiaConfigDir string
	// PreCacheDir is the --cache-directory for the pre-command.
	// Defaults to the main profile's CacheDir if empty.
	PreCacheDir string
	// PreMaintenance runs a quick `kopia maintenance run` once per
	// attempt, after the PreCommands and before the profile lock. Best
	// effort: a failure is logged and the run goes on.
	//
	// kopia only runs quick maintenance as the auto-maintenance at the
	// end of a snapshot that completed, and index compaction lives
	// there. A repository whose snapshots stop completing (timeout, OOM
	// kill) therefore stops compacting, every index flush adds blobs, the
	// next snapshot gets slower, and the loop closes. Observed live: six
	// weeks without compaction, 3561 uncompacted index blobs, no
	// snapshot finishing inside 24h. Compaction only writes, so an
	// object lock does not stand in its way.
	//
	// Before the lock on purpose: a previous run still holding the
	// profile lock is exactly when compaction is overdue. kopia
	// serialises maintenance itself with a local flock next to the
	// repository config and returns quietly when it is already held.
	PreMaintenance bool
	// Warnings are non-fatal findings the caller made before invoking
	// Run (e.g. mounts.DetectDuplicates results). They are copied
	// through to the Result and on to the monitor status file/push, but
	// never affect ExitCode or Err.
	Warnings []string

	// RetryAttempts is the TOTAL number of attempts, including the
	// first. 0 and 1 both mean "run once". A repeat only happens under
	// the narrow condition in retryable(): the attempt failed and no
	// snapshot reached the repository.
	RetryAttempts int
	// RetryDelay is the wait between two attempts. Interruptible via
	// ctx.
	RetryDelay time.Duration
}

// Result is the outcome of a profile run.
type Result struct {
	Profile  string
	Command  string
	ExitCode int
	Duration time.Duration
	StartAt  time.Time
	EndAt    time.Time
	Hooks    []HookResult
	Kopia    *wrapper.Result
	Err      error
	Warnings []string
	// Attempts is how often the run was executed, 1 when nothing was
	// repeated. Everything else in this struct describes the LAST
	// attempt; StartAt is the first attempt's start, so Duration spans
	// the retry delays as well.
	Attempts int
	// MaintenanceRetries is how many extra `kopia maintenance run`
	// invocations MaintenanceRetrySection triggered after a snapshot
	// that succeeded but whose folded-in maintenance did not. 0 means
	// either nothing needed it or maintenance-retry is unconfigured.
	MaintenanceRetries int
}

// HookResult records the execution of a single hook.
type HookResult struct {
	Phase    Phase
	Command  string
	ExitCode int
	Err      error
}

// Run executes the profile. It is the single entry point for any
// `kopiaprofile <profile> <command>` invocation.
func Run(ctx context.Context, opts RunOptions) (*Result, error) {
	if opts.Profile.Name == "" {
		return nil, errors.New("profile runner: profile name is empty")
	}
	if len(opts.Command) == 0 {
		return nil, errors.New("profile runner: command is empty")
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	res := &Result{
		Profile:  opts.Profile.Name,
		Command:  strings.Join(opts.Command, " "),
		StartAt:  time.Now(),
		Warnings: opts.Warnings,
	}
	// Set ExitCode to the kopia result's exit code as we discover it.
	defer func() {
		res.EndAt = time.Now()
		res.Duration = res.EndAt.Sub(res.StartAt)
		if opts.MonitorManager == nil {
			return
		}
		// A run that could not get the lock never touched the repository,
		// so it has nothing to say about the state of the backup. Writing
		// the status file anyway destroys the record of the run that
		// actually did something - and replaces its end_at with "now", so
		// a monitoring check that alerts on the age of the last backup
		// sees a fresh timestamp for a backup that never happened.
		//
		// Observed live: a multi-hour initial snapshot was still running
		// and holding the lock, and every scheduled run behind it
		// overwrote the status file with exit_code 0 plus
		// error "acquiring lock: lock: already held".
		//
		// Leaving the previous status in place is the safe behaviour: the
		// overlapping run still fails visibly to whatever scheduled it,
		// and if the holder never finishes, the untouched end_at ages past
		// the warning/critical thresholds on its own, which is exactly the
		// alert that should fire.
		if errors.Is(res.Err, lock.ErrLocked) {
			opts.Logger.Warn("not writing monitor status: lock held by another run",
				"profile", opts.Profile.Name)
			return
		}
		opts.MonitorManager.Run(ctx, resultToMonitor(res), slogToLogger(opts.Logger))
	}()

	attempts := opts.RetryAttempts
	if attempts < 1 {
		attempts = 1
	}
	for attempt := 1; ; attempt++ {
		res.Attempts = attempt
		// Everything below describes one attempt. Without the reset a
		// repeated run would append its hooks to the previous attempt's
		// and keep a stale error next to a successful kopia result.
		res.Hooks = nil
		res.Kopia = nil
		res.Err = nil
		res.ExitCode = 0

		err := runOnce(ctx, opts, res)
		if err == nil || attempt >= attempts || !retryable(opts, res) {
			if err != nil && maintenanceOnlyFailure(res.Kopia) {
				err = retryMaintenance(ctx, opts, res)
			}
			return res, err
		}
		opts.Logger.Warn("run failed without writing a snapshot, retrying",
			"profile", opts.Profile.Name,
			"attempt", attempt,
			"of", attempts,
			"delay", opts.RetryDelay,
			"err", err)
		select {
		case <-ctx.Done():
			// Keep the attempt's own error: it is what actually went
			// wrong, the cancelled wait is a consequence.
			return res, res.Err
		case <-time.After(opts.RetryDelay):
		}
	}
}

// retryable reports whether a failed attempt is worth repeating.
//
// Three conditions, each of which excludes a case where a repeat is useless
// or harmful:
//
// The action must be a snapshot. For any other action there is no "was
// something written" signal, so the check below would say "nothing written"
// for every failure and turn every failing restore or check into a repeated
// one.
//
// No snapshot may have reached the repository. If one is in there, the failure
// came after the backup itself - in practice the auto-maintenance, whose exit
// code kopia folds into the snapshot's (cli/app.go). Repeating that runs the
// same failing cleanup again and buys nothing, while the backup that matters
// already exists.
//
// The lock must not be held by someone else. Another run is working on this
// repository; waiting an hour and colliding with it a second time is not a
// retry, it is noise.
func retryable(opts RunOptions, res *Result) bool {
	if res.Err == nil {
		return false
	}
	if errors.Is(res.Err, lock.ErrLocked) {
		return false
	}
	if len(opts.Command) == 0 || (opts.Command[0] != "snapshot" && opts.Command[0] != "snap") {
		return false
	}
	return !snapshotCreated(res.Kopia)
}

// snapshotMarker is what kopia prints once per source it has snapshotted.
// Same marker the Icinga check uses on the status file's stderr tail, so both
// answer "did a snapshot reach the repository" identically.
const snapshotMarker = "Created snapshot with root "

func snapshotCreated(r *wrapper.Result) bool {
	return r != nil && strings.Contains(r.Stderr, snapshotMarker)
}

// maintenanceOnlyFailureMarker is the point in kopia's own output where a
// failure means "the snapshot committed, only the auto-maintenance
// afterwards did not" - see cli/app.go's repositoryWriterActionWithMaintenance,
// which folds a maintenance error into the same exit code as the snapshot.
const maintenanceOnlyFailureMarker = "running auto-maintenance:"

// maintenanceOnlyFailure reports whether res describes exactly that case.
// This is the condition MaintenanceRetrySection exists for - retryable()
// deliberately refuses to repeat the whole snapshot for it, since the backup
// itself is already safe and repeating would only re-run the same failing
// cleanup.
func maintenanceOnlyFailure(r *wrapper.Result) bool {
	return snapshotCreated(r) && strings.Contains(r.Stderr, maintenanceOnlyFailureMarker)
}

// retryMaintenance is called only after a run whose snapshot succeeded but
// whose folded-in auto-maintenance did not (maintenanceOnlyFailure). It
// invokes `kopia maintenance run` on its own, spaced MaintenanceRetryDelay
// apart, up to MaintenanceRetryAttempts times.
//
// Why a separate invocation instead of kopia's own retry: kopia already
// retries a single blob read several times over a few seconds
// (internal/retry in the kopia fork), which does not cover the disturbance
// this targets - an S3 metadata read occasionally answering HTTP 200 with
// the correct Content-Length and an empty body, self-resolving after
// minutes. A fresh `kopia maintenance run` gets kopia's retry budget again
// from zero, so spacing a few of them minutes apart reaches the same effect
// without changing kopia's own retry code, which is not ours to carry
// Mogic-specific tuning in.
//
// Leaves res.Err untouched (the original snapshot-run error) unless an extra
// attempt actually succeeds, in which case it is cleared and a note is
// appended to res.Kopia.Stderr - the snapshot's own "Created snapshot..."
// line stays intact for anything reading the status file's stderr_tail
// (the Icinga check, this package's own snapshotCreated).
func retryMaintenance(ctx context.Context, opts RunOptions, res *Result) error {
	attempts := opts.Profile.MaintenanceRetry.Attempts
	if attempts <= 0 {
		return res.Err
	}
	delay := 2 * time.Minute
	if d := opts.Profile.MaintenanceRetry.Delay; d != "" {
		if parsed, perr := time.ParseDuration(d); perr == nil {
			delay = parsed
		}
	}
	if opts.PasswordSource == nil {
		opts.PasswordSource = secrets.FromProfile(opts.Profile)
	}
	password, perr := opts.PasswordSource.Load()
	if perr != nil {
		// Can't even try without a password - report the original failure.
		return res.Err
	}
	binary := opts.Profile.KopiaBinary
	if binary == "" {
		binary = "kopia"
	}
	// res.Err/res.ExitCode/res.Kopia are left exactly as runOnce set them
	// unless an attempt below succeeds. In particular res.Kopia keeps the
	// snapshot's own "Created snapshot..." line even if every attempt here
	// also fails - the backup is safe regardless, and anything reading the
	// status file's stderr_tail needs that marker intact either way.
	for i := 1; i <= attempts; i++ {
		select {
		case <-ctx.Done():
			return res.Err
		case <-time.After(delay):
		}
		res.MaintenanceRetries = i
		r, werr := wrapper.New(wrapper.Options{
			KopiaBinary: binary,
			Profile:     opts.Profile,
			Command:     []string{"maintenance", "run"},
			Password:    password,
			Timeout:     opts.Timeout,
		})
		if werr != nil {
			continue
		}
		opts.Logger.Warn("snapshot ok but auto-maintenance failed, retrying maintenance on its own",
			"profile", opts.Profile.Name,
			"attempt", i,
			"of", attempts,
			"delay", delay)
		_, merr := r.Run(ctx)
		if merr == nil {
			res.Err = nil
			res.ExitCode = 0
			res.Kopia.Stderr += fmt.Sprintf(
				"\nkopiaprofile: auto-maintenance retried on its own and succeeded (attempt %d of %d)\n",
				i, attempts)
			return nil
		}
	}
	return res.Err
}

// preMaintenanceTimeout caps the quick maintenance before a snapshot. Quick
// maintenance compacts at most one epoch per run (823 index blobs took 1m27s
// live), so an hour only runs out on a hung invocation, and a hung
// invocation must not eat the snapshot's window.
const preMaintenanceTimeout = time.Hour

// runPreMaintenance runs the quick maintenance described at
// RunOptions.PreMaintenance. It never fails the run: the snapshot is what
// matters, and kopia's own auto-maintenance gets another chance after it.
// Not recorded in Result.Warnings either, because that turns a successful
// backup into an Icinga WARNING; a lasting failure shows up as the
// snapshot slowing down, which the check already catches.
func runPreMaintenance(ctx context.Context, opts RunOptions, password string) {
	if opts.DryRun {
		opts.Logger.Info("dry-run: would run quick maintenance before the snapshot",
			"profile", opts.Profile.Name)
		return
	}
	binary := opts.Profile.KopiaBinary
	if binary == "" {
		binary = "kopia"
	}
	timeout := preMaintenanceTimeout
	if opts.Timeout > 0 && opts.Timeout < timeout {
		timeout = opts.Timeout
	}
	r, err := wrapper.New(wrapper.Options{
		KopiaBinary: binary,
		Profile:     opts.Profile,
		Command:     []string{"maintenance", "run"},
		Password:    password,
		Stdout:      opts.Writer,
		Stderr:      opts.ErrWriter,
		Timeout:     timeout,
	})
	if err != nil {
		opts.Logger.Warn("quick maintenance before snapshot not started",
			"profile", opts.Profile.Name, "err", err)
		return
	}
	opts.Logger.Info("running quick maintenance before snapshot", "command", r.Command())
	if _, err := r.Run(ctx); err != nil {
		opts.Logger.Warn("quick maintenance before snapshot failed, continuing with the snapshot",
			"profile", opts.Profile.Name, "err", err)
	}
}

// runOnce is a single attempt: pre-commands, password, pre-maintenance, lock,
// hooks and the kopia invocation. It records everything in res and returns
// res.Err.
func runOnce(ctx context.Context, opts RunOptions, res *Result) error {
	// Run pre-commands in order (e.g. "kopia repository connect <source>"
	// for the copy action). Failure here is fatal; we don't run
	// run-fail hooks for a pre-command because the main command never
	// ran.
	for _, preCommand := range opts.PreCommands {
		if len(preCommand) == 0 {
			continue
		}
		preBinary := opts.Profile.KopiaBinary
		if preBinary == "" {
			preBinary = "kopia"
		}
		// Build a synthetic profile that has the source's
		// kopia-config-dir and cache-dir so the pre-command
		// doesn't pollute the target's kopia.config.
		preProfile := opts.Profile
		if opts.PreKopiaConfigDir != "" {
			preProfile.KopiaConfigDir = opts.PreKopiaConfigDir
		}
		if opts.PreCacheDir != "" {
			preProfile.CacheDir = opts.PreCacheDir
		}
		preRunner, perr := wrapper.New(wrapper.Options{
			KopiaBinary: preBinary,
			Profile:     preProfile,
			Command:     preCommand,
			Password:    opts.PrePassword,
			Stdin:       opts.Stdin,
			Stdout:      opts.Writer,
			Stderr:      opts.ErrWriter,
			Timeout:     opts.Timeout,
		})
		if perr != nil {
			res.Err = perr
			return res.Err
		}
		opts.Logger.Info("running pre-command", "command", preRunner.Command())
		preRes, prerr := preRunner.Run(ctx)
		res.Kopia = preRes
		if prerr != nil {
			res.Err = prerr
			res.ExitCode = preRes.ExitCode
			return res.Err
		}
	}

	// Load password
	if opts.PasswordSource == nil {
		opts.PasswordSource = secrets.FromProfile(opts.Profile)
	}
	password, err := opts.PasswordSource.Load()
	if err != nil {
		res.Err = fmt.Errorf("loading password: %w", err)
		return res.Err
	}

	if opts.PreMaintenance {
		runPreMaintenance(ctx, opts, password)
	}

	// Acquire lock
	var l *lock.Lock
	if !opts.SkipLock {
		l, err = lock.Acquire(lock.Options{
			Path:          resolveLockPath(opts.Profile),
			ForceInactive: opts.Profile.Lock.ForceInactive,
		})
		if err != nil {
			res.Err = fmt.Errorf("acquiring lock: %w", err)
			return res.Err
		}
		defer func() {
			if relErr := l.Release(); relErr != nil {
				opts.Logger.Warn("releasing lock", "err", relErr)
			}
		}()
	}

	// Run run-before
	hookErr := runHook(ctx, opts, PhaseBefore, opts.Profile.RunBefore, res)
	if hookErr != nil {
		res.Err = hookErr
		// run-finally is best-effort: if the run-before hook failed
		// there is no point in surfacing a second error to the user,
		// the failure of the original hook is the actionable one.
		_ = runHook(ctx, opts, PhaseFinally, opts.Profile.RunFinally, res) //nolint:errcheck
		return res.Err
	}

	// Build & run kopia
	binary := opts.Profile.KopiaBinary
	if binary == "" {
		binary = "kopia"
	}
	// Tee kopia's own stdout/stderr into a per-profile progress log so
	// `kopiaprofile <profile> watch` can report on a run in progress
	// (or the tail end of the last one) without a long-lived server
	// process - see internal/progress and cmd/watch.go. Opened
	// O_TRUNC: only the CURRENT (or most recent) run's output matters
	// here, unlike the monitor status file, which is a small, permanent
	// record - this file can grow to tens of MB over a multi-hour
	// backup and has no reason to accumulate across runs. Best-effort:
	// a failure to open it must never fail the actual backup.
	writer, errWriter := opts.Writer, opts.ErrWriter
	if progressPath := resolveProgressLogPath(opts.Profile); progressPath != "" {
		if pf, perr := os.OpenFile(progressPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600); perr == nil { // #nosec G304 -- path derived from the profile's own lock path
			defer pf.Close() //nolint:errcheck
			if opts.Writer != nil {
				writer = io.MultiWriter(opts.Writer, pf)
			} else {
				writer = pf
			}
			if opts.ErrWriter != nil {
				errWriter = io.MultiWriter(opts.ErrWriter, pf)
			} else {
				errWriter = pf
			}
		} else {
			opts.Logger.Warn("opening progress log", "path", progressPath, "err", perr)
		}
	}
	r, err := wrapper.New(wrapper.Options{
		KopiaBinary: binary,
		Profile:     opts.Profile,
		Command:     opts.Command,
		Password:    password,
		Stdin:       opts.Stdin,
		Stdout:      writer,
		Stderr:      errWriter,
		Timeout:     opts.Timeout,
	})
	if err != nil {
		res.Err = err
		_ = runHook(ctx, opts, PhaseFinally, opts.Profile.RunFinally, res) //nolint:errcheck
		return res.Err
	}
	opts.Logger.Debug("kopia argv", "command", r.Command())

	if opts.DryRun {
		opts.Logger.Info("dry-run: would execute", "argv", r.Command())
		res.Kopia = &wrapper.Result{ExitCode: 0}
		// runHook failure here is logged but does not change the
		// already-successful DryRun result. Errors from runHook
		// are surfaced through the monitor status file.
		_ = runHook(ctx, opts, PhaseAfter, opts.Profile.RunAfter, res)     //nolint:errcheck
		_ = runHook(ctx, opts, PhaseFinally, opts.Profile.RunFinally, res) //nolint:errcheck
		return nil
	}

	kopiaRes, kerr := r.Run(ctx)
	res.Kopia = kopiaRes
	if kerr != nil {
		res.Err = kerr
		res.ExitCode = kopiaRes.ExitCode
		// Same reasoning as the run-before path: a failure in
		// run-after-fail or run-finally is best-effort and does
		// not change the user-facing kopia error.
		_ = runHook(ctx, opts, PhaseAfterFail, opts.Profile.RunAfterFail, res) //nolint:errcheck
		_ = runHook(ctx, opts, PhaseFinally, opts.Profile.RunFinally, res)     //nolint:errcheck
		return res.Err
	}

	// Success path: run-after and run-finally are best-effort. We
	// do not want a misbehaving notification script to flip a
	// successful run into an error result; failures are recorded
	// in the monitor status file via runHook's own logging.
	_ = runHook(ctx, opts, PhaseAfter, opts.Profile.RunAfter, res)     //nolint:errcheck
	_ = runHook(ctx, opts, PhaseFinally, opts.Profile.RunFinally, res) //nolint:errcheck
	return nil
}

func runHook(ctx context.Context, opts RunOptions, phase Phase, cmd string, res *Result) error {
	if cmd == "" || opts.SkipHooks {
		return nil
	}
	hr := HookResult{Phase: phase, Command: cmd}
	res.Hooks = append(res.Hooks, hr)

	var hookCmd *exec.Cmd
	if runtime.GOOS == "windows" {
		hookCmd = exec.CommandContext(ctx, "cmd", "/c", cmd) // #nosec G204 -- user-supplied by design
	} else {
		hookCmd = exec.CommandContext(ctx, "/bin/sh", "-c", cmd) // #nosec G204 -- user-supplied by design
	}
	hookCmd.Env = append(os.Environ(), hookEnv(opts.Profile, res)...)
	if opts.Writer != nil {
		hookCmd.Stdout = opts.Writer
	}
	if opts.ErrWriter != nil {
		hookCmd.Stderr = opts.ErrWriter
	}
	if err := hookCmd.Run(); err != nil {
		exit := -1
		if ee, ok := err.(*exec.ExitError); ok {
			exit = ee.ExitCode()
		}
		// Update the last hook result with exit code
		res.Hooks[len(res.Hooks)-1].ExitCode = exit
		res.Hooks[len(res.Hooks)-1].Err = err
		opts.Logger.Error("hook failed", "phase", phase, "command", cmd, "err", err)
		return err
	}
	res.Hooks[len(res.Hooks)-1].ExitCode = 0
	return nil
}

func hookEnv(p config.Profile, res *Result) []string {
	status := "ok"
	if res.Err != nil {
		status = "fail"
	}
	return []string{
		"KOPIAPROFILE_PROFILE_NAME=" + p.Name,
		"KOPIAPROFILE_PROFILE_COMMAND=" + res.Command,
		"KOPIAPROFILE_STATUS=" + status,
		"KOPIAPROFILE_ERROR=" + errString(res.Err),
	}
}

func errString(e error) string {
	if e == nil {
		return ""
	}
	return e.Error()
}

// slogToLogger wraps an *slog.Logger as a monitor.Logger.
type monitorLogger struct{ inner *slog.Logger }

func (m monitorLogger) Errorf(format string, args ...interface{}) {
	m.inner.Error(fmt.Sprintf(format, args...))
}

// slogToLogger converts a *slog.Logger into a monitor.Logger.
func slogToLogger(l *slog.Logger) monitor.Logger {
	return monitorLogger{inner: l}
}

// resultToMonitor converts a profile.Result into a types.RunResult
// for the monitor package. The conversion is deliberately a copy so
// that the two types can evolve independently.
func resultToMonitor(r *Result) *types.RunResult {
	out := &types.RunResult{
		Profile:  r.Profile,
		Action:   r.Command,
		ExitCode: r.ExitCode,
		StartAt:  r.StartAt,
		EndAt:    r.EndAt,
		Duration: r.Duration,
		Hooks:    make([]types.RunHookResult, 0, len(r.Hooks)),
		Warnings: r.Warnings,
		Attempts: r.Attempts,
	}
	if host, err := os.Hostname(); err == nil {
		out.Hostname = host
	}
	if r.Err != nil {
		out.Error = r.Err.Error()
	}
	for _, h := range r.Hooks {
		hs := types.RunHookResult{
			Phase:    string(h.Phase),
			Command:  h.Command,
			ExitCode: h.ExitCode,
		}
		if h.Err != nil {
			hs.Error = h.Err.Error()
		}
		out.Hooks = append(out.Hooks, hs)
	}
	if r.Kopia != nil {
		out.Kopia = &types.KopiaResult{
			ExitCode: r.Kopia.ExitCode,
			Argv:     r.Command,
		}
		if len(r.Kopia.Stderr) > 4096 {
			out.Kopia.StderrTail = r.Kopia.Stderr[len(r.Kopia.Stderr)-4096:]
		} else {
			out.Kopia.StderrTail = r.Kopia.Stderr
		}
	}
	return out
}

// resolveLockPath returns the path of the lock file for the given
// profile. Profile.Lock.Path takes precedence; otherwise we default
// to ~/.cache/kopiaprofile/<profile>.lock.
func resolveLockPath(p config.Profile) string {
	if p.Lock.Path != "" {
		return expandHome(p.Lock.Path)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "kopiaprofile-"+p.Name+".lock")
	}
	return filepath.Join(home, ".cache", "kopiaprofile", p.Name+".lock")
}

// LockPath returns the path of the lock file for the given profile.
// Exported wrapper around resolveLockPath for cmd/watch.go.
func LockPath(p config.Profile) string {
	return resolveLockPath(p)
}

// ProgressLogPath returns the path of the progress log for the given
// profile - a sibling of its lock file (same directory, same base
// name, ".progress.log" instead of ".lock"), regardless of whether
// Profile.Lock.Path was customized. Exported for cmd/watch.go.
func ProgressLogPath(p config.Profile) string {
	return resolveProgressLogPath(p)
}

func resolveProgressLogPath(p config.Profile) string {
	lockPath := resolveLockPath(p)
	if lockPath == "" {
		return ""
	}
	ext := filepath.Ext(lockPath)
	return strings.TrimSuffix(lockPath, ext) + ".progress.log"
}

func expandHome(p string) string {
	if !strings.HasPrefix(p, "~") {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return p
	}
	return filepath.Join(home, strings.TrimPrefix(p, "~"))
}
