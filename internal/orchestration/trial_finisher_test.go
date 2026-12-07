package orchestration

import (
	"context"
	"testing"

	"github.com/microsoft/waza/internal/config"
	"github.com/microsoft/waza/internal/execution"
	"github.com/microsoft/waza/internal/models"
	"github.com/stretchr/testify/require"
)

type trialFinisherTestEngine struct {
	turns    int
	finished []string
	turnsAt  []int
}

func (e *trialFinisherTestEngine) Initialize(context.Context) error { return nil }
func (e *trialFinisherTestEngine) Shutdown(context.Context) error   { return nil }
func (e *trialFinisherTestEngine) SessionUsage(string) *models.UsageStats {
	return nil
}
func (e *trialFinisherTestEngine) Execute(context.Context, *execution.ExecutionRequest) (*execution.ExecutionResponse, error) {
	e.turns++
	return &execution.ExecutionResponse{Success: true, ExecutionSucceeded: true, SessionID: "T-1", WorkspaceDir: "/workspace"}, nil
}
func (e *trialFinisherTestEngine) FinishTrial(_ context.Context, sessionID string) {
	e.finished = append(e.finished, sessionID)
	e.turnsAt = append(e.turnsAt, e.turns)
}

func TestTrialFinisherRunsOnceAfterFinalTurn(t *testing.T) {
	engine := &trialFinisherTestEngine{}
	runner := NewEvalRunner(
		config.NewEvalConfig(&models.EvalSpec{Config: models.Config{TimeoutSec: 30}}),
		engine,
		WithSkipGraders(),
	)

	runner.executeRun(context.Background(), &models.TestCase{
		Stimulus: models.TaskStimulus{Message: "start", FollowUps: []string{"next", "last"}},
	}, 1)

	require.Equal(t, []string{"T-1"}, engine.finished, "the trial finishes its thread before executeRun returns")
	require.Equal(t, []int{3}, engine.turnsAt, "after the final follow-up turn")
}
