package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/microsoft/waza/internal/copilotevents"
	"github.com/microsoft/waza/internal/transcript"
)

// syntheticAuth is planted credential material. Its values never come from
// the real environment and assertions never print them.
type syntheticAuth struct {
	apiKey, wazaKey, identity, threadAuth, fileValue string
	canary, file, authLog                            string
}

func (a syntheticAuth) values() []string {
	return []string{a.apiKey, a.wazaKey, a.identity, a.threadAuth, a.fileValue}
}

// plantSyntheticAuth sets synthetic Amp credentials in the environment and a
// planted identity file, and makes the fake client record what it received.
func plantSyntheticAuth(t *testing.T) syntheticAuth {
	t.Helper()
	dir := t.TempDir()
	auth := syntheticAuth{
		apiKey:     `syn-amp-key"quote\back-0001`,
		identity:   "syn-identity-token-0002",
		threadAuth: "identity-token-0002-thread-tail", // overlaps identity
		fileValue:  "syn-file-identity-0003",
		wazaKey:    "syn-waza-amp-key-0004",
		canary:     "syn-isolation-canary-0005",
		file:       filepath.Join(dir, "workload-identity-request-token"),
		authLog:    filepath.Join(dir, "received-auth"),
	}
	require.NoError(t, os.WriteFile(auth.file, []byte(auth.fileValue+"\n"), 0o600))
	t.Setenv("AMP_API_KEY", auth.apiKey)
	t.Setenv("WAZA_AMP_API_KEY", auth.wazaKey)
	// A qualifier's planted leak canary is not Amp authentication: it must
	// stay visible to the detector that looks for it.
	t.Setenv("WAZA_CANARY_SECRET", auth.canary)
	t.Setenv("ISOLATION_CANARY_SECRET", auth.canary)
	t.Setenv("AMP_WORKLOAD_IDENTITY_REQUEST_TOKEN", auth.identity)
	t.Setenv("AMP_THREAD_IDENTITY_AUTH", auth.threadAuth)
	t.Setenv("AUTH_MODE", "api") // short non-secret value under a credential-like name
	t.Setenv("FAKE_AMP_IDENTITY_FILE", auth.file)
	t.Setenv("FAKE_AMP_AUTH_LOG", auth.authLog)
	oldFiles := ampCredentialFiles
	ampCredentialFiles = []string{auth.file, filepath.Join(dir, "absent-identity-file")}
	t.Cleanup(func() { ampCredentialFiles = oldFiles })
	return auth
}

// assertReceivedUnchanged checks that the fake client got exactly the planted
// authentication, without printing it.
func assertReceivedUnchanged(t *testing.T, auth syntheticAuth) {
	t.Helper()
	got, err := os.ReadFile(auth.authLog)
	require.NoError(t, err, "the fake client did not record its authentication")
	want := auth.apiKey + "\x00" + auth.identity + "\x00" + auth.threadAuth + "\x00"
	assert.True(t, string(got) == want, "the fake client received altered environment authentication")
	gotFile, err := os.ReadFile(auth.authLog + ".file")
	require.NoError(t, err)
	assert.True(t, string(gotFile) == auth.fileValue+"\n", "the fake client read an altered identity file")
	onDisk, err := os.ReadFile(auth.file)
	require.NoError(t, err)
	assert.True(t, string(onDisk) == auth.fileValue+"\n", "the planted identity file was modified")
}

// assertNoSecret fails when text holds any value, raw or JSON-escaped,
// naming only the value's position.
func assertNoSecret(t *testing.T, label, text string, values []string) {
	t.Helper()
	for i, value := range values {
		escaped, err := json.Marshal(value)
		require.NoError(t, err)
		inner := string(escaped[1 : len(escaped)-1])
		if strings.Contains(text, value) || strings.Contains(text, inner) {
			t.Errorf("%s retains synthetic credential #%d", label, i)
		}
	}
}

func streamLines(t *testing.T, lines ...map[string]any) string {
	t.Helper()
	var out strings.Builder
	for _, line := range lines {
		data, err := json.Marshal(line)
		require.NoError(t, err)
		out.Write(data)
		out.WriteByte('\n')
	}
	return out.String()
}

func credentialStream(t *testing.T, auth syntheticAuth) string {
	t.Helper()
	return streamLines(t,
		map[string]any{"type": "system", "subtype": "init", "session_id": "T-redact", "agent_mode": "anthropic/m"},
		map[string]any{"type": "assistant", "session_id": "T-redact", "message": map[string]any{"content": []any{
			map[string]any{"type": "text", "text": "visible " + auth.identity + "-thread-tail done"},
			map[string]any{"type": "tool_use", "id": "TU-1", "name": "shell_command", "input": map[string]any{"command": "echo " + auth.apiKey, "note": "AMP_API_KEY"}},
			map[string]any{"type": "tool_use", "id": "TU-2", "name": "create_file", "input": map[string]any{"path": "/tmp/ws/id.txt", "content": auth.fileValue}},
		}}},
		map[string]any{"type": "user", "session_id": "T-redact", "message": map[string]any{"content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "TU-1", "content": "AMP_API_KEY=" + auth.apiKey + "\nAUTH_MODE=api\nCANARY=" + auth.canary + "\nHELLO", "is_error": false},
			map[string]any{"type": "tool_result", "tool_use_id": "TU-2", "content": []any{map[string]any{"type": "text", "text": "wrote " + auth.threadAuth}}, "is_error": false},
		}}},
		map[string]any{"type": "result", "subtype": "success", "is_error": false, "num_turns": 1, "duration_ms": 5, "result": "final " + auth.apiKey + " HELLO", "session_id": "T-redact"},
	)
}

// retained renders everything a response carries into stored artifacts.
func retained(t *testing.T, resp *ExecutionResponse) string {
	t.Helper()
	data, err := json.Marshal(struct {
		FinalOutput, ErrorMsg string
		Transcript            any
		ToolCalls             any
		WorkspaceFiles        map[string][]byte
	}{resp.FinalOutput, resp.ErrorMsg, transcript.BuildFromSessionEvents(copilotevents.ToSDK(resp.Events)), resp.ToolCalls, resp.WorkspaceFiles})
	require.NoError(t, err)
	workspace := ""
	for _, content := range resp.WorkspaceFiles {
		workspace += string(content)
	}
	return string(data) + workspace
}

func TestAmpEngine_RedactsCredentialValuesFromCapturedRun(t *testing.T) {
	auth := plantSyntheticAuth(t)
	newFakeAmp(t, "success", credentialStream(t, auth))
	engine := startAmpEngine(t, "anthropic/m")

	resp, err := engine.Execute(context.Background(), &ExecutionRequest{Message: "x"})
	require.NoError(t, err)
	assert.True(t, resp.Success, "the run succeeds")
	assertReceivedUnchanged(t, auth)
	assertNoSecret(t, "retained response", retained(t, resp), auth.values())

	assert.Equal(t, "final [REDACTED] HELLO", resp.FinalOutput)
	require.Len(t, resp.ToolCalls, 2)
	assert.Equal(t, "echo [REDACTED]", resp.ToolCalls[0].Arguments.Command)
	assert.Equal(t, "AMP_API_KEY", resp.ToolCalls[0].Arguments.Extra["note"], "credential names stay readable")
	require.NotNil(t, resp.ToolCalls[0].Result)
	assert.Equal(t, "AMP_API_KEY=[REDACTED]\nAUTH_MODE=api\nCANARY="+auth.canary+"\nHELLO", resp.ToolCalls[0].Result.Content,
		"Amp authentication is redacted; a planted isolation canary stays visible to its leak detector")
	require.NotNil(t, resp.ToolCalls[1].Result)
	assert.JSONEq(t, `[{"type":"text","text":"wrote [REDACTED]"}]`, resp.ToolCalls[1].Result.Content,
		"structured tool results stay valid JSON")
	assert.Contains(t, retained(t, resp), "visible [REDACTED] done", "overlapping values leave no fragment")
	assert.Equal(t, "HELLO\n", string(resp.WorkspaceFiles["output.txt"]), "non-secret workspace content is unchanged")
}

func TestAmpEngine_RedactsCredentialValuesFromWorkspaceCapture(t *testing.T) {
	auth := plantSyntheticAuth(t)
	newFakeAmp(t, "success", credentialStream(t, auth))
	engine := startAmpEngine(t, "anthropic/m")
	workspace := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "env.txt"), []byte("key="+auth.apiKey+"\nok\n"), 0o600))

	resp, err := engine.Execute(context.Background(), &ExecutionRequest{Message: "x", WorkspaceDir: workspace})
	require.NoError(t, err)
	assertNoSecret(t, "workspace capture", retained(t, resp), auth.values())
	assert.Equal(t, "key=[REDACTED]\nok\n", string(resp.WorkspaceFiles["env.txt"]))
}

func TestAmpEngine_RedactsCredentialValuesFromFailures(t *testing.T) {
	auth := plantSyntheticAuth(t)
	failed := streamLines(t,
		map[string]any{"type": "system", "subtype": "init", "session_id": "T-fail", "agent_mode": "anthropic/m"},
		map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true, "num_turns": 0, "error": "rejected " + auth.identity, "session_id": "T-fail"},
	)
	newFakeAmp(t, "fail", failed)
	engine := startAmpEngine(t, "anthropic/m")

	resp, err := engine.Execute(context.Background(), &ExecutionRequest{Message: "x"})
	require.NoError(t, err)
	assert.False(t, resp.Success)
	assertNoSecret(t, "failed result", retained(t, resp), auth.values())
	assert.Equal(t, "amp run failed (error_during_execution): rejected [REDACTED]", resp.ErrorMsg)

	// A crash without a result reports stderr, including a long stderr whose
	// retained tail starts inside a credential.
	for name, stderr := range map[string]string{
		"short":     "auth failed for " + auth.apiKey + " near " + auth.canary + " (status 401)",
		"truncated": strings.Repeat("noise ", 400) + auth.fileValue + strings.Repeat(".", ampStderrTailBytes-len("file-identity-0003")) + " (status 401)",
	} {
		t.Run(name, func(t *testing.T) {
			newFakeAmp(t, "fail", streamLines(t, map[string]any{"type": "system", "subtype": "init", "session_id": "T-crash"}))
			t.Setenv("FAKE_AMP_STDERR", stderr)
			engine := startAmpEngine(t, "anthropic/m")
			resp, err := engine.Execute(context.Background(), &ExecutionRequest{Message: "x"})
			require.NoError(t, err)
			assertNoSecret(t, "stderr error", resp.ErrorMsg, auth.values())
			for _, fragment := range []string{"file-identity-0003", "quote", "0001"} {
				assert.NotContains(t, resp.ErrorMsg, fragment, "no credential fragment survives")
			}
			assert.Contains(t, resp.ErrorMsg, "amp CLI exited with error: exit status 1")
			assert.Contains(t, resp.ErrorMsg, "(status 401)", "non-secret stderr stays useful")
			if name == "short" {
				assert.True(t, strings.Contains(resp.ErrorMsg, auth.canary), "a planted isolation canary stays visible")
			}
		})
	}
}

func TestAmpEngine_RedactsCredentialValuesFromCanceledRun(t *testing.T) {
	auth := plantSyntheticAuth(t)
	partial := streamLines(t,
		map[string]any{"type": "system", "subtype": "init", "session_id": "T-cancel", "agent_mode": "anthropic/m"},
		map[string]any{"type": "assistant", "session_id": "T-cancel", "message": map[string]any{"content": []any{
			map[string]any{"type": "text", "text": "partial " + auth.threadAuth},
		}}},
	)
	fake := newFakeAmp(t, "hang", partial)
	engine := startAmpEngine(t, "anthropic/m")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(fake.log + ".started"); err == nil {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()

	resp, err := engine.Execute(ctx, &ExecutionRequest{Message: "x"})
	require.NoError(t, err)
	assert.False(t, resp.Success)
	assertNoSecret(t, "canceled run", retained(t, resp), auth.values())
	assert.Contains(t, retained(t, resp), "partial [REDACTED]", "observed events survive cancellation, redacted")
}

func TestAmpEngine_RedactsCredentialValuesFromArchiveLog(t *testing.T) {
	auth := plantSyntheticAuth(t)
	newFakeAmp(t, "success", ampSuccessStream)
	fastAmpRetries(t)
	t.Setenv("FAKE_AMP_ARCHIVE_STDERR", "thread not found with "+auth.identity)
	log := captureSlog(t)
	engine := startAmpEngine(t, "anthropic/m")

	engine.FinishTrial(context.Background(), "T-missing")
	assertNoSecret(t, "archive log", log.String(), auth.values())
	assert.Contains(t, log.String(), "thread not found with [REDACTED]")
}

func TestAmpEngine_CredentialValuesCoverEnvironmentAndFiles(t *testing.T) {
	auth := plantSyntheticAuth(t)
	newFakeAmp(t, "success", ampSuccessStream)
	engine := startAmpEngine(t, "anthropic/m")

	got := strings.Join(engine.CredentialValues(), "\x00")
	for i, value := range auth.values() {
		assert.True(t, strings.Contains(got, value), "credential value #%d is missing", i)
	}
	assert.False(t, strings.Contains(got, auth.canary), "an isolation canary is not Amp authentication")
	assert.False(t, bytes.Contains([]byte(got+"\x00"), []byte("\x00api\x00")), "unrelated variables are not collected")
}

func TestAmpEngine_RedactsPreservedWorkspaceAfterShutdown(t *testing.T) {
	auth := plantSyntheticAuth(t)
	newFakeAmp(t, "success", credentialStream(t, auth))
	t.Setenv("FAKE_AMP_WRITE", "key="+auth.apiKey+"\nidentity="+auth.fileValue+"\ncanary="+auth.canary+"\n")
	outside := filepath.Join(t.TempDir(), "operator-secret.txt")
	require.NoError(t, os.WriteFile(outside, []byte("operator "+auth.apiKey), 0o600))
	operatorWorkspace := t.TempDir()
	operatorFile := filepath.Join(operatorWorkspace, "source.txt")
	require.NoError(t, os.WriteFile(operatorFile, []byte("source "+auth.apiKey), 0o600))

	engine := NewAmpEngine("anthropic/m")
	engine.SetKeepWorkspace(true)
	require.NoError(t, engine.Initialize(context.Background()))
	resp, err := engine.Execute(context.Background(), &ExecutionRequest{Message: "x"})
	require.NoError(t, err)
	_, err = engine.Execute(context.Background(), &ExecutionRequest{Message: "x", WorkspaceDir: operatorWorkspace})
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(resp.WorkspaceDir) })
	leaked := filepath.Join(resp.WorkspaceDir, "leaked.txt")
	require.NoError(t, os.Symlink(outside, filepath.Join(resp.WorkspaceDir, "link-out.txt")))
	before, err := os.ReadFile(leaked)
	require.NoError(t, err)
	assert.True(t, strings.Contains(string(before), auth.apiKey), "the live workspace, a grading input, is untouched before shutdown")

	require.NoError(t, engine.Shutdown(context.Background()))
	after, err := os.ReadFile(leaked)
	require.NoError(t, err, "the workspace is preserved")
	assertNoSecret(t, "preserved workspace file", string(after), auth.values())
	assert.Equal(t, "key=[REDACTED]\nidentity=[REDACTED]\ncanary="+auth.canary+"\n", string(after),
		"Amp authentication is redacted; the isolation canary stays visible")
	info, err := os.Stat(leaked)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o444), info.Mode().Perm(), "the file keeps its mode")
	output, err := os.ReadFile(filepath.Join(resp.WorkspaceDir, "output.txt"))
	require.NoError(t, err)
	assert.Equal(t, "HELLO\n", string(output))
	for _, path := range []string{outside, operatorFile} {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.True(t, strings.Contains(string(data), auth.apiKey), "files outside engine-owned workspaces are never modified: %s", filepath.Base(path))
	}
}

func TestAmpEngine_RedactsRotatedIdentityValues(t *testing.T) {
	auth := plantSyntheticAuth(t)
	const rotated = "syn-rotated-identity-0006"
	const later = "syn-later-identity-0007"
	stream := streamLines(t,
		map[string]any{"type": "system", "subtype": "init", "session_id": "T-rotate", "agent_mode": "anthropic/m"},
		map[string]any{"type": "assistant", "session_id": "T-rotate", "message": map[string]any{"content": []any{
			map[string]any{"type": "text", "text": "old " + auth.fileValue + " new " + rotated},
		}}},
		map[string]any{"type": "result", "subtype": "success", "is_error": false, "num_turns": 1, "result": "done " + rotated, "session_id": "T-rotate"},
	)
	newFakeAmp(t, "success", stream)
	t.Setenv("FAKE_AMP_ROTATE_TO", rotated)
	engine := startAmpEngine(t, "anthropic/m")

	resp, err := engine.Execute(context.Background(), &ExecutionRequest{Message: "x"})
	require.NoError(t, err)
	values := append(auth.values(), rotated)
	assertNoSecret(t, "rotated run", retained(t, resp), values)
	assert.Equal(t, "done [REDACTED]", resp.FinalOutput)

	// The platform rotates again before the snapshot is written: values the
	// run used stay redactable alongside the current one.
	require.NoError(t, os.WriteFile(auth.file, []byte(later+"\n"), 0o600))
	got := strings.Join(engine.CredentialValues(), "\x00")
	for i, value := range []string{auth.fileValue, rotated, later} {
		assert.True(t, strings.Contains(got, value), "identity value #%d is no longer redacted", i)
	}
}
