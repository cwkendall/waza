package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/microsoft/waza/internal/execution"
	"github.com/microsoft/waza/internal/models"
)

// fakeAmpRunScript appends one line per trial turn recording the requested
// model and whether the target skill was installed, creates output.txt only
// when the skill is installed, and replays a synthetic Amp stream. Thread
// archive calls made when each trial ends are accepted and not recorded.
const fakeAmpRunScript = `#!/bin/sh
case " $* " in
  *" threads archive "*) exit 0 ;;
esac
model=""
prev=""
for a in "$@"; do
  if [ "$prev" = "-m" ]; then model="$a"; fi
  prev="$a"
done
if [ -f .agents/skills/amp-skill/SKILL.md ]; then skill=present; else skill=absent; fi
printf '%s %s\n' "$model" "$skill" >> "$FAKE_AMP_LOG"
# Only the skill-assisted agent creates the file, so the baseline fails.
if [ "$skill" = present ]; then printf 'HELLO\n' > output.txt; fi
cat <<'EOF'
{"type":"system","subtype":"init","cwd":"/tmp/ws","session_id":"T-run","tools":["create_file"],"mcp_servers":[],"agent_mode":"anthropic/fake-model"}
{"type":"assistant","message":{"content":[{"type":"tool_use","id":"TU-1","name":"create_file","input":{"path":"output.txt","content":"HELLO\n"}}],"usage":{"input_tokens":3,"cache_creation_input_tokens":40,"cache_read_input_tokens":0,"output_tokens":6}},"session_id":"T-run"}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"TU-1","content":"created","is_error":false}]},"session_id":"T-run"}
{"type":"assistant","message":{"content":[{"type":"text","text":"DONE"}],"usage":{"input_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":40,"output_tokens":2}},"session_id":"T-run"}
{"type":"result","subtype":"success","duration_ms":250,"is_error":false,"num_turns":2,"result":"DONE","session_id":"T-run"}
EOF
`

func writeAmpEvalFixture(t *testing.T, graders string) (dir, specPath, log string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake amp CLI is a POSIX shell script")
	}
	dir = t.TempDir()
	skillDir := filepath.Join(dir, "skills", "amp-skill")
	require.NoError(t, os.MkdirAll(skillDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: amp-skill\ndescription: Creates files.\n---\n# Body\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "tasks"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tasks", "create.yaml"), []byte("id: create\nname: Create file\ninputs:\n  prompt: \"Create output.txt containing HELLO, then reply DONE.\"\n"), 0o644))
	spec := `name: amp-eval
skill: amp-skill
version: "1.0"
config:
  trials_per_task: 1
  timeout_seconds: 60
  executor: amp
  model: anthropic/claude-haiku-5-5
  reasoning_effort: low
  skill_directories: [skills]
tasks:
  - "tasks/*.yaml"
graders:
` + graders
	specPath = filepath.Join(dir, "eval.yaml")
	require.NoError(t, os.WriteFile(specPath, []byte(spec), 0o644))

	script := filepath.Join(t.TempDir(), "amp")
	require.NoError(t, os.WriteFile(script, []byte(fakeAmpRunScript), 0o755))
	log = filepath.Join(t.TempDir(), "invocations.log")
	t.Setenv(execution.AmpCLIPathEnv, script)
	t.Setenv("FAKE_AMP_LOG", log)
	return dir, specPath, log
}

const ampFileAndTextGraders = `  - type: file
    name: created
    config:
      must_exist: [output.txt]
      content_patterns:
        - path: output.txt
          must_match: ["^HELLO"]
  - type: text
    name: replied
    config:
      contains: [DONE]
`

func TestRunCommand_AmpExecutorGradesFilesWithBaseline(t *testing.T) {
	resetRunGlobals()
	t.Cleanup(resetRunGlobals)
	dir, specPath, log := writeAmpEvalFixture(t, ampFileAndTextGraders)
	t.Chdir(dir)
	results := filepath.Join(t.TempDir(), "results.json")

	cmd := newRunCommand()
	cmd.SetArgs([]string{specPath, "--baseline", "--output", results})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	require.NoError(t, cmd.Execute())

	invocations, err := os.ReadFile(log)
	require.NoError(t, err)
	assert.Equal(t, "anthropic/claude-haiku-5-5 present\nanthropic/claude-haiku-5-5 absent\n", string(invocations),
		"assisted pass installs the skill, baseline pass does not")

	data, err := os.ReadFile(results)
	require.NoError(t, err)
	var outcome models.EvaluationOutcome
	require.NoError(t, json.Unmarshal(data, &outcome))
	assert.Equal(t, "amp", outcome.Setup.EngineType)
	require.Len(t, outcome.TestOutcomes, 1)
	task := outcome.TestOutcomes[0]
	assert.Equal(t, models.StatusPassed, task.Status)
	require.Len(t, task.Runs, 1)
	run := task.Runs[0]
	assert.Equal(t, models.StatusPassed, run.Status, run.ErrorMsg)
	assert.Equal(t, "DONE", run.FinalOutput)
	assert.True(t, run.Validations["created"].Passed)
	assert.True(t, run.Validations["replied"].Passed)
	require.NotNil(t, run.Usage)
	assert.Equal(t, models.UsageStats{Turns: 2, InputTokens: 4, OutputTokens: 8, CacheReadTokens: 40, CacheWriteTokens: 40}, *run.Usage)
	require.NotNil(t, outcome.BaselineOutcome)
	require.Len(t, outcome.BaselineOutcome.TestOutcomes, 1)
	baselineRun := outcome.BaselineOutcome.TestOutcomes[0].Runs[0]
	assert.Equal(t, models.StatusFailed, baselineRun.Status)
	assert.False(t, baselineRun.Validations["created"].Passed, "baseline workspace has no output.txt")
	assert.True(t, baselineRun.Validations["replied"].Passed)
}

func TestRunCommand_AmpExecutorRejectsPromptGraders(t *testing.T) {
	resetRunGlobals()
	t.Cleanup(resetRunGlobals)
	dir, specPath, log := writeAmpEvalFixture(t, `  - type: prompt
    name: judge
    config:
      prompt: "Did the agent create the file?"
`)
	t.Chdir(dir)

	cmd := newRunCommand()
	cmd.SetArgs([]string{specPath})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	err := cmd.Execute()
	require.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), `prompt grader "judge" requires executor copilot-sdk or mock`), err.Error())
	assert.NoFileExists(t, log, "amp must not run when the spec is rejected")
}
