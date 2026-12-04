package models

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func ampSpec() *EvalSpec {
	return &EvalSpec{Config: Config{TrialsPerTask: 1, TimeoutSec: 60, EngineType: "amp", ModelID: "anthropic/claude-haiku-5-5"}}
}

func TestEvalSpecAmpExecutorAcceptsTaskReasoningEffort(t *testing.T) {
	spec := ampSpec()
	require.NoError(t, spec.Validate())

	spec.Config.ReasoningEffort = "high"
	require.NoError(t, spec.Validate(), "reasoning_effort maps to amp --effort")

	spec.Config.ReasoningEffort = "extra-high"
	require.ErrorContains(t, spec.Validate(), "reasoning_effort must be one of")
}

func TestEvalSpecAmpExecutorRejectsCopilotOnlyConfiguration(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*EvalSpec)
		want   string
	}{
		{"judge reasoning effort", func(s *EvalSpec) { s.Config.JudgeReasoningEffort = "low" }, "judge_reasoning_effort requires executor copilot-sdk"},
		{"mcp servers", func(s *EvalSpec) { s.Config.ServerConfigs = map[string]any{"fs": map[string]any{"command": "x"}} }, "mcp_servers and mcp_mocks require executor copilot-sdk"},
		{"mcp mocks", func(s *EvalSpec) {
			s.SchemaVersion = "1.1"
			s.MCPMocks = []MCPMockConfig{{Name: "mock"}}
		}, "mcp_servers and mcp_mocks require executor copilot-sdk"},
		{"prompt grader", func(s *EvalSpec) {
			s.Graders = []GraderConfig{{Kind: GraderKindPrompt, Identifier: "judge", Parameters: PromptGraderParameters{Prompt: "grade"}}}
		}, `prompt grader "judge" requires executor copilot-sdk or mock`},
		{"command mocks", func(s *EvalSpec) {
			s.SchemaVersion = "1.3"
			s.CommandMocks = []CommandMockConfig{}
		}, "command_mocks requires executor copilot-sdk"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := ampSpec()
			tc.mutate(spec)
			require.ErrorContains(t, spec.Validate(), tc.want)
		})
	}
}

func TestEvalSpecPromptGraderStillAllowedForOtherExecutors(t *testing.T) {
	for _, executor := range []string{"mock", "copilot-sdk"} {
		spec := ampSpec()
		spec.Config.EngineType = executor
		spec.Graders = []GraderConfig{{Kind: GraderKindPrompt, Identifier: "judge", Parameters: PromptGraderParameters{Prompt: "grade"}}}
		require.NoError(t, spec.Validate(), executor)
	}
}

func TestTestCaseAmpExecutorRejectsMultiTurnAndJudges(t *testing.T) {
	followUps := &TestCase{TestID: "t", Stimulus: TaskStimulus{FollowUps: []string{"again"}}}
	require.ErrorContains(t, followUps.ValidateForExecutor("amp"), "follow_up_prompts and responder require executor copilot-sdk or mock")
	require.NoError(t, followUps.ValidateForExecutor("mock"))

	responder := &TestCase{TestID: "t", Stimulus: TaskStimulus{Responder: &ResponderConfig{}}}
	require.ErrorContains(t, responder.ValidateForExecutor("amp"), "follow_up_prompts and responder")

	judge := &TestCase{TestID: "t", Validators: []ValidatorInline{{Identifier: "judge", Kind: GraderKindPrompt, Parameters: PromptGraderParameters{Prompt: "grade"}}}}
	require.ErrorContains(t, judge.ValidateForExecutor("amp"), `prompt grader "judge" requires executor copilot-sdk or mock`)

	require.NoError(t, (&TestCase{TestID: "t"}).ValidateForExecutor("amp"))
}
