package execution

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/Masterminds/semver/v3"
	copilot "github.com/microsoft/copilot-sdk/go/v2"
	"github.com/microsoft/copilot-sdk/go/v2/rpc"
	"github.com/microsoft/waza/internal/models"
)

// CopilotSession is just an interface over [*copilot.Session]
type CopilotSession interface {
	// ConfigureSandbox enables Copilot's native sandbox and limits model-visible tools to the
	// isolated task workspace plus read-only skill directories.
	ConfigureSandbox(ctx context.Context, workspaceDir string, readonlyDirs []string, config models.SandboxConfig) error

	// Disconnect maps to [copilot.Session.Disconnect]. It closes the session and releases resources, however it
	// doesn't delete data and the session is still resumable until deleted via [copilot.Client.DeleteSession].
	Disconnect() error

	// On maps to [copilot.Session.On]
	On(handler copilot.SessionEventHandler) func()

	// SendAndWait maps to [copilot.Session.SendAndWait]
	SendAndWait(ctx context.Context, options copilot.MessageOptions) (*copilot.SessionEvent, error)

	// SessionID returns [copilot.Session.SessionID]
	SessionID() string

	UsageMetrics(ctx context.Context) (*rpc.UsageGetMetricsResult, error)

	ShutdownUsage(ctx context.Context) (*copilot.SessionShutdownData, error)
}

// CopilotClient is just an interface over [*copilot.Client]
type CopilotClient interface {
	// CreateSession maps to [copilot.Client.CreateSession]
	CreateSession(ctx context.Context, config *copilot.CreateSessionOptions) (CopilotSession, error)

	// GetAuthStatus maps to [copilot.Client.GetAuthStatus]
	GetAuthStatus(ctx context.Context) (*copilot.GetAuthStatusResponse, error)

	// Start maps to [copilot.Client.Start]
	Start(ctx context.Context) error

	// Stop maps to [copilot.Client.Stop]
	Stop() error

	// ResumeSessionWithOptions maps to [copilot.Client.ResumeSession]
	ResumeSessionWithOptions(ctx context.Context, sessionID string, config *copilot.ResumeSessionOptions) (CopilotSession, error)

	// DeleteSession maps to [copilot.Client.DeleteSession]
	DeleteSession(ctx context.Context, sessionID string) error

	// ListModels maps to [copilot.Client.ListModels]
	ListModels(ctx context.Context) ([]copilot.Model, error)
}

func newCopilotClient(clientOptions *copilot.ClientOptions) CopilotClient {
	var processEnv []string
	if clientOptions != nil {
		if conn, ok := clientOptions.Runtime.(copilot.SpawnedStdioConnection); ok {
			processEnv = slices.Clone(conn.Env)
		}
	}
	clientOptions, owner := withRuntimeOwner(clientOptions)
	return &copilotClientWrapper{
		inner:      copilot.NewClient(clientOptions),
		owner:      owner,
		processEnv: processEnv,
	}
}

// NewOwnedCopilotClient constructs a dedicated SDK client. Supply this factory
// through CopilotEngineBuilderOptions.NewCopilotClient to avoid SharedClient;
// the engine then owns and stops the client.
func NewOwnedCopilotClient(clientOptions *copilot.ClientOptions) CopilotClient {
	return newCopilotClient(clientOptions)
}

// copilotClientWrapper mitigates the SDK's unjoined process reaper by
// confirming identified Linux children and reporting unconfirmed cleanup.
// This does not guarantee identification; see https://github.com/microsoft/copilot-sdk/issues/2940.
type copilotClientWrapper struct {
	inner *copilot.Client
	owner string

	runtimeMu         sync.Mutex
	runtimes          []*runtimeReap
	attempt           *startAttempt
	reapErr           error
	runtimeRequests   int
	runtimeCleanups   int
	requestGeneration uint64

	// processEnv is the environment the CLI process starts with; sandbox
	// policies deny its temporary roots even if the host environment changes.
	processEnv []string
}

// forceStopClient preserves support for custom clients with the legacy
// no-result ForceStop method while allowing owned clients to report errors.
func forceStopClient(client CopilotClient) (bool, error) {
	switch force := client.(type) {
	case interface{ ForceStop() error }:
		return true, force.ForceStop()
	case interface{ ForceStop() }:
		force.ForceStop()
		return true, nil
	default:
		return false, nil
	}
}

func canForceStopClient(client CopilotClient) bool {
	switch client.(type) {
	case interface{ ForceStop() error }, interface{ ForceStop() }:
		return true
	default:
		return false
	}
}

func (w *copilotClientWrapper) CreateSession(ctx context.Context, config *copilot.CreateSessionOptions) (CopilotSession, error) {
	w.beginRuntimeRequest()
	defer w.endRuntimeRequest()
	sess, err := w.inner.CreateSession(ctx, config)

	if err != nil {
		return nil, err
	}

	wrapped := &copilotSessionWrapper{inner: sess, client: w.inner, owner: w, getStatus: w.inner.GetStatus, processEnv: w.processEnv}
	if config != nil {
		wrapped.configDirectory = config.ConfigDirectory
	}
	return wrapped, nil
}

func (w *copilotClientWrapper) ResumeSessionWithOptions(ctx context.Context, sessionID string, config *copilot.ResumeSessionOptions) (CopilotSession, error) {
	w.beginRuntimeRequest()
	defer w.endRuntimeRequest()
	sess, err := w.inner.ResumeSession(ctx, sessionID, config)

	if err != nil {
		return nil, err
	}

	wrapped := &copilotSessionWrapper{inner: sess, client: w.inner, owner: w, getStatus: w.inner.GetStatus, processEnv: w.processEnv}
	if config != nil {
		wrapped.configDirectory = config.ConfigDirectory
	}
	return wrapped, nil
}

// Start confirms the reap of an identified child or reports uncertainty: the
// SDK can kill a spawned runtime without joining its reaper.
func (w *copilotClientWrapper) Start(ctx context.Context) error {
	startCtx, attempt := w.beginStart(ctx)
	err := w.inner.Start(startCtx)
	located := w.finishStart(attempt, err)
	if err != nil {
		if located {
			return errors.Join(err, w.awaitRuntime())
		}
		return errors.Join(err, w.reapFailure())
	}
	return w.reapFailure()
}

func (w *copilotClientWrapper) Stop() error {
	if w.owner != "" && runtimeReapSupported {
		done := make(chan error, 1)
		go func() {
			w.awaitStartSettled()
			done <- w.stop()
		}()
		timer := time.NewTimer(runtimeReapTimeout)
		defer timer.Stop()
		select {
		case err := <-done:
			if errors.Is(err, ErrRuntimeReapUnconfirmed) {
				return errors.Join(err, w.forceStop(false))
			}
			return err
		case <-timer.C:
			w.markReapUnconfirmed("stop did not settle before the cleanup deadline")
			err := w.reapFailure()
			slog.Warn("copilot runtime cleanup was not confirmed after stop", "error", err)
			return errors.Join(err, w.forceStop(false))
		}
	}
	return w.stop()
}

func (w *copilotClientWrapper) stop() (result error) {
	generation := w.beginRuntimeCleanup()
	defer func() { result = errors.Join(result, w.endRuntimeCleanup(generation)) }()
	w.trackRuntimeForCleanup()
	err := w.inner.Stop()
	return errors.Join(err, w.awaitRuntime())
}

// ForceStop bounds caller waiting; cleanup may continue after an unconfirmed
// timeout and never clears that failure.
func (w *copilotClientWrapper) ForceStop() error {
	return w.forceStop(true)
}

func (w *copilotClientWrapper) forceStop(waitForStart bool) error {
	if w.owner == "" || !runtimeReapSupported {
		w.inner.ForceStop()
		return nil
	}
	done := make(chan error, 1)
	go func() {
		generation := w.beginRuntimeCleanup()
		var err error
		defer func() {
			err = errors.Join(err, w.endRuntimeCleanup(generation))
			if err != nil {
				slog.Warn("copilot runtime was not confirmed reaped after force stop", "error", err)
			}
			done <- err
		}()
		if waitForStart {
			w.awaitStartSettled()
		}
		w.trackRuntimeForCleanup()
		w.inner.ForceStop()
		err = w.awaitRuntime()
	}()
	timer := time.NewTimer(runtimeReapTimeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		w.markReapUnconfirmed("force stop did not settle before the cleanup deadline")
		err := w.reapFailure()
		slog.Warn("copilot runtime was not confirmed reaped after force stop", "error", err)
		return err
	}
}

func (w *copilotClientWrapper) GetAuthStatus(ctx context.Context) (*copilot.GetAuthStatusResponse, error) {
	w.beginRuntimeRequest()
	defer w.endRuntimeRequest()
	return w.inner.GetAuthStatus(ctx)
}

func (w *copilotClientWrapper) DeleteSession(ctx context.Context, sessionID string) error {
	w.beginRuntimeRequest()
	defer w.endRuntimeRequest()
	return w.inner.DeleteSession(ctx, sessionID)
}

func (w *copilotClientWrapper) ListModels(ctx context.Context) ([]copilot.Model, error) {
	w.beginRuntimeRequest()
	defer w.endRuntimeRequest()
	return w.inner.ListModels(ctx)
}

// copilotSessionWrapper is a light wrapper that forwards all calls to [copilot.Session]
// and only has to exist because [copilot.Session.SessionID] is a field, so we can't represent
// it in an interface...
type copilotSessionWrapper struct {
	inner      *copilot.Session
	client     *copilot.Client
	owner      *copilotClientWrapper
	getStatus  func(context.Context) (*copilot.GetStatusResponse, error)
	processEnv []string
	// configDirectory is the session's private config root, if any; the
	// usage fallback must resume from the same root.
	configDirectory string
	disconnected    bool
}

func (w *copilotSessionWrapper) checkSandboxRuntime(ctx context.Context) error {
	status, err := w.getStatus(ctx)
	if err != nil {
		return fmt.Errorf("verifying Copilot CLI sandbox support: %w", err)
	}
	const minimumVersion = "1.0.80"
	if status == nil {
		return fmt.Errorf("sandbox requires Copilot CLI %s or newer; runtime returned no version", minimumVersion)
	}
	version, err := semver.StrictNewVersion(status.Version)
	if err != nil {
		return fmt.Errorf("sandbox requires Copilot CLI %s or newer; cannot verify runtime version %q: %w", minimumVersion, status.Version, err)
	}
	if version.LessThan(semver.MustParse(minimumVersion)) {
		return fmt.Errorf("sandbox requires Copilot CLI %s or newer for native URL enforcement; got %s; upgrade COPILOT_CLI_PATH or unset it to use the bundled CLI", minimumVersion, status.Version)
	}
	return nil
}

func (w *copilotSessionWrapper) ConfigureSandbox(ctx context.Context, workspaceDir string, readonlyDirs []string, config models.SandboxConfig) error {
	if !config.Enabled {
		return nil
	}
	if err := w.checkSandboxRuntime(ctx); err != nil {
		return err
	}
	options, permissions, err := sessionSandboxConfiguration(workspaceDir, readonlyDirs, config, w.processEnv)
	if err != nil {
		return err
	}
	updated, err := w.inner.RPC.Options.Update(ctx, options)
	if err != nil {
		return err
	}
	if !updated.Success {
		return fmt.Errorf("copilot rejected the sandbox configuration")
	}
	if permissions == nil {
		return nil
	}
	configured, err := w.inner.RPC.Permissions.Configure(ctx, permissions)
	if err != nil {
		return err
	}
	if !configured.Success {
		return fmt.Errorf("copilot rejected the workspace permission boundary")
	}
	return nil
}

func (w *copilotSessionWrapper) Disconnect() error {
	w.disconnected = true
	return w.inner.Disconnect()
}

func (w *copilotSessionWrapper) On(handler copilot.SessionEventHandler) func() {
	return w.inner.On(handler)
}

func (w *copilotSessionWrapper) SendAndWait(ctx context.Context, options copilot.MessageOptions) (*copilot.SessionEvent, error) {
	return w.inner.SendAndWait(ctx, options)
}

func (w *copilotSessionWrapper) SessionID() string {
	return w.inner.SessionID
}

func (w *copilotSessionWrapper) UsageMetrics(ctx context.Context) (*rpc.UsageGetMetricsResult, error) {
	return w.inner.RPC.Usage.GetMetrics(ctx)
}

func (w *copilotSessionWrapper) ShutdownUsage(ctx context.Context) (*copilot.SessionShutdownData, error) {
	return w.shutdownUsage(ctx, nil, true)
}

func (w *copilotSessionWrapper) shutdownUsageDiagnostic(ctx context.Context, report func(DiagnosticCode), allowResume bool) (*copilot.SessionShutdownData, error) {
	return w.shutdownUsage(ctx, report, allowResume)
}

func (w *copilotSessionWrapper) shutdownUsage(ctx context.Context, report func(DiagnosticCode), allowResume bool) (data *copilot.SessionShutdownData, resultErr error) {
	fail := func(code DiagnosticCode, err error) error {
		if report == nil {
			return err
		}
		report(code)
		return &DiagnosticError{Diagnostic: ExecutionDiagnostic{Stage: StageShutdownUsage, Code: code}}
	}
	session := w.inner
	if w.disconnected {
		if !allowResume {
			return nil, fail(CodeUsageMissingOrPartial, fmt.Errorf("shutdown usage unavailable: isolated sessions cannot resume for usage fallback"))
		}
		resumed, err := w.resumeForUsage(ctx, session.SessionID)
		if err != nil {
			return nil, fail(CodeResume, err)
		}
		session = resumed
		defer func() {
			if err := session.Disconnect(); err != nil {
				if report == nil {
					slog.Warn("failed to disconnect usage fallback session", "sessionID", session.SessionID, "error", err)
				} else {
					resultErr = errors.Join(resultErr, fail(CodeFallbackDisconnect, err))
				}
			}
		}()
	}
	if _, err := session.RPC.Shutdown(ctx, nil); err != nil {
		return nil, fail(CodeShutdownRPC, err)
	}
	// Disconnect clears live handlers. Read the persisted shutdown event as
	// well so finalization works for previously detached/resumed sessions.
	events, err := session.GetEvents(ctx)
	if err != nil {
		return nil, fail(CodeHistory, err)
	}
	for i := len(events) - 1; i >= 0; i-- {
		if data, ok := events[i].Data.(*copilot.SessionShutdownData); ok {
			return data, nil
		}
	}
	return nil, fail(CodeUsageMissingOrPartial, fmt.Errorf("no final session.shutdown event reported"))
}

func (w *copilotSessionWrapper) resumeForUsage(ctx context.Context, sessionID string) (*copilot.Session, error) {
	if w.owner != nil {
		w.owner.beginRuntimeRequest()
		defer w.owner.endRuntimeRequest()
	}
	return w.client.ResumeSession(ctx, sessionID, &copilot.ResumeSessionOptions{ConfigDirectory: w.configDirectory})
}
