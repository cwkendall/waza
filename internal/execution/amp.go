package execution

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/microsoft/waza/internal/agentevent"
	"github.com/microsoft/waza/internal/copilotevents"
	"github.com/microsoft/waza/internal/models"
	"github.com/microsoft/waza/internal/secretvalues"
)

// AmpCLIPathEnv names the environment variable that overrides the Amp CLI
// executable. When unset, `amp` is resolved from PATH.
const AmpCLIPathEnv = "AMP_CLI_PATH"

// ampIsolationSettings is the complete settings file passed to every Amp run.
// It rejects all MCP servers, disables ambient global and Claude Code skills,
// and disables tools that reach outside the task workspace or the eval
// (other threads, web access, user prompts, notifications and updates).
const ampIsolationSettings = `{"amp.mcpPermissions":[{"matches":{"command":"*"},"action":"reject"},{"matches":{"url":"*"},"action":"reject"}],` +
	`"amp.skills.disableGlobalAgentsSkills":true,"amp.skills.disableClaudeCodeSkills":true,` +
	`"amp.tools.disable":["app_store_connect*","connect_*","artifact","ask_user_choice","code_exec","create_thread","load_prompt","mac_*","manage_amp","painter","read_thread","read_web_page","send_thread_message","set_thread_status","swap_orb","Task","subagent_stop","tool_search","wait_for_threads","web_search","view_media"],` +
	`"amp.notifications.enabled":false,"amp.updates.mode":"disabled"}` + "\n"

// errAmpFirstEventTimeout is the cancellation cause used when Amp emits no
// init line within ExecutionRequest.FirstEventTimeout.
var errAmpFirstEventTimeout = errors.New("no amp init event within first-event timeout")

const ampStderrTailBytes = 2048

// ampStartRetryDelays are the waits before each retry of a run whose amp
// process failed with a network error before any thread existed. Together
// (about 14 minutes) they ride out a transport outage of 10 to 20 minutes,
// such as bursts of ECONNRESET. Tune the schedule here; its length is the
// retry count.
var ampStartRetryDelays = []time.Duration{15 * time.Second, 60 * time.Second, 180 * time.Second, 300 * time.Second, 300 * time.Second}

// ampTransientStartErrors are lowercase stderr fragments that mark an amp
// start failure as a network or transient connection error. Any other start
// failure, such as a bad flag or missing credentials, is not retried.
var ampTransientStartErrors = []string{
	"econnreset", "econnrefused", "econnaborted", "etimedout", "eai_again",
	"enotfound", "enetunreach", "ehostunreach", "epipe",
	"socket hang up", "socket connection was closed", "connection reset",
	"connection refused", "connection closed", "network", "fetch failed",
	"timed out", "temporarily unavailable", "service unavailable",
	"bad gateway", "gateway timeout",
}

// ampCredentialEnv names the environment variables that carry the Amp CLI's
// own authentication. Their values reach the CLI unchanged and are redacted
// from everything Waza captures. Other credential-like variables, such as a
// qualifier's planted leak canary, are deliberately not collected: redacting
// them would hide the leak their detectors look for.
var ampCredentialEnv = []string{
	"AMP_API_KEY", "WAZA_AMP_API_KEY",
	"AMP_WORKLOAD_IDENTITY_REQUEST_TOKEN", "AMP_THREAD_IDENTITY_AUTH",
}

// ampCredentialFiles are files the Amp CLI may authenticate from, such as an
// orb's workload identity. Their contents are redacted like ampCredentialEnv.
var ampCredentialFiles = []string{"/run/amp/workload-identity-request-token"}

// ampCredentials returns the Amp authentication values in env and in the
// readable ampCredentialFiles now. A file the engine cannot read is skipped.
func ampCredentials(env []string) secretvalues.Set {
	var values []string
	for _, item := range env {
		key, value, _ := strings.Cut(item, "=")
		for _, name := range ampCredentialEnv {
			if key == name {
				values = append(values, strings.TrimSpace(value))
			}
		}
	}
	for _, path := range ampCredentialFiles {
		if data, err := os.ReadFile(path); err == nil {
			values = append(values, strings.TrimSpace(string(data)))
		}
	}
	return secretvalues.Set{}.With(values...)
}

// CredentialValueSource is implemented by engines whose agent CLI
// authenticates with values that evidence written outside the engine, such
// as snapshots, must redact.
type CredentialValueSource interface {
	CredentialValues() []string
}

// CredentialValues returns the Amp authentication values the engine redacts
// from captured runs, so evidence written elsewhere, such as snapshots, can
// redact them too.
func (e *AmpEngine) CredentialValues() []string {
	return e.credentials(os.Environ()).Values()
}

// credentials returns every Amp authentication value the engine has seen:
// those in env and the credential files now, and all earlier ones. A rotated
// identity file therefore never stops an older value being redacted.
func (e *AmpEngine) credentials(env []string) secretvalues.Set {
	current := ampCredentials(env)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.seenCredentials = e.seenCredentials.With(current.Values()...)
	return e.seenCredentials
}

// ampArchiveRetryDelay is the wait before the single retry of a failed archive.
var ampArchiveRetryDelay = 5 * time.Second

// AmpEngine runs each request as one `amp -x --stream-json` process in a fresh
// workspace outside any Git repository. It never selects a model automatically.
type AmpEngine struct {
	defaultModelID string

	mu            sync.Mutex
	initialized   bool
	shutdown      bool
	keepWorkspace bool
	cliPath       string
	settingsDir   string
	settingsPath  string
	workspaces    []string
	gitResources  []GitResource
	usage         map[string]*models.UsageStats
	configHome    string // empty XDG_CONFIG_HOME for every amp process
	// seenCredentials holds every Amp authentication value observed during
	// the engine's lifetime, in memory only.
	seenCredentials secretvalues.Set
}

// NewAmpEngine creates an Amp engine. defaultModelID is used when a request
// has no ModelID; when both are empty, Execute fails.
func NewAmpEngine(defaultModelID string) *AmpEngine {
	return &AmpEngine{defaultModelID: defaultModelID, usage: map[string]*models.UsageStats{}}
}

// SetKeepWorkspace enables or disables workspace preservation on shutdown.
func (e *AmpEngine) SetKeepWorkspace(keep bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.keepWorkspace = keep
}

// Initialize resolves the Amp CLI and writes the isolation settings file.
func (e *AmpEngine) Initialize(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.shutdown {
		return errors.New("amp engine is shut down")
	}
	if e.initialized {
		return nil
	}
	cliPath := os.Getenv(AmpCLIPathEnv)
	if cliPath == "" {
		cliPath = "amp"
	}
	resolved, err := exec.LookPath(cliPath)
	if err != nil {
		return fmt.Errorf("resolving Amp CLI %q (set %s or put amp on PATH): %w", cliPath, AmpCLIPathEnv, err)
	}
	settingsDir, err := os.MkdirTemp("", "waza-amp-settings-*")
	if err != nil {
		return fmt.Errorf("creating amp settings directory: %w", err)
	}
	settingsPath := filepath.Join(settingsDir, "settings.json")
	if err := os.WriteFile(settingsPath, []byte(ampIsolationSettings), 0o600); err != nil {
		_ = os.RemoveAll(settingsDir)
		return fmt.Errorf("writing amp settings file: %w", err)
	}
	// An empty config home keeps the user's own Amp config (AGENTS.md, skills)
	// out of trials. Workspace guidance from the Amp server still applies.
	configHome := filepath.Join(settingsDir, "config")
	if err := os.Mkdir(configHome, 0o700); err != nil {
		_ = os.RemoveAll(settingsDir)
		return fmt.Errorf("creating amp config home: %w", err)
	}
	e.cliPath, e.settingsDir, e.settingsPath, e.configHome = resolved, settingsDir, settingsPath, configHome
	e.initialized = true
	return nil
}

// validateAmpRequest rejects Copilot-only request features instead of
// silently running without them.
func validateAmpRequest(req *ExecutionRequest) error {
	var unsupported []string
	if len(req.Tools) > 0 {
		unsupported = append(unsupported, "custom tools (prompt graders)")
	}
	if req.PermissionHandler != nil {
		unsupported = append(unsupported, "permission handlers")
	}
	if len(req.MCPServers) > 0 {
		unsupported = append(unsupported, "MCP servers and MCP mocks")
	}
	if len(req.CommandMocks) > 0 {
		unsupported = append(unsupported, "command_mocks")
	}
	if req.ToolPolicy.Active() {
		unsupported = append(unsupported, ".agent.md tools policy")
	}
	if req.UserInput != nil {
		unsupported = append(unsupported, "native user input")
	}
	if len(unsupported) > 0 {
		return fmt.Errorf("amp executor does not support %s; use executor copilot-sdk", strings.Join(unsupported, ", "))
	}
	return nil
}

// Execute runs one Amp process for req and maps its stream to a response.
func (e *AmpEngine) Execute(ctx context.Context, req *ExecutionRequest) (*ExecutionResponse, error) {
	cliPath, settingsPath, configHome, err := e.executeSettings(ctx)
	if err != nil {
		return nil, err
	}
	if err := validateAmpRequest(req); err != nil {
		return nil, err
	}
	modelID, err := e.ampModel(req)
	if err != nil {
		return nil, err
	}

	start := time.Now()
	workspaceDir, workingDir, err := e.ampWorkspace(ctx, req)
	if err != nil {
		return nil, err
	}
	args, err := ampArgs(req, settingsPath, workingDir, modelID)
	if err != nil {
		return nil, err
	}

	run, errMsg, retries, err := runAmpWithStartRetries(ctx, req, cliPath, configHome, workingDir, args, e.credentials)
	if err != nil {
		return nil, err
	}
	resp := ampResponse(req, run, errMsg, start, modelID, workspaceDir)
	resp.StartRetries = retries
	if run.stream.SessionID != "" && run.stream.Usage != nil {
		e.mu.Lock()
		e.usage[run.stream.SessionID] = cloneUsage(run.stream.Usage)
		e.mu.Unlock()
	}
	return resp, nil
}

// executeSettings returns the CLI path, settings path and config home once the
// engine is ready to run a request.
func (e *AmpEngine) executeSettings(ctx context.Context) (cliPath, settingsPath, configHome string, err error) {
	e.mu.Lock()
	initialized, shutdown := e.initialized, e.shutdown
	cliPath, settingsPath, configHome = e.cliPath, e.settingsPath, e.configHome
	e.mu.Unlock()
	if shutdown {
		return "", "", "", errors.New("amp engine is shut down")
	}
	if !initialized {
		return "", "", "", fmt.Errorf("engine was not initialized. Initialize needs to be called before Execute")
	}
	if err := ctx.Err(); err != nil {
		return "", "", "", err
	}
	return cliPath, settingsPath, configHome, nil
}

// ampModel returns the request model, or the engine default. It never selects
// a model automatically.
func (e *AmpEngine) ampModel(req *ExecutionRequest) (string, error) {
	modelID := req.ModelID
	if modelID == "" {
		modelID = e.defaultModelID
	}
	if strings.TrimSpace(modelID) == "" {
		return "", errors.New("amp executor requires an explicit model (config.model); automatic model selection is not used")
	}
	return modelID, nil
}

// ampWorkspace returns the trial workspace, creating it on the first turn, and
// the directory amp runs in. Amp must start outside any Git repository.
func (e *AmpEngine) ampWorkspace(ctx context.Context, req *ExecutionRequest) (workspaceDir, workingDir string, err error) {
	workspaceDir = req.WorkspaceDir
	if workspaceDir == "" {
		workspaceDir, err = e.setupWorkspace(ctx, req)
		if err != nil {
			return "", "", err
		}
	}
	workingDir, err = ResolveWorkDir(workspaceDir, req.WorkDir)
	if err != nil {
		return "", "", err
	}
	// Check where amp actually starts: a workdir can be a repository inside
	// the workspace, or a symlink to one.
	startDir := workingDir
	if resolved, err := filepath.EvalSymlinks(workingDir); err == nil {
		startDir = resolved
	}
	if repo, ok := enclosingGitRepository(startDir); ok {
		return "", "", fmt.Errorf("amp start directory %s is inside Git repository %s; amp runs must start outside any repository", workingDir, repo)
	}
	return workspaceDir, workingDir, nil
}

// ampArgs returns the amp CLI arguments. A first turn installs the request's
// skills and starts a thread; a follow-up turn continues the trial's thread.
func ampArgs(req *ExecutionRequest, settingsPath, workingDir, modelID string) ([]string, error) {
	// Threads stay open between turns; FinishTrial archives them after the
	// trial's last turn. A follow-up turn continues the trial's thread with the
	// reply only; the skills installed by the first turn are still in place.
	var args []string
	if req.SessionID != "" {
		args = []string{"--settings-file", settingsPath, "threads", "continue", req.SessionID, "-x", req.Message}
	} else {
		var skillDirs []string
		if !req.NoSkills {
			var err error
			skillDirs, err = installAmpSkills(workingDir, req)
			if err != nil {
				return nil, err
			}
		}
		args = []string{"--settings-file", settingsPath, "-x", ampPrompt(req, skillDirs), "--label", ampTrialLabel}
		if req.ReasoningEffort != "" {
			// amp applies effort when it creates a thread; continued turns keep it.
			args = append(args, "--effort", req.ReasoningEffort)
		}
	}
	// -m, not --model: amp accepts --model only when creating a thread.
	args = append(args, "--stream-json", "--no-archive-after-execute", "-m", modelID)
	return args, nil
}

// ampRun is what one amp process produced.
type ampRun struct {
	stream   *ampStreamResult
	parseErr error
	waitErr  error
	cause    error // cancellation cause of the run context
	stderr   *tailBuffer
	secrets  secretvalues.Set // Amp authentication values to redact
}

// stderrTail returns the retained stderr with Amp authentication redacted.
func (run *ampRun) stderrTail() string {
	return run.stderr.redacted(run.secrets)
}

// runAmp starts amp with args in workingDir, parses its stream until it exits
// and removes anything the agent left running in its process group.
// credentials returns the Amp authentication values to redact; it is called
// before each stream line and again after amp exits, so a credential file
// rotated during the run is read again.
func runAmp(ctx context.Context, req *ExecutionRequest, cliPath, configHome, workingDir string, args []string, credentials func([]string) secretvalues.Set) (*ampRun, error) {
	runCtx, cancelRun := context.WithCancelCause(ctx)
	defer cancelRun(nil)
	cmd := exec.CommandContext(runCtx, cliPath, args...)
	cmd.Dir = workingDir
	cmd.Env = ampEnv(configHome)
	configureAmpProcess(cmd)
	secrets := func() secretvalues.Set { return credentials(cmd.Env) }
	// Bound how long Wait waits on stdout/stderr held open by processes the
	// agent left running after amp itself exited.
	cmd.WaitDelay = 5 * time.Second
	stdout, stdoutWriter := io.Pipe()
	cmd.Stdout = stdoutWriter
	run := &ampRun{stderr: &tailBuffer{limit: ampStderrTailBytes}, secrets: secrets()}
	cmd.Stderr = run.stderr

	NotifyActorDispatch(ctx)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting amp CLI: %w", err)
	}
	waitDone := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		_ = stdoutWriter.Close()
		waitDone <- err
	}()

	var stopWatchdog func() bool
	if req.FirstEventTimeout > 0 {
		timer := time.AfterFunc(req.FirstEventTimeout, func() { cancelRun(errAmpFirstEventTimeout) })
		stopWatchdog = timer.Stop
		defer timer.Stop()
	}
	run.stream, run.parseErr = parseAmpStream(stdout, secrets, ampProgressCallbacks(ctx, stopWatchdog))
	if run.parseErr != nil {
		// Stop the process and drain so Wait cannot block on an unread pipe.
		cancelRun(run.parseErr)
		_, _ = io.Copy(io.Discard, stdout)
	}
	run.waitErr = <-waitDone
	if errors.Is(run.waitErr, exec.ErrWaitDelay) {
		// amp exited 0 but a process it left behind still held its output
		// open; the stream's result event decides the outcome.
		run.waitErr = nil
	}
	// Remove anything the agent left running in amp's process group.
	killAmpProcessGroup(cmd)
	run.secrets = secrets()
	run.cause = context.Cause(runCtx)
	return run, nil
}

// runAmpWithStartRetries runs amp and returns the run, its error message ("" on
// success) and how many start retries it took. Only a first turn that failed
// with a network error before any thread existed is retried: nothing was
// submitted to a model. A turn that continues a thread, that produced a
// thread ID, any event or any usage, or that failed for any other reason, is
// never retried. The last failure is returned when retries run out or the
// trial context ends during a wait.
func runAmpWithStartRetries(ctx context.Context, req *ExecutionRequest, cliPath, configHome, workingDir string, args []string, credentials func([]string) secretvalues.Set) (*ampRun, string, int, error) {
	for retries := 0; ; retries++ {
		run, err := runAmp(ctx, req, cliPath, configHome, workingDir, args, credentials)
		if err != nil {
			return nil, "", retries, err
		}
		errMsg := ampRunErrorMessage(ctx, req, run)
		if errMsg == "" || req.SessionID != "" || retries == len(ampStartRetryDelays) || !ampTransientStartFailure(run) {
			return run, errMsg, retries, nil
		}
		delay := ampStartRetryDelays[retries]
		slog.WarnContext(ctx, "retrying amp trial start that failed before any session existed",
			"at", time.Now().UTC().Format(time.RFC3339), "retry", retries+1, "of", len(ampStartRetryDelays),
			"delay", delay, "error", errMsg)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return run, errMsg, retries, nil
		case <-timer.C:
		}
	}
}

// ampFailedBeforeSession reports whether amp exited with an error, by itself,
// before writing a single stream line: no thread ID, no event and no usage.
func ampFailedBeforeSession(run *ampRun) bool {
	return run.waitErr != nil && run.parseErr == nil && run.cause == nil && run.stream.Lines == 0
}

// ampTransientStartFailure reports whether amp failed before any session
// existed with stderr that names a network or transient connection error.
func ampTransientStartFailure(run *ampRun) bool {
	if !ampFailedBeforeSession(run) {
		return false
	}
	stderr := strings.ToLower(run.stderr.String())
	for _, fragment := range ampTransientStartErrors {
		if strings.Contains(stderr, fragment) {
			return true
		}
	}
	return false
}

// ampProgressCallbacks disarms the first-event watchdog on init and reports
// actor and activity progress from the stream.
func ampProgressCallbacks(ctx context.Context, stopWatchdog func() bool) ampStreamCallbacks {
	activity := ActivityObserverFrom(ctx)
	actorStarted := false
	return ampStreamCallbacks{
		OnInit: func() {
			if stopWatchdog != nil {
				stopWatchdog()
			}
		},
		OnAssistant: func() {
			if !actorStarted {
				actorStarted = true
				NotifyActorStart(ctx)
			}
			if activity != nil {
				activity.ModelTurnStarted()
			}
		},
		OnToolUse: func() {
			if activity != nil {
				activity.ToolCallStarted()
			}
		},
	}
}

// ampRunErrorMessage returns why a run failed, or "" when it succeeded.
func ampRunErrorMessage(ctx context.Context, req *ExecutionRequest, run *ampRun) string {
	stream := run.stream
	switch {
	case errors.Is(run.cause, errAmpFirstEventTimeout) && !stream.HasInit:
		return fmt.Errorf("session start timeout: no amp init event within %s (amp launched but produced no events): %w", req.FirstEventTimeout, errAmpFirstEventTimeout).Error()
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return fmt.Errorf("trial timed out: %w", context.DeadlineExceeded).Error()
	case ctx.Err() != nil:
		return fmt.Errorf("trial canceled: %w", ctx.Err()).Error()
	case run.parseErr != nil:
		return run.parseErr.Error()
	case stream.HasResult && stream.IsError:
		return fmt.Sprintf("amp run failed (%s): %s", stream.ResultSubtype, stream.FinalOutput)
	case run.waitErr != nil:
		errMsg := fmt.Sprintf("amp CLI exited with error: %v", run.waitErr)
		if tail := strings.TrimSpace(run.stderrTail()); tail != "" {
			errMsg += ": " + tail
		}
		return errMsg
	case !stream.HasResult:
		return "amp stream ended without a result event"
	}
	return ""
}

// ampResponse maps a run to the engine response and captures workspace files
// for graders.
func ampResponse(req *ExecutionRequest, run *ampRun, errMsg string, start time.Time, modelID, workspaceDir string) *ExecutionResponse {
	stream := run.stream
	executionSucceeded := errMsg == ""

	finalOutput := ""
	if executionSucceeded {
		finalOutput = stream.FinalOutput
	}
	durationMs := time.Since(start).Milliseconds()
	if stream.HasResult && stream.DurationMs > 0 {
		durationMs = stream.DurationMs
	}
	observedModel := stream.Model
	if observedModel == "" {
		observedModel = modelID
	}

	var workspaceFiles map[string][]byte
	var captureErr error
	if !req.SkipWorkspaceCapture {
		workspaceFiles, captureErr = captureWorkspaceFiles(workspaceDir, req.WorkspaceCapturePaths)
		for path, content := range workspaceFiles {
			if redacted, n := run.secrets.Redact(string(content)); n > 0 {
				workspaceFiles[path] = []byte(redacted)
			}
		}
	}

	resp := &ExecutionResponse{
		FinalOutput:        finalOutput,
		Events:             append([]agentevent.Event{}, copilotevents.FromSDK(stream.Events)...),
		ModelID:            observedModel,
		SkillInvocations:   stream.SkillInvocations,
		DurationMs:         durationMs,
		ToolCalls:          stream.ToolCalls,
		ErrorMsg:           errMsg,
		Success:            executionSucceeded && captureErr == nil,
		ExecutionSucceeded: executionSucceeded,
		WorkspaceDir:       workspaceDir,
		WorkspaceFiles:     workspaceFiles,
		SessionID:          stream.SessionID,
		Usage:              cloneUsage(stream.Usage),
	}
	if resp.ToolCalls == nil {
		resp.ToolCalls = []models.ToolCall{}
	}
	if captureErr != nil {
		resp.WorkspaceCaptureError = captureErr.Error()
		resp.WorkspaceCaptureCause = captureErr
		if resp.ErrorMsg == "" {
			resp.ErrorMsg = captureErr.Error()
		} else {
			resp.ErrorMsg += "; " + captureErr.Error()
		}
	}
	if req.CaptureJudgeFiles != nil {
		resp.JudgeFiles = req.CaptureJudgeFiles(workspaceDir)
	}
	return resp
}

// setupWorkspace creates a fresh temp workspace with the request resources
// and git resources, tracked for cleanup at Shutdown.
func (e *AmpEngine) setupWorkspace(ctx context.Context, req *ExecutionRequest) (string, error) {
	dir, err := os.MkdirTemp("", "waza-amp-*")
	if err != nil {
		return "", fmt.Errorf("failed to create temp workspace: %w", err)
	}
	// Resolve symlinked temp roots (macOS /var -> /private/var) so the agent
	// cwd and the recorded workspace agree.
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	e.mu.Lock()
	e.workspaces = append(e.workspaces, dir)
	e.mu.Unlock()
	if err := setupWorkspaceResources(dir, req.Resources); err != nil {
		return "", fmt.Errorf("failed to setup resources at workspace %s: %w", dir, err)
	}
	gitRes, err := CloneGitResources(ctx, req.GitResources, dir)
	if len(gitRes) > 0 {
		e.mu.Lock()
		e.gitResources = append(e.gitResources, gitRes...)
		e.mu.Unlock()
	}
	if err != nil {
		return "", fmt.Errorf("failed to materialize git resources at workspace %s: %w", dir, err)
	}
	return dir, nil
}

// installAmpSkills copies the target skill and every required skill into
// <workingDir>/.agents/skills/<name>/ where Amp discovers it natively. Skills
// are resolved like Copilot sandbox grants (resolveSelectedSkills) from the
// source directory followed by the request skill paths.
func installAmpSkills(workingDir string, req *ExecutionRequest) ([]string, error) {
	names := append([]string{req.SkillName}, req.RequiredSkills...)
	empty := true
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		empty = false
		if filepath.Base(name) != name || name == "." || name == ".." {
			return nil, fmt.Errorf("skill name %q is not a valid directory name", name)
		}
	}
	if empty {
		return nil, nil
	}
	roots, err := ampSkillRoots(req)
	if err != nil {
		return nil, err
	}
	skills, err := resolveSelectedSkills(roots, req.SkillName, req.RequiredSkills)
	if err != nil {
		return nil, fmt.Errorf("resolving amp skills: %w", err)
	}
	installed := make([]string, 0, len(skills))
	for _, selected := range skills {
		dst, err := installAmpSkill(workingDir, selected)
		if err != nil {
			return nil, err
		}
		installed = append(installed, dst)
	}
	return installed, nil
}

// ampSkillRoots returns the skill discovery roots: the source directory (or
// the current directory) followed by the request skill paths.
func ampSkillRoots(req *ExecutionRequest) ([]string, error) {
	sourceDir := req.SourceDir
	if sourceDir == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("failed to get current directory: %w", err)
		}
		sourceDir = cwd
	}
	roots := []string{sourceDir}
	for _, path := range req.SkillPaths {
		if path != sourceDir {
			roots = append(roots, path)
		}
	}
	return roots, nil
}

// installAmpSkill copies one resolved skill into the workspace and returns its
// installed directory.
func installAmpSkill(workingDir string, selected selectedSkill) (string, error) {
	name := strings.TrimSpace(selected.Name)
	dst := filepath.Join(workingDir, ".agents", "skills", name)
	// A fixture copy must not stand in for, or merge into, the skill under test.
	if _, err := os.Lstat(dst); err == nil {
		return "", fmt.Errorf("skill %q is already present in the workspace at %s (supplied by a fixture?): %w", name, dst, fs.ErrExist)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", fmt.Errorf("creating amp skills directory: %w", err)
	}
	if err := os.CopyFS(dst, os.DirFS(selected.Dir)); err != nil {
		return "", fmt.Errorf("copying skill %q into workspace: %w", name, err)
	}
	return dst, nil
}

// ampPrompt prepends the same eval-provided context the Copilot engine places
// in its appended system message (target skill body, trigger routing control,
// instruction files) because `amp -x` accepts only a user message.
func ampPrompt(req *ExecutionRequest, skillDirs []string) string {
	var parts []string
	if !req.NoSkills {
		if msg := buildSkillSystemMessage(skillDirs, req.SkillName, !req.SuppressSkillBody); msg != "" {
			parts = append(parts, msg)
		}
		if msg := buildTriggerSkillRoutingSystemMessage(req.SkillName, req.TriggerSkillRouting && req.SuppressSkillBody); msg != "" {
			parts = append(parts, msg)
		}
	}
	if msg := buildInstructionSystemMessage(req.Instructions); msg != "" {
		parts = append(parts, msg)
	}
	if len(parts) == 0 {
		return req.Message
	}
	return strings.Join(parts, "\n") + "\n" + req.Message
}

// enclosingGitRepository reports the nearest ancestor of dir (inclusive) that
// contains a .git entry.
func enclosingGitRepository(dir string) (string, bool) {
	current := filepath.Clean(dir)
	for {
		if _, err := os.Lstat(filepath.Join(current, ".git")); err == nil {
			return current, true
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", false
		}
		current = parent
	}
}

// Shutdown removes workspaces, git resources and the settings file. It is
// safe to call multiple times.
func (e *AmpEngine) Shutdown(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.shutdown {
		return nil
	}
	e.shutdown = true
	var errs []error
	for _, gr := range e.gitResources {
		if err := gr.Cleanup(ctx); err != nil {
			slog.Warn("failed to cleanup amp git resource", "error", err)
		}
	}
	e.gitResources = nil
	// Grading is over; a preserved workspace outlives the run as evidence, so
	// it keeps no Amp authentication. Only engine-created workspaces are
	// redacted, never a caller's WorkspaceDir.
	preservedSecrets := e.seenCredentials.With(ampCredentials(os.Environ()).Values()...)
	for _, dir := range e.workspaces {
		if e.keepWorkspace {
			if err := redactWorkspaceTree(dir, preservedSecrets); err != nil {
				errs = append(errs, err)
			}
			fmt.Fprintf(os.Stderr, "Workspace preserved: %s\n", dir)
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			errs = append(errs, fmt.Errorf("failed to remove amp workspace %s: %w", dir, err))
		}
	}
	e.workspaces = nil
	if e.settingsDir != "" {
		if err := os.RemoveAll(e.settingsDir); err != nil {
			errs = append(errs, fmt.Errorf("failed to remove amp settings directory: %w", err))
		}
		e.settingsDir = ""
	}
	return errors.Join(errs...)
}

// FinishTrial archives a trial's thread after its last turn. It runs inside the
// trial, so Shutdown archives nothing and stays within its deadline.
func (e *AmpEngine) FinishTrial(ctx context.Context, sessionID string) {
	e.mu.Lock()
	ready, cliPath, settingsPath, configHome := e.initialized && !e.shutdown, e.cliPath, e.settingsPath, e.configHome
	e.mu.Unlock()
	if ready {
		archiveAmpThread(ctx, cliPath, settingsPath, configHome, sessionID, e.credentials)
	}
}

// SessionUsage returns the usage observed for an Amp thread, or nil.
func (e *AmpEngine) SessionUsage(sessionID string) *models.UsageStats {
	e.mu.Lock()
	defer e.mu.Unlock()
	return cloneUsage(e.usage[sessionID])
}

// redactWorkspaceTree redacts secrets from every regular file below dir in
// place, keeping each file's mode. It never follows symbolic links, so files
// outside dir are untouched. It returns an error naming each file it could
// not redact.
func redactWorkspaceTree(dir string, secrets secretvalues.Set) error {
	if secrets.Empty() {
		return nil
	}
	var errs []error
	walkErr := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			errs = append(errs, fmt.Errorf("redacting preserved amp workspace: %w", err))
			return nil
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		if err := redactWorkspaceFile(path, secrets); err != nil {
			errs = append(errs, fmt.Errorf("redacting preserved amp workspace file %s: %w", path, err))
		}
		return nil
	})
	return errors.Join(append(errs, walkErr)...)
}

func redactWorkspaceFile(path string, secrets secretvalues.Set) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	redacted, n := secrets.Redact(string(data))
	if n == 0 {
		return nil
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	mode := info.Mode().Perm()
	if err := os.Chmod(path, mode|0o200); err != nil {
		return err
	}
	writeErr := os.WriteFile(path, []byte(redacted), mode)
	return errors.Join(writeErr, os.Chmod(path, mode))
}

// tailBuffer keeps the last limit bytes written to it.
type tailBuffer struct {
	mu        sync.Mutex
	limit     int
	buf       bytes.Buffer
	truncated bool // earlier output was dropped
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf.Write(p)
	if extra := t.buf.Len() - t.limit; extra > 0 {
		t.buf.Next(extra)
		t.truncated = true
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.buf.String()
}

// redacted returns the tail with secrets redacted, including a secret's
// fragment left at the start by truncation.
func (t *tailBuffer) redacted(secrets secretvalues.Set) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.truncated {
		return secrets.RedactTail(t.buf.String())
	}
	text, _ := secrets.Redact(t.buf.String())
	return text
}

// ampTrialLabel marks every thread a trial creates, so trials can be filtered
// out of the user's thread list.
const ampTrialLabel = "eval-trial"

// archiveAmpThread archives one trial thread, retrying a failure once after a
// short wait because archiving is idempotent. Best effort: a residual failure
// is logged, leaves one unarchived thread and does not change any trial
// outcome. The first attempt runs even when the trial was canceled, because
// killed trials leave threads too; the retry is skipped once the trial ends.
func archiveAmpThread(parent context.Context, cliPath, settingsPath, configHome, threadID string, credentials func([]string) secretvalues.Set) {
	stderr, err := runAmpArchive(parent, cliPath, settingsPath, configHome, threadID, credentials)
	if err == nil {
		return
	}
	if parent.Err() == nil {
		slog.WarnContext(parent, "retrying amp trial thread archive", "at", time.Now().UTC().Format(time.RFC3339),
			"thread", threadID, "delay", ampArchiveRetryDelay, "error", err, "stderr", stderr)
		timer := time.NewTimer(ampArchiveRetryDelay)
		select {
		case <-parent.Done():
		case <-timer.C:
			stderr, err = runAmpArchive(parent, cliPath, settingsPath, configHome, threadID, credentials)
		}
		timer.Stop()
	}
	if err != nil {
		slog.WarnContext(parent, "failed to archive amp trial thread", "thread", threadID, "error", err, "stderr", stderr)
	}
}

// runAmpArchive runs one `amp threads archive` call and returns its trimmed
// stderr tail.
func runAmpArchive(parent context.Context, cliPath, settingsPath, configHome, threadID string, credentials func([]string) secretvalues.Set) (string, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 15*time.Second)
	defer cancel()
	// Run from a fresh directory of our own, never Waza's working directory
	// (often a repository with its own Amp guidance) or the temp root itself,
	// which an isolating AMP_CLI_PATH wrapper may refuse as a cwd.
	dir, err := os.MkdirTemp("", "waza-amp-archive-*")
	if err != nil {
		return "", fmt.Errorf("creating amp archive directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	cmd := exec.CommandContext(ctx, cliPath, "--settings-file", settingsPath, "threads", "archive", threadID)
	cmd.Dir = dir
	cmd.Env = ampEnv(configHome)
	stderr := &tailBuffer{limit: ampStderrTailBytes}
	cmd.Stderr = stderr
	err = cmd.Run()
	return strings.TrimSpace(stderr.redacted(credentials(cmd.Env))), err
}

// ampEnv is the process environment with XDG_CONFIG_HOME replaced and
// AMP_TOOLBOX removed, so the operator's toolbox tools (tb__*) stay out of trials.
func ampEnv(configHome string) []string {
	env := make([]string, 0, len(os.Environ())+1)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "XDG_CONFIG_HOME=") && !strings.HasPrefix(kv, "AMP_TOOLBOX=") {
			env = append(env, kv)
		}
	}
	return append(env, "XDG_CONFIG_HOME="+configHome)
}
