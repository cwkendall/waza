package execution

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	copilot "github.com/microsoft/copilot-sdk/go/v2"
	"github.com/stretchr/testify/require"
)

const (
	fakeStdioRuntimeEnv     = "WAZA_TEST_STDIO_RUNTIME"
	fakeStdioRuntimePIDFile = "WAZA_TEST_STDIO_RUNTIME_PID_FILE"
	fakeStdioRuntimeHang    = "WAZA_TEST_STDIO_RUNTIME_HANG"
	fakeStdioRuntimeSilent  = "WAZA_TEST_STDIO_RUNTIME_SILENT"
	fakeStdioRuntimeSend    = "WAZA_TEST_STDIO_RUNTIME_PENDING_SEND"
	// fakeStdioRuntimeResumeConfig names a file that records session.resume configDir.
	fakeStdioRuntimeResumeConfig = "WAZA_TEST_STDIO_RUNTIME_RESUME_CONFIG_FILE"
)

// runFakeStdioRuntime lets the test binary act as a spawned stdio runtime:
// it completes the SDK handshake and, in hang mode, ignores stdin closure so
// only a kill ends it. In silent mode it never answers the handshake, so
// Start waits until its context ends.
func runFakeStdioRuntime() int {
	if recordFakeStdioRuntime(fakeStdioRuntimePIDFile, strconv.Itoa(os.Getpid())) != nil {
		return 3
	}
	reader := bufio.NewReader(os.Stdin)
	for {
		body, err := readTestRPCFrame(reader)
		if err != nil {
			if os.Getenv(fakeStdioRuntimeHang) == "1" {
				for {
					time.Sleep(time.Hour)
				}
			}
			return 0
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				SessionID string `json:"sessionId"`
				ConfigDir string `json:"configDirectory"`
			} `json:"params"`
		}
		if json.Unmarshal(body, &req) != nil {
			return 2
		}
		if len(req.ID) == 0 {
			continue
		}
		if req.Method == "connect" && os.Getenv(fakeStdioRuntimeSilent) == "1" {
			continue
		}
		if req.Method == "session.sendAndWait" {
			if path := os.Getenv(fakeStdioRuntimeSend); path != "" {
				if err := os.WriteFile(path, []byte(req.Method), 0o600); err != nil {
					return 3
				}
				continue
			}
		}
		if recordFakeStdioRuntimeResume(req.Method, req.Params.ConfigDir) != nil {
			return 3
		}
		result := map[string]any{}
		switch req.Method {
		case "connect":
			result = map[string]any{"ok": true, "protocolVersion": 4, "version": "offline-stdio"}
		case "auth.getStatus":
			result = map[string]any{"isAuthenticated": true}
		case "session.create", "session.resume":
			result = map[string]any{"sessionId": req.Params.SessionID}
		case "session.detach", "session.delete":
			result = map[string]any{"success": true}
		}
		if writeTestRPCFrame(os.Stdout, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}) != nil {
			return 2
		}
	}

}

// recordFakeStdioRuntime writes value to the file named by the environment
// variable env, when it is set.
func recordFakeStdioRuntime(env, value string) error {
	path := os.Getenv(env)
	if path == "" {
		return nil
	}
	return os.WriteFile(path, []byte(value), 0o600)
}

// recordFakeStdioRuntimeResume records the config directory a session.resume
// request carries.
func recordFakeStdioRuntimeResume(method, configDir string) error {
	if method != "session.resume" {
		return nil
	}
	return recordFakeStdioRuntime(fakeStdioRuntimeResumeConfig, configDir)
}

func TestFakeStdioRuntimeSessionLifecycleContract(t *testing.T) {
	exe, err := os.Executable()
	require.NoError(t, err)
	t.Setenv(fakeStdioRuntimeEnv, "1")
	client := newCopilotClient(&copilot.ClientOptions{
		Mode:    copilot.ModeCodingAgent,
		Runtime: copilot.SpawnedStdioConnection{Path: exe},
	})
	t.Cleanup(func() { require.NoError(t, client.Stop()) })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, client.Start(ctx))
	session, err := client.CreateSession(ctx, &copilot.CreateSessionOptions{})
	require.NoError(t, err, "the runtime must echo the SDK-generated session ID")
	require.NotEmpty(t, session.SessionID())
	id := session.SessionID()
	require.NoError(t, session.Disconnect())
	resumed, err := client.ResumeSessionWithOptions(ctx, id, &copilot.ResumeSessionOptions{})
	require.NoError(t, err)
	require.Equal(t, id, resumed.SessionID())
	require.NoError(t, resumed.Disconnect())
	require.NoError(t, client.DeleteSession(ctx, id), "deletion must acknowledge success")
}

func TestUsageFallbackResumeKeepsSessionConfigDirectory(t *testing.T) {
	exe, err := os.Executable()
	require.NoError(t, err)
	recorded := filepath.Join(t.TempDir(), "resume-config")
	t.Setenv(fakeStdioRuntimeEnv, "1")
	t.Setenv(fakeStdioRuntimeResumeConfig, recorded)
	client := newCopilotClient(&copilot.ClientOptions{
		Mode:    copilot.ModeCodingAgent,
		Runtime: copilot.SpawnedStdioConnection{Path: exe},
	})
	t.Cleanup(func() { require.NoError(t, client.Stop()) })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, client.Start(ctx))
	configDir := t.TempDir()
	session, err := client.CreateSession(ctx, &copilot.CreateSessionOptions{ConfigDirectory: configDir})
	require.NoError(t, err)
	require.NoError(t, session.Disconnect())

	// The fake runtime has no shutdown history; only the resume matters here.
	_, _ = session.ShutdownUsage(ctx) //nolint:errcheck // the fake reports no usage

	data, err := os.ReadFile(recorded)
	require.NoError(t, err, "usage fallback must resume the disconnected session")
	require.Equal(t, configDir, string(data))
}
