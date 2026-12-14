package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	copilot "github.com/microsoft/copilot-sdk/go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/microsoft/waza/internal/copilotevents"
	"github.com/microsoft/waza/internal/models"
	"github.com/microsoft/waza/internal/secretvalues"
)

// Synthetic streams in the shape emitted by `amp -x --stream-json`.
const ampSuccessStream = `{"type":"system","subtype":"init","cwd":"/tmp/ws","session_id":"T-success","tools":["shell_command","create_file","skill"],"mcp_servers":[],"agent_mode":"anthropic/test-model"}
{"type":"user","message":{"role":"user","content":[{"type":"text","text":"task"}]},"parent_tool_use_id":null,"session_id":"T-success"}
{"type":"assistant","message":{"type":"message","role":"assistant","content":[{"type":"tool_use","id":"TU-1","name":"skill","input":{"name":"my-skill"}}],"stop_reason":"tool_use","usage":{"input_tokens":10,"cache_creation_input_tokens":100,"cache_read_input_tokens":0,"output_tokens":5}},"session_id":"T-success"}
{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"TU-1","content":"loaded","is_error":false}]},"session_id":"T-success"}
{"type":"assistant","message":{"type":"message","role":"assistant","content":[{"type":"tool_use","id":"TU-2","name":"shell_command","input":{"command":"cat missing.txt","workdir":"/tmp/ws"}}],"stop_reason":"tool_use","usage":{"input_tokens":2,"cache_creation_input_tokens":20,"cache_read_input_tokens":100,"output_tokens":7}},"session_id":"T-success"}
{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"TU-2","content":"{\"output\":\"no such file\",\"exitCode\":1}","is_error":true}]},"session_id":"T-success"}
{"type":"assistant","message":{"type":"message","role":"assistant","content":[{"type":"tool_use","id":"TU-3","name":"create_file","input":{"path":"/tmp/ws/output.txt","content":"HELLO\n"}}],"stop_reason":"tool_use","usage":{"input_tokens":2,"cache_creation_input_tokens":10,"cache_read_input_tokens":120,"output_tokens":9}},"session_id":"T-success"}
{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"TU-3","content":[{"type":"text","text":"created"}],"is_error":false}]},"session_id":"T-success"}
{"type":"assistant","message":{"type":"message","role":"assistant","content":[{"type":"text","text":"DONE"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":130,"output_tokens":2}},"session_id":"T-success"}
{"type":"result","subtype":"success","duration_ms":4321,"is_error":false,"num_turns":4,"result":"DONE","session_id":"T-success"}
`

const ampFailureStream = `{"type":"system","subtype":"init","cwd":"/tmp/ws","session_id":"T-fail","tools":[],"mcp_servers":[],"agent_mode":"anthropic/test-model"}
{"type":"result","subtype":"error_during_execution","duration_ms":12,"is_error":true,"num_turns":0,"error":"model unavailable","session_id":"T-fail"}
`

const ampInitOnlyStream = `{"type":"system","subtype":"init","cwd":"/tmp/ws","session_id":"T-hang","tools":[],"mcp_servers":[],"agent_mode":"anthropic/test-model"}
`

func TestParseAmpStream_MapsObservations(t *testing.T) {
	var inits, assistants, tools int
	got, err := parseAmpStream(strings.NewReader(ampSuccessStream), noSecrets, ampStreamCallbacks{
		OnInit:      func() { inits++ },
		OnAssistant: func() { assistants++ },
		OnToolUse:   func() { tools++ },
	})
	require.NoError(t, err)

	assert.True(t, got.HasInit)
	assert.True(t, got.HasResult)
	assert.False(t, got.IsError)
	assert.Equal(t, "success", got.ResultSubtype)
	assert.Equal(t, "T-success", got.SessionID)
	assert.Equal(t, "anthropic/test-model", got.Model)
	assert.Equal(t, "DONE", got.FinalOutput)
	assert.Equal(t, int64(4321), got.DurationMs)
	assert.Equal(t, []int{1, 4, 3}, []int{inits, assistants, tools})

	require.NotNil(t, got.Usage)
	assert.Equal(t, models.UsageStats{Turns: 4, InputTokens: 15, OutputTokens: 23, CacheReadTokens: 350, CacheWriteTokens: 130}, *got.Usage)

	require.Len(t, got.ToolCalls, 3)
	assert.Equal(t, "skill", got.ToolCalls[0].Name)
	assert.True(t, got.ToolCalls[0].Success)
	assert.Equal(t, "shell_command", got.ToolCalls[1].Name)
	assert.Equal(t, "TU-2", got.ToolCalls[1].ID)
	assert.Equal(t, "cat missing.txt", got.ToolCalls[1].Arguments.Command)
	assert.Equal(t, "/tmp/ws", got.ToolCalls[1].Arguments.Extra["workdir"])
	assert.False(t, got.ToolCalls[1].Success, "is_error tool_result must mark the call failed")
	require.NotNil(t, got.ToolCalls[1].Result)
	assert.Equal(t, `{"output":"no such file","exitCode":1}`, got.ToolCalls[1].Result.Content)
	assert.Equal(t, "create_file", got.ToolCalls[2].Name)
	assert.Equal(t, "/tmp/ws/output.txt", got.ToolCalls[2].Arguments.Path)
	assert.True(t, got.ToolCalls[2].Success)
	assert.Equal(t, `[{"type":"text","text":"created"}]`, got.ToolCalls[2].Result.Content)

	assert.Equal(t, []SkillInvocation{{Name: "my-skill"}}, got.SkillInvocations)
}

func TestParseAmpStream_UnansweredToolIsNotSuccessful(t *testing.T) {
	stream := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"TU-9","name":"shell_command","input":{"command":"sleep 99"}}]}}` + "\n"
	got, err := parseAmpStream(strings.NewReader(stream), noSecrets, ampStreamCallbacks{})
	require.NoError(t, err)
	require.Len(t, got.ToolCalls, 1)
	assert.False(t, got.ToolCalls[0].Success)
	assert.Nil(t, got.ToolCalls[0].Result)
	assert.False(t, got.HasResult)
	assert.Nil(t, got.Usage, "no usage was observed")
}

func TestParseAmpStream_RejectsMalformedLine(t *testing.T) {
	stream := ampInitOnlyStream + "not json\r\n"
	got, err := parseAmpStream(strings.NewReader(stream), noSecrets, ampStreamCallbacks{})
	require.ErrorContains(t, err, "amp stream line 2 is not valid JSON")
	assert.True(t, got.HasInit, "observations before the bad line are kept")
}

func TestParseAmpStream_AcceptsCRLFAndMissingFinalNewline(t *testing.T) {
	stream := strings.ReplaceAll(strings.TrimSuffix(ampFailureStream, "\n"), "\n", "\r\n")
	got, err := parseAmpStream(strings.NewReader(stream), noSecrets, ampStreamCallbacks{})
	require.NoError(t, err)
	assert.True(t, got.HasResult)
	assert.True(t, got.IsError)
	assert.Equal(t, "model unavailable", got.FinalOutput)
}

func noSecrets() secretvalues.Set { return secretvalues.Set{} }

// fakeAmpScript records its argv (NUL separated), working directory and child
// PID next to FAKE_AMP_LOG, then behaves according to FAKE_AMP_MODE. Its first
// FAKE_AMP_RESETS launches fail before writing any line, with ECONNRESET or
// FAKE_AMP_RESET_MESSAGE on stderr. When
// FAKE_AMP_TMP_ROOT is set, archives refuse any cwd not below it.
const fakeAmpScript = `#!/bin/sh
log="$FAKE_AMP_LOG"
case " $* " in
  *" threads archive "*)
    sleep "${FAKE_AMP_ARCHIVE_SECONDS:-0}"
    echo x >> "$log.archive-attempts"
    # Like the orb isolation wrapper: the cwd must be a directory below the temp root.
    if [ -n "$FAKE_AMP_TMP_ROOT" ]; then
      case "$(pwd -P)" in
        "$FAKE_AMP_TMP_ROOT"/?*) ;;
        *) echo "trial workspace must be a directory below $FAKE_AMP_TMP_ROOT" >&2; exit 1 ;;
      esac
    fi
    if [ "$(wc -l < "$log.archive-attempts")" -le "${FAKE_AMP_ARCHIVE_FAILURES:-0}" ]; then echo "ECONNRESET" >&2; exit 1; fi
    echo "$*" >> "$log.archive"; pwd -P > "$log.archive-cwd"
    if [ -n "$FAKE_AMP_ARCHIVE_STDERR" ]; then printf '%s\n' "$FAKE_AMP_ARCHIVE_STDERR" >&2; exit 1; fi
    exit 0 ;;
esac
echo x >> "$log.launches"
if [ "$(wc -l < "$log.launches")" -le "${FAKE_AMP_RESETS:-0}" ]; then
  echo "${FAKE_AMP_RESET_MESSAGE:-Error: TypeError: ECONNRESET: The socket connection was closed unexpectedly.}" >&2; exit 1
fi
pwd -P > "$log.cwd"
printf '%s' "$XDG_CONFIG_HOME" > "$log.xdg"
printf '%s' "${AMP_TOOLBOX-unset}" > "$log.toolbox"
if [ -n "$FAKE_AMP_AUTH_LOG" ]; then
  printf '%s\0%s\0%s\0' "$AMP_API_KEY" "$AMP_WORKLOAD_IDENTITY_REQUEST_TOKEN" "$AMP_THREAD_IDENTITY_AUTH" > "$FAKE_AMP_AUTH_LOG"
  cat "$FAKE_AMP_IDENTITY_FILE" > "$FAKE_AMP_AUTH_LOG.file"
  # Like a platform rotating the workload identity while the trial runs.
  if [ -n "$FAKE_AMP_ROTATE_TO" ]; then printf '%s\n' "$FAKE_AMP_ROTATE_TO" > "$FAKE_AMP_IDENTITY_FILE"; fi
fi
: > "$log.args"
for a in "$@"; do printf '%s\0' "$a" >> "$log.args"; done
case "$FAKE_AMP_MODE" in
  success)
    printf 'HELLO\n' > output.txt
    if [ -n "$FAKE_AMP_WRITE" ]; then printf '%s' "$FAKE_AMP_WRITE" > leaked.txt; chmod 0444 leaked.txt; fi
    cat "$FAKE_AMP_STREAM"
    ;;
  fail)
    cat "$FAKE_AMP_STREAM"
    [ -n "$FAKE_AMP_STDERR" ] && printf '%s' "$FAKE_AMP_STDERR" >&2
    exit 1
    ;;
  hang)
    cat "$FAKE_AMP_STREAM"
    sleep 30 &
    echo $! > "$log.child"
    : > "$log.started"
    wait
    ;;
  silent)
    sleep 30
    ;;
  linger)
    cat "$FAKE_AMP_STREAM"
    sleep 30 &
    exit 0
    ;;
esac
`

type fakeAmp struct {
	log string
}

func newFakeAmp(t *testing.T, mode, stream string) *fakeAmp {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake amp CLI is a POSIX shell script")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "amp")
	require.NoError(t, os.WriteFile(script, []byte(fakeAmpScript), 0o755))
	streamPath := filepath.Join(dir, "stream.jsonl")
	require.NoError(t, os.WriteFile(streamPath, []byte(stream), 0o600))
	f := &fakeAmp{log: filepath.Join(dir, "invocation")}
	t.Setenv(AmpCLIPathEnv, script)
	t.Setenv("FAKE_AMP_MODE", mode)
	t.Setenv("FAKE_AMP_STREAM", streamPath)
	t.Setenv("FAKE_AMP_LOG", f.log)
	return f
}

func (f *fakeAmp) invoked() bool {
	_, err := os.Stat(f.log + ".args")
	return err == nil
}

func (f *fakeAmp) args(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(f.log + ".args")
	require.NoError(t, err)
	return strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
}

// archiveCalls returns one space-joined argv per `amp threads archive` call.
func (f *fakeAmp) archiveCalls() []string {
	raw, err := os.ReadFile(f.log + ".archive")
	if err != nil {
		return nil
	}
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

// launches counts amp runs.
func (f *fakeAmp) launches() int {
	raw, err := os.ReadFile(f.log + ".launches")
	if err != nil {
		return 0
	}
	return strings.Count(string(raw), "\n")
}

// fastAmpRetries shortens the retry waits for one test.
func fastAmpRetries(t *testing.T) {
	t.Helper()
	oldStart, oldArchive := ampStartRetryDelays, ampArchiveRetryDelay
	ampStartRetryDelays = make([]time.Duration, len(oldStart))
	for i := range ampStartRetryDelays {
		ampStartRetryDelays[i] = time.Millisecond
	}
	ampArchiveRetryDelay = time.Millisecond
	t.Cleanup(func() { ampStartRetryDelays, ampArchiveRetryDelay = oldStart, oldArchive })
}

// captureSlog sends the default logger to a buffer for one test.
func captureSlog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var log bytes.Buffer
	oldLog := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(oldLog) })
	return &log
}

func (f *fakeAmp) cwd(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(f.log + ".cwd")
	require.NoError(t, err)
	return strings.TrimSpace(string(raw))
}

func flagValue(args []string, flag string) (string, bool) {
	for i := 0; i < len(args)-1; i++ {
		if args[i] == flag {
			return args[i+1], true
		}
	}
	return "", false
}

func writeSkill(t *testing.T, root, name string) {
	t.Helper()
	dir := filepath.Join(root, name)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "references"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: "+name+"\ndescription: Test skill.\n---\n\nSKILL BODY MARKER\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "references", "guide.md"), []byte("guide\n"), 0o644))
}

func startAmpEngine(t *testing.T, model string) *AmpEngine {
	t.Helper()
	engine := NewAmpEngine(model)
	require.NoError(t, engine.Initialize(context.Background()))
	t.Cleanup(func() { _ = engine.Shutdown(context.Background()) })
	return engine
}

func TestAmpEngine_AssistedRunSuccess(t *testing.T) {
	fake := newFakeAmp(t, "success", ampSuccessStream)
	skillRoot := t.TempDir()
	writeSkill(t, skillRoot, "my-skill")
	t.Setenv("AMP_TOOLBOX", t.TempDir())
	engine := startAmpEngine(t, "anthropic/default-model")

	resp, err := engine.Execute(context.Background(), &ExecutionRequest{
		ModelID:         "anthropic/claude-haiku-5-5",
		ReasoningEffort: "high",
		Message:         "Create output.txt",
		Resources:       []ResourceFile{{Path: "input.txt", Content: []byte("hello\n")}},
		SkillName:       "my-skill",
		SkillPaths:      []string{skillRoot},
		SourceDir:       skillRoot,
	})
	require.NoError(t, err)

	assert.True(t, resp.Success, resp.ErrorMsg)
	assert.True(t, resp.ExecutionSucceeded)
	assert.Empty(t, resp.ErrorMsg)
	assert.Equal(t, "DONE", resp.FinalOutput)

	// Tool calls and their outputs reach the result's transcript and tool_events.
	var started, completed []string
	for _, event := range copilotevents.ToSDK(resp.Events) {
		if start, ok := copilotevents.ToolStart(event); ok {
			started = append(started, start.ToolName)
		}
		if done, ok := copilotevents.ToolComplete(event); ok && done.Result != nil {
			completed = append(completed, done.ToolCallID+"="+done.Result.Content)
		}
	}
	assert.Equal(t, []string{"skill", "shell_command", "create_file"}, started)
	assert.Contains(t, completed, `TU-2={"output":"no such file","exitCode":1}`)
	assert.Equal(t, "anthropic/test-model", resp.ModelID, "model comes from init.agent_mode")
	assert.Equal(t, "T-success", resp.SessionID)
	assert.Equal(t, int64(4321), resp.DurationMs)
	require.Len(t, resp.ToolCalls, 3)
	assert.Equal(t, []bool{true, false, true}, []bool{resp.ToolCalls[0].Success, resp.ToolCalls[1].Success, resp.ToolCalls[2].Success})
	assert.Equal(t, []SkillInvocation{{Name: "my-skill"}}, resp.SkillInvocations)

	wantUsage := models.UsageStats{Turns: 4, InputTokens: 15, OutputTokens: 23, CacheReadTokens: 350, CacheWriteTokens: 130}
	require.NotNil(t, resp.Usage)
	assert.Equal(t, wantUsage, *resp.Usage)
	require.NotNil(t, engine.SessionUsage("T-success"))
	assert.Equal(t, wantUsage, *engine.SessionUsage("T-success"))
	assert.Nil(t, engine.SessionUsage("T-unknown"))

	assert.Equal(t, "HELLO\n", string(resp.WorkspaceFiles["output.txt"]))
	assert.Equal(t, "hello\n", string(resp.WorkspaceFiles["input.txt"]))

	// The CLI ran in the workspace, outside any Git repository.
	cwd := fake.cwd(t)
	assert.Equal(t, resp.WorkspaceDir, cwd)
	_, inRepo := enclosingGitRepository(cwd)
	assert.False(t, inRepo, "amp cwd %s must be outside any Git repository", cwd)

	args := fake.args(t)
	assert.Contains(t, args, "--stream-json")
	label, ok := flagValue(args, "--label")
	require.True(t, ok)
	assert.Equal(t, "eval-trial", label, "trial threads are labeled so they can be found and filtered")
	assert.Contains(t, args, "--no-archive-after-execute", "the thread stays open for follow-up turns")
	xdg, err := os.ReadFile(fake.log + ".xdg")
	require.NoError(t, err)
	entries, err := os.ReadDir(string(xdg))
	require.NoError(t, err, "XDG_CONFIG_HOME is a real directory")
	assert.Empty(t, entries, "no personal Amp config (AGENTS.md, skills) reaches a trial")
	toolbox, err := os.ReadFile(fake.log + ".toolbox")
	require.NoError(t, err)
	assert.Equal(t, "unset", string(toolbox), "the operator's toolbox tools (tb__*) do not reach a trial")
	assert.Nil(t, fake.archiveCalls(), "a turn leaves the thread open; the trial archives it after its last turn")
	model, ok := flagValue(args, "-m")
	require.True(t, ok)
	assert.Equal(t, "anthropic/claude-haiku-5-5", model, "request model overrides engine default")
	effort, ok := flagValue(args, "--effort")
	require.True(t, ok)
	assert.Equal(t, "high", effort)
	message, ok := flagValue(args, "-x")
	require.True(t, ok)
	assert.True(t, strings.HasSuffix(message, "Create output.txt"))
	assert.Contains(t, message, "SKILL BODY MARKER", "skill body is injected like the Copilot engine by default")

	settingsPath, ok := flagValue(args, "--settings-file")
	require.True(t, ok)
	_, settingsInRepo := enclosingGitRepository(settingsPath)
	assert.False(t, settingsInRepo)
	assert.NotEqual(t, cwd, filepath.Dir(settingsPath), "settings file must not be inside the agent workspace")
	raw, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	var settings, want map[string]any
	require.NoError(t, json.Unmarshal(raw, &settings))
	require.NoError(t, json.Unmarshal([]byte(`{"amp.mcpPermissions":[{"matches":{"command":"*"},"action":"reject"},{"matches":{"url":"*"},"action":"reject"}],
		"amp.skills.disableGlobalAgentsSkills":true,"amp.skills.disableClaudeCodeSkills":true,
		"amp.tools.disable":["app_store_connect*","connect_*","artifact","ask_user_choice","code_exec","create_thread","load_prompt","mac_*","manage_amp","painter","read_thread","read_web_page","send_thread_message","set_thread_status","swap_orb","Task","subagent_stop","tool_search","wait_for_threads","web_search","view_media"],
		"amp.notifications.enabled":false,"amp.updates.mode":"disabled"}`), &want))
	assert.Equal(t, want, settings)

	skillFile, err := os.ReadFile(filepath.Join(cwd, ".agents", "skills", "my-skill", "SKILL.md"))
	require.NoError(t, err, "assisted run must copy the skill into the workspace")
	assert.Contains(t, string(skillFile), "name: my-skill")
	guide, err := os.ReadFile(filepath.Join(cwd, ".agents", "skills", "my-skill", "references", "guide.md"))
	require.NoError(t, err, "the whole skill directory is copied")
	assert.Equal(t, "guide\n", string(guide))

	// Shutdown removes the workspace and the settings file.
	require.NoError(t, engine.Shutdown(context.Background()))
	assert.NoDirExists(t, cwd)
	assert.NoFileExists(t, settingsPath)
	require.NoError(t, engine.Shutdown(context.Background()), "shutdown is idempotent")

	assert.Nil(t, fake.archiveCalls(), "shutdown archives nothing")
}

func TestAmpEngine_BaselineRunHasNoSkill(t *testing.T) {
	fake := newFakeAmp(t, "success", ampSuccessStream)
	skillRoot := t.TempDir()
	writeSkill(t, skillRoot, "my-skill")
	engine := startAmpEngine(t, "anthropic/claude-haiku-5-5")

	resp, err := engine.Execute(context.Background(), &ExecutionRequest{
		Message:    "Create output.txt",
		SkillName:  "my-skill",
		SkillPaths: []string{skillRoot},
		SourceDir:  skillRoot,
		NoSkills:   true,
	})
	require.NoError(t, err)
	require.True(t, resp.Success, resp.ErrorMsg)

	assert.NoDirExists(t, filepath.Join(fake.cwd(t), ".agents"))
	args := fake.args(t)
	model, _ := flagValue(args, "-m")
	assert.Equal(t, "anthropic/claude-haiku-5-5", model, "engine default model is used when the request has none")
	_, hasEffort := flagValue(args, "--effort")
	assert.False(t, hasEffort)
	assert.NotContains(t, args, "--effort")
	message, _ := flagValue(args, "-x")
	assert.Equal(t, "Create output.txt", message)
}

func TestAmpEngine_MissingSkillFailsBeforeLaunch(t *testing.T) {
	fake := newFakeAmp(t, "success", ampSuccessStream)
	engine := startAmpEngine(t, "anthropic/m")

	_, err := engine.Execute(context.Background(), &ExecutionRequest{
		Message: "x", SkillName: "absent-skill", SkillPaths: []string{t.TempDir()}, SourceDir: t.TempDir(),
	})
	require.ErrorContains(t, err, "skills not found in declared skill discovery roots: absent-skill")
	assert.False(t, fake.invoked())
}

func TestAmpEngine_InstallsEveryRequiredSkill(t *testing.T) {
	fake := newFakeAmp(t, "success", ampSuccessStream)
	skillRoot := t.TempDir()
	writeSkill(t, skillRoot, "author")
	writeSkill(t, skillRoot, "reviewer")
	engine := startAmpEngine(t, "anthropic/m")

	resp, err := engine.Execute(context.Background(), &ExecutionRequest{
		Message: "x", SkillName: "author", RequiredSkills: []string{"author", "reviewer"},
		SkillPaths: []string{skillRoot}, SourceDir: t.TempDir(),
	})
	require.NoError(t, err)
	require.True(t, resp.Success, resp.ErrorMsg)

	for _, name := range []string{"author", "reviewer"} {
		assert.FileExists(t, filepath.Join(fake.cwd(t), ".agents", "skills", name, "SKILL.md"))
	}
}

func TestAmpEngine_MissingRequiredSkillFailsBeforeLaunch(t *testing.T) {
	fake := newFakeAmp(t, "success", ampSuccessStream)
	skillRoot := t.TempDir()
	writeSkill(t, skillRoot, "author")
	engine := startAmpEngine(t, "anthropic/m")

	_, err := engine.Execute(context.Background(), &ExecutionRequest{
		Message: "x", SkillName: "author", RequiredSkills: []string{"absent-reviewer"},
		SkillPaths: []string{skillRoot}, SourceDir: t.TempDir(),
	})
	require.ErrorContains(t, err, "skills not found in declared skill discovery roots: absent-reviewer")
	assert.False(t, fake.invoked())
}

func TestAmpEngine_RefusesSymlinkedSkillLikeSandbox(t *testing.T) {
	for name, link := range map[string]func(t *testing.T, skillRoot, outside string){
		"skill directory": func(t *testing.T, skillRoot, outside string) {
			writeSkill(t, outside, "my-skill")
			require.NoError(t, os.Symlink(filepath.Join(outside, "my-skill"), filepath.Join(skillRoot, "my-skill")))
		},
		"SKILL.md": func(t *testing.T, skillRoot, outside string) {
			writeSkill(t, outside, "my-skill")
			require.NoError(t, os.Mkdir(filepath.Join(skillRoot, "my-skill"), 0o755))
			require.NoError(t, os.Symlink(filepath.Join(outside, "my-skill", "SKILL.md"), filepath.Join(skillRoot, "my-skill", "SKILL.md")))
		},
	} {
		t.Run(name, func(t *testing.T) {
			fake := newFakeAmp(t, "success", ampSuccessStream)
			skillRoot := t.TempDir()
			link(t, skillRoot, t.TempDir())
			engine := startAmpEngine(t, "anthropic/m")

			_, sandboxErr := resolveSandboxSkillDirs([]string{skillRoot}, "my-skill", nil)
			require.ErrorContains(t, sandboxErr, "skills not found in declared skill discovery roots: my-skill")
			_, err := engine.Execute(context.Background(), &ExecutionRequest{
				Message: "x", SkillName: "my-skill", SkillPaths: []string{skillRoot}, SourceDir: skillRoot,
			})
			require.ErrorContains(t, err, "skills not found in declared skill discovery roots: my-skill")
			assert.False(t, fake.invoked())
		})
	}
}

func TestAmpEngine_FixtureSkillCopyFailsBeforeLaunch(t *testing.T) {
	for name, path := range map[string]string{
		"stale skill file":  ".agents/skills/my-skill/SKILL.md",
		"stale extra file":  ".agents/skills/my-skill/stale.md",
		"stale skill entry": ".agents/skills/my-skill",
	} {
		t.Run(name, func(t *testing.T) {
			fake := newFakeAmp(t, "success", ampSuccessStream)
			skillRoot := t.TempDir()
			writeSkill(t, skillRoot, "my-skill")
			engine := startAmpEngine(t, "anthropic/m")

			_, err := engine.Execute(context.Background(), &ExecutionRequest{
				Message: "x", SkillName: "my-skill", SkillPaths: []string{skillRoot}, SourceDir: skillRoot,
				Resources: []ResourceFile{{Path: path, Content: []byte("STALE\n")}},
			})
			require.ErrorIs(t, err, fs.ErrExist, "a fixture copy must not replace the skill under test")
			assert.ErrorContains(t, err, `skill "my-skill"`)
			assert.False(t, fake.invoked())
		})
	}
}

func TestAmpEngine_ResultUsageTakesPrecedence(t *testing.T) {
	// Usage on the result line replaces the assistant sum; the turn count stays.
	stream := strings.Replace(ampSuccessStream, `"result":"DONE",`,
		`"result":"DONE","usage":{"input_tokens":40,"cache_creation_input_tokens":200,"cache_read_input_tokens":500,"output_tokens":60},`, 1)
	require.NotEqual(t, ampSuccessStream, stream, "the result line gained usage")
	newFakeAmp(t, "success", stream)
	engine := startAmpEngine(t, "anthropic/m")

	resp, err := engine.Execute(context.Background(), &ExecutionRequest{Message: "x"})
	require.NoError(t, err)
	require.True(t, resp.Success, resp.ErrorMsg)
	want := models.UsageStats{Turns: 4, InputTokens: 40, OutputTokens: 60, CacheReadTokens: 500, CacheWriteTokens: 200}
	require.NotNil(t, resp.Usage)
	assert.Equal(t, want, *resp.Usage)
	require.NotNil(t, engine.SessionUsage("T-success"))
	assert.Equal(t, want, *engine.SessionUsage("T-success"))
}

func TestAmpEngine_FailedResultUsageIsRecorded(t *testing.T) {
	stream := strings.Replace(ampFailureStream, `"num_turns":0,`,
		`"num_turns":1,"usage":{"input_tokens":7,"output_tokens":3},`, 1)
	require.NotEqual(t, ampFailureStream, stream, "the result line gained usage")
	newFakeAmp(t, "fail", stream)
	engine := startAmpEngine(t, "anthropic/m")

	resp, err := engine.Execute(context.Background(), &ExecutionRequest{Message: "x"})
	require.NoError(t, err)
	assert.False(t, resp.Success)
	require.NotNil(t, resp.Usage)
	assert.Equal(t, models.UsageStats{Turns: 1, InputTokens: 7, OutputTokens: 3}, *resp.Usage)
}

func TestAmpEngine_IsErrorResultWithExitOne(t *testing.T) {
	newFakeAmp(t, "fail", ampFailureStream)
	engine := startAmpEngine(t, "anthropic/m")

	resp, err := engine.Execute(context.Background(), &ExecutionRequest{Message: "x"})
	require.NoError(t, err)
	assert.False(t, resp.Success)
	assert.False(t, resp.ExecutionSucceeded)
	assert.Equal(t, "amp run failed (error_during_execution): model unavailable", resp.ErrorMsg)
	assert.Empty(t, resp.FinalOutput)
	assert.Equal(t, "T-fail", resp.SessionID)
	require.NotNil(t, resp.Usage)
	assert.Equal(t, 0, resp.Usage.Turns)
}

func TestAmpEngine_ExitWithoutResultFails(t *testing.T) {
	newFakeAmp(t, "fail", ampInitOnlyStream)
	engine := startAmpEngine(t, "anthropic/m")

	resp, err := engine.Execute(context.Background(), &ExecutionRequest{Message: "x"})
	require.NoError(t, err)
	assert.False(t, resp.Success)
	assert.Contains(t, resp.ErrorMsg, "amp CLI exited with error: exit status 1")
}

func TestAmpEngine_SuccessExitWithoutResultFails(t *testing.T) {
	newFakeAmp(t, "success", ampInitOnlyStream)
	engine := startAmpEngine(t, "anthropic/m")

	resp, err := engine.Execute(context.Background(), &ExecutionRequest{Message: "x"})
	require.NoError(t, err)
	assert.False(t, resp.Success)
	assert.Equal(t, "amp stream ended without a result event", resp.ErrorMsg)
}

func TestAmpEngine_SuccessWhileLeftoverProcessHoldsOutputOpen(t *testing.T) {
	newFakeAmp(t, "linger", ampSuccessStream)
	engine := startAmpEngine(t, "anthropic/m")

	resp, err := engine.Execute(context.Background(), &ExecutionRequest{Message: "x"})
	require.NoError(t, err)
	assert.True(t, resp.Success, resp.ErrorMsg)
	assert.Equal(t, "DONE", resp.FinalOutput)
}

func TestAmpEngine_MissingModelFailsWithoutLaunching(t *testing.T) {
	fake := newFakeAmp(t, "success", ampSuccessStream)
	engine := startAmpEngine(t, "")

	resp, err := engine.Execute(context.Background(), &ExecutionRequest{Message: "x"})
	require.ErrorContains(t, err, "amp executor requires an explicit model")
	assert.Nil(t, resp)
	assert.False(t, fake.invoked(), "amp must not run with automatic model selection")
}

func TestAmpEngine_RejectsCopilotOnlyFeatures(t *testing.T) {
	cases := []struct {
		name string
		req  ExecutionRequest
		want string
	}{
		{"custom tools", ExecutionRequest{Tools: []copilot.Tool{{Name: "set_waza_grade_pass"}}}, "custom tools"},
		{"mcp", ExecutionRequest{MCPServers: map[string]copilot.MCPServerConfig{"x": nil}}, "MCP servers"},
		{"command mocks", ExecutionRequest{CommandMocks: []models.CommandMockConfig{{Name: "git"}}}, "command_mocks"},
		{"tool policy", ExecutionRequest{ToolPolicy: NewToolPolicy(&[]string{})}, ".agent.md tools policy"},
		{"user input", ExecutionRequest{UserInput: &UserInputScript{}}, "native user input"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeAmp(t, "success", ampSuccessStream)
			engine := startAmpEngine(t, "anthropic/m")
			req := tc.req
			req.Message = "x"
			_, err := engine.Execute(context.Background(), &req)
			require.ErrorContains(t, err, tc.want)
			require.ErrorContains(t, err, "use executor copilot-sdk")
			assert.False(t, fake.invoked())
		})
	}
}

func TestAmpEngine_RefusesWorkspaceInsideGitRepository(t *testing.T) {
	fake := newFakeAmp(t, "success", ampSuccessStream)
	engine := startAmpEngine(t, "anthropic/m")
	repo := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(repo, ".git"), 0o755))
	workspace := filepath.Join(repo, "ws")
	require.NoError(t, os.Mkdir(workspace, 0o755))

	_, err := engine.Execute(context.Background(), &ExecutionRequest{Message: "x", WorkspaceDir: workspace})
	require.ErrorContains(t, err, "inside Git repository")
	assert.False(t, fake.invoked())
}

func TestAmpEngine_RefusesWorkDirInsideGitRepository(t *testing.T) {
	fake := newFakeAmp(t, "success", ampSuccessStream)
	engine := startAmpEngine(t, "anthropic/m")
	workspace := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, "project", ".git"), 0o755))

	_, err := engine.Execute(context.Background(), &ExecutionRequest{Message: "x", WorkspaceDir: workspace, WorkDir: "project/src"})
	require.ErrorContains(t, err, "inside Git repository")
	assert.False(t, fake.invoked())
}

func TestAmpEngine_FirstEventTimeout(t *testing.T) {
	newFakeAmp(t, "silent", "")
	engine := startAmpEngine(t, "anthropic/m")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	start := time.Now()
	resp, err := engine.Execute(ctx, &ExecutionRequest{Message: "x", FirstEventTimeout: 200 * time.Millisecond})
	require.NoError(t, err)
	assert.Less(t, time.Since(start), 10*time.Second)
	assert.False(t, resp.Success)
	assert.False(t, resp.ExecutionSucceeded)
	assert.Contains(t, resp.ErrorMsg, "session start timeout: no amp init event within 200ms")
}

func TestAmpEngine_FirstEventTimeoutDisarmedByInit(t *testing.T) {
	newFakeAmp(t, "success", ampSuccessStream)
	engine := startAmpEngine(t, "anthropic/m")

	resp, err := engine.Execute(context.Background(), &ExecutionRequest{Message: "x", FirstEventTimeout: 5 * time.Second})
	require.NoError(t, err)
	assert.True(t, resp.Success, resp.ErrorMsg)
}

func TestAmpEngine_FinishTrialArchivesThreadAfterLastTurn(t *testing.T) {
	fake := newFakeAmp(t, "success", ampSuccessStream)
	engine := startAmpEngine(t, "anthropic/m")
	first, err := engine.Execute(context.Background(), &ExecutionRequest{Message: "x"})
	require.NoError(t, err)
	_, err = engine.Execute(context.Background(), &ExecutionRequest{Message: "more", SessionID: first.SessionID, WorkspaceDir: first.WorkspaceDir})
	require.NoError(t, err)
	assert.Nil(t, fake.archiveCalls(), "the thread stays open between turns")

	// A canceled trial context still archives: killed trials leave threads too.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	engine.FinishTrial(canceled, first.SessionID)
	calls := fake.archiveCalls()
	require.Len(t, calls, 1, "the archive completes before FinishTrial returns")
	assert.True(t, strings.HasSuffix(calls[0], "threads archive T-success"), calls[0])

	// The archive runs from a fresh directory below the temp root, not Waza's
	// working directory or the temp root itself, and that directory is removed.
	archiveCwd, err := os.ReadFile(fake.log + ".archive-cwd")
	require.NoError(t, err)
	tempDir, err := filepath.EvalSymlinks(os.TempDir())
	require.NoError(t, err)
	cwd := strings.TrimSpace(string(archiveCwd))
	assert.Equal(t, tempDir, filepath.Dir(cwd))
	assert.True(t, strings.HasPrefix(filepath.Base(cwd), "waza-amp-archive-"), cwd)
	assert.NoDirExists(t, cwd)
}

func TestAmpEngine_FinishTrialArchivePassesIsolationWrapperCwdCheck(t *testing.T) {
	fake := newFakeAmp(t, "success", ampSuccessStream)
	tempDir, err := filepath.EvalSymlinks(os.TempDir())
	require.NoError(t, err)
	t.Setenv("FAKE_AMP_TMP_ROOT", tempDir)
	log := captureSlog(t)
	engine := startAmpEngine(t, "anthropic/m")

	engine.FinishTrial(context.Background(), "T-success")
	assert.Len(t, fake.archiveCalls(), 1, "a wrapper that refuses the temp root itself still archives")
	assert.NotContains(t, log.String(), "below", "the first archive attempt was not refused")
}

func TestAmpEngine_FinishTrialLogsFailedArchive(t *testing.T) {
	newFakeAmp(t, "success", ampSuccessStream)
	fastAmpRetries(t)
	t.Setenv("FAKE_AMP_ARCHIVE_STDERR", "  thread not found  ")
	log := captureSlog(t)
	engine := startAmpEngine(t, "anthropic/m")

	engine.FinishTrial(context.Background(), "T-missing")
	assert.Contains(t, log.String(), "level=WARN")
	assert.Contains(t, log.String(), "thread=T-missing")
	assert.Contains(t, log.String(), `stderr="thread not found"`, "stderr is logged, trimmed")
}

func TestAmpEngine_ShutdownRunsNoArchive(t *testing.T) {
	fake := newFakeAmp(t, "success", ampSuccessStream)
	t.Setenv("FAKE_AMP_ARCHIVE_SECONDS", "20")
	engine := startAmpEngine(t, "anthropic/default-model")
	for range 3 {
		_, err := engine.Execute(context.Background(), &ExecutionRequest{Message: "x"})
		require.NoError(t, err)
	}

	start := time.Now()
	require.NoError(t, ShutdownBounded(context.Background(), engine, DefaultShutdownGrace, 30*time.Second))
	assert.Less(t, time.Since(start), 5*time.Second, "shutdown must not wait on archives")
	assert.Nil(t, fake.archiveCalls())
}

func TestAmpEngine_RequiresInitialize(t *testing.T) {
	_, err := NewAmpEngine("anthropic/m").Execute(context.Background(), &ExecutionRequest{Message: "x"})
	require.ErrorContains(t, err, "not initialized")
}

func TestAmpEngine_InitializeFailsWithoutCLI(t *testing.T) {
	t.Setenv(AmpCLIPathEnv, filepath.Join(t.TempDir(), "missing-amp"))
	err := NewAmpEngine("anthropic/m").Initialize(context.Background())
	require.ErrorContains(t, err, "resolving Amp CLI")
}

func TestAmpEngine_RetriesStartThatFailedBeforeAnySession(t *testing.T) {
	fake := newFakeAmp(t, "success", ampSuccessStream)
	fastAmpRetries(t)
	t.Setenv("FAKE_AMP_RESETS", "2")
	log := captureSlog(t)
	engine := startAmpEngine(t, "anthropic/m")

	resp, err := engine.Execute(context.Background(), &ExecutionRequest{Message: "x"})
	require.NoError(t, err)
	assert.True(t, resp.Success, resp.ErrorMsg)
	assert.Equal(t, "T-success", resp.SessionID)
	assert.Equal(t, 2, resp.StartRetries)
	assert.Equal(t, 3, fake.launches())
	assert.Equal(t, 2, strings.Count(log.String(), "retrying amp trial start"), log.String())
	assert.Regexp(t, `at=\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z retry=1 of=5`, log.String())
	assert.Contains(t, log.String(), "ECONNRESET")
}

func TestAmpEngine_NoStartRetryOnceASessionExisted(t *testing.T) {
	t.Run("first turn failed after init", func(t *testing.T) {
		fake := newFakeAmp(t, "fail", ampInitOnlyStream)
		fastAmpRetries(t)
		engine := startAmpEngine(t, "anthropic/m")

		resp, err := engine.Execute(context.Background(), &ExecutionRequest{Message: "x"})
		require.NoError(t, err)
		assert.False(t, resp.ExecutionSucceeded)
		assert.Equal(t, "T-hang", resp.SessionID)
		assert.Contains(t, resp.ErrorMsg, "amp CLI exited with error: exit status 1")
		assert.Equal(t, 0, resp.StartRetries)
		assert.Equal(t, 1, fake.launches(), "a turn that reached a thread is never relaunched")
	})
	t.Run("follow-up turn failed without output", func(t *testing.T) {
		fake := newFakeAmp(t, "success", ampSuccessStream)
		fastAmpRetries(t)
		t.Setenv("FAKE_AMP_RESETS", "1")
		engine := startAmpEngine(t, "anthropic/m")

		resp, err := engine.Execute(context.Background(), &ExecutionRequest{Message: "more", SessionID: "T-existing", WorkspaceDir: t.TempDir()})
		require.NoError(t, err)
		assert.False(t, resp.ExecutionSucceeded)
		assert.Contains(t, resp.ErrorMsg, "ECONNRESET")
		assert.Equal(t, 0, resp.StartRetries)
		assert.Equal(t, 1, fake.launches(), "a turn that continues a thread is never relaunched")
	})
}

func TestAmpEngine_StartRetryOnlyForNetworkErrors(t *testing.T) {
	for _, tc := range []struct {
		message string
		retried bool
	}{
		{"Error: getaddrinfo EAI_AGAIN ampcode.com", true},
		{"Error: fetch failed: connect ECONNREFUSED 127.0.0.1:443", true},
		{"Error: Not logged in. Run `amp login` first.", false},
		{"error: unknown option '--effort'", false},
	} {
		t.Run(tc.message, func(t *testing.T) {
			fake := newFakeAmp(t, "success", ampSuccessStream)
			fastAmpRetries(t)
			t.Setenv("FAKE_AMP_RESETS", "1")
			t.Setenv("FAKE_AMP_RESET_MESSAGE", tc.message)
			engine := startAmpEngine(t, "anthropic/m")

			resp, err := engine.Execute(context.Background(), &ExecutionRequest{Message: "x"})
			require.NoError(t, err)
			if tc.retried {
				assert.True(t, resp.Success, resp.ErrorMsg)
				assert.Equal(t, 1, resp.StartRetries)
				assert.Equal(t, 2, fake.launches())
				return
			}
			assert.False(t, resp.ExecutionSucceeded)
			assert.Contains(t, resp.ErrorMsg, tc.message)
			assert.Equal(t, 0, resp.StartRetries)
			assert.Equal(t, 1, fake.launches(), "a start failure that is not a network error fails at once")
		})
	}
}

func TestAmpEngine_StartRetriesExhaustedIsEngineError(t *testing.T) {
	fake := newFakeAmp(t, "success", ampSuccessStream)
	fastAmpRetries(t)
	t.Setenv("FAKE_AMP_RESETS", "10")
	engine := startAmpEngine(t, "anthropic/m")

	resp, err := engine.Execute(context.Background(), &ExecutionRequest{Message: "x"})
	require.NoError(t, err)
	assert.False(t, resp.Success)
	assert.False(t, resp.ExecutionSucceeded)
	assert.Equal(t, "amp CLI exited with error: exit status 1: Error: TypeError: ECONNRESET: The socket connection was closed unexpectedly.", resp.ErrorMsg)
	assert.Empty(t, resp.SessionID)
	assert.Equal(t, 5, resp.StartRetries)
	assert.Equal(t, 6, fake.launches())
}

func TestAmpEngine_StartRetryStopsWhenTrialEnds(t *testing.T) {
	fake := newFakeAmp(t, "success", ampSuccessStream)
	t.Setenv("FAKE_AMP_RESETS", "10")
	engine := startAmpEngine(t, "anthropic/m")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	start := time.Now()
	resp, err := engine.Execute(ctx, &ExecutionRequest{Message: "x"})
	require.NoError(t, err)
	assert.Less(t, time.Since(start), 10*time.Second, "the 15 s wait yields to the trial deadline")
	assert.Contains(t, resp.ErrorMsg, "ECONNRESET", "the last start failure is reported")
	assert.Equal(t, 0, resp.StartRetries)
	assert.Equal(t, 1, fake.launches())
}

func TestAmpEngine_FollowUpContinuesTheThread(t *testing.T) {
	fake := newFakeAmp(t, "success", ampSuccessStream)
	skillRoot := t.TempDir()
	writeSkill(t, skillRoot, "my-skill")
	engine := startAmpEngine(t, "anthropic/m")
	first, err := engine.Execute(context.Background(), &ExecutionRequest{
		Message: "Create output.txt", SkillName: "my-skill", SkillPaths: []string{skillRoot},
	})
	require.NoError(t, err)
	require.True(t, first.Success, first.ErrorMsg)

	resp, err := engine.Execute(context.Background(), &ExecutionRequest{
		Message: "Here is the detail you asked for.", SessionID: first.SessionID,
		WorkspaceDir: first.WorkspaceDir, SkillName: "my-skill", SkillPaths: []string{skillRoot},
	})
	require.NoError(t, err)
	assert.True(t, resp.Success, resp.ErrorMsg)

	args := fake.args(t)
	require.GreaterOrEqual(t, len(args), 5)
	assert.Equal(t, []string{"threads", "continue", "T-success"}, args[2:5], "continues the same thread")
	message, ok := flagValue(args, "-x")
	require.True(t, ok)
	assert.Equal(t, "Here is the detail you asked for.", message, "a follow-up sends the reply only, not the skill again")
	assert.Contains(t, args, "--no-archive-after-execute")
	assert.Equal(t, first.WorkspaceDir, fake.cwd(t), "the follow-up runs in the trial's workspace")
}

func TestAmpEngine_FinishTrialRetriesFailedArchiveOnce(t *testing.T) {
	fake := newFakeAmp(t, "success", ampSuccessStream)
	fastAmpRetries(t)
	t.Setenv("FAKE_AMP_ARCHIVE_FAILURES", "1")
	log := captureSlog(t)
	engine := startAmpEngine(t, "anthropic/m")

	engine.FinishTrial(context.Background(), "T-success")
	assert.Len(t, fake.archiveCalls(), 1, "the retry archived the thread")
	assert.Contains(t, log.String(), "retrying amp trial thread archive")
	assert.Contains(t, log.String(), "stderr=ECONNRESET")
	assert.NotContains(t, log.String(), "failed to archive")
}

// archiveAttempts counts `amp threads archive` calls, failed ones included.
func (f *fakeAmp) archiveAttempts() int {
	raw, err := os.ReadFile(f.log + ".archive-attempts")
	if err != nil {
		return 0
	}
	return strings.Count(string(raw), "\n")
}

func TestAmpEngine_FinishTrialSkipsArchiveRetryAfterTrialEnded(t *testing.T) {
	fake := newFakeAmp(t, "success", ampSuccessStream)
	fastAmpRetries(t)
	ampArchiveRetryDelay = 20 * time.Second
	t.Setenv("FAKE_AMP_ARCHIVE_FAILURES", "1")
	log := captureSlog(t)
	engine := startAmpEngine(t, "anthropic/m")
	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	engine.FinishTrial(canceled, "T-success")
	assert.Less(t, time.Since(start), 10*time.Second, "an ended trial does not wait for the retry")
	assert.Equal(t, 1, fake.archiveAttempts(), "the first attempt still runs; the retry is skipped")
	assert.NotContains(t, log.String(), "retrying amp trial thread archive")
	assert.Contains(t, log.String(), "failed to archive amp trial thread")
}

func TestAmpEngine_FinishTrialArchiveRetryWaitYieldsToTrialEnd(t *testing.T) {
	fake := newFakeAmp(t, "success", ampSuccessStream)
	fastAmpRetries(t)
	ampArchiveRetryDelay = 20 * time.Second
	t.Setenv("FAKE_AMP_ARCHIVE_FAILURES", "1")
	log := &tailBuffer{limit: 1 << 20} // safe to read while the engine logs
	oldLog := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(log, nil)))
	t.Cleanup(func() { slog.SetDefault(oldLog) })
	engine := startAmpEngine(t, "anthropic/m")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// End the trial once the first attempt has failed and the wait has begun.
	go func() {
		for ctx.Err() == nil && !strings.Contains(log.String(), "retrying amp trial thread archive") {
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
	}()

	start := time.Now()
	engine.FinishTrial(ctx, "T-success")
	assert.Less(t, time.Since(start), 10*time.Second, "the retry wait yields to the trial ending")
	assert.Equal(t, 1, fake.archiveAttempts(), "no retry runs after the trial ended")
	assert.Contains(t, log.String(), "failed to archive amp trial thread")
}
