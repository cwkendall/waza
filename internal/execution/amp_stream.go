package execution

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/go-viper/mapstructure/v2"
	copilot "github.com/microsoft/copilot-sdk/go/v2"

	"github.com/microsoft/waza/internal/models"
)

// ampStreamResult is the observed outcome of one `amp -x --stream-json` run.
// Fields are populated only from lines that were actually observed; a run
// that never emitted a result line has HasResult false.
type ampStreamResult struct {
	HasInit          bool
	SessionID        string
	Model            string
	HasResult        bool
	ResultSubtype    string
	IsError          bool
	FinalOutput      string
	DurationMs       int64
	ToolCalls        []models.ToolCall
	SkillInvocations []SkillInvocation
	// Usage is nil when no assistant usage and no result turn count was observed.
	Usage *models.UsageStats
}

// ampStreamCallbacks receives progress notifications while the stream is read.
// Every callback is optional.
type ampStreamCallbacks struct {
	OnInit      func()
	OnAssistant func()
	OnToolUse   func()
}

type ampStreamLine struct {
	Type      string      `json:"type"`
	Subtype   string      `json:"subtype"`
	SessionID string      `json:"session_id"`
	AgentMode string      `json:"agent_mode"`
	Message   *ampMessage `json:"message"`
	Result    *string     `json:"result"`
	IsError   bool        `json:"is_error"`
	NumTurns  *int        `json:"num_turns"`
	Duration  *int64      `json:"duration_ms"`
}

type ampMessage struct {
	Content []ampContentBlock `json:"content"`
	Usage   *ampUsage         `json:"usage"`
}

type ampContentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     map[string]any  `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

type ampUsage struct {
	InputTokens              int `json:"input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	OutputTokens             int `json:"output_tokens"`
}

// parseAmpStream reads Amp's newline-delimited `--stream-json` output and
// maps it to waza's engine-neutral observations. It returns the partial
// result together with an error for malformed lines or read failures so
// callers can still report what was observed.
func parseAmpStream(r io.Reader, callbacks ampStreamCallbacks) (*ampStreamResult, error) {
	result := &ampStreamResult{}
	var usage *models.UsageStats
	toolIndex := map[string]int{}

	reader := bufio.NewReader(r)
	lineNumber := 0
	for {
		raw, readErr := reader.ReadBytes('\n')
		if len(raw) > 0 {
			lineNumber++
			if err := applyAmpStreamLine(raw, lineNumber, result, &usage, toolIndex, callbacks); err != nil {
				result.Usage = usage
				return result, err
			}
		}
		if readErr != nil {
			result.Usage = usage
			if errors.Is(readErr, io.EOF) {
				return result, nil
			}
			return result, fmt.Errorf("reading amp stream: %w", readErr)
		}
	}
}

func applyAmpStreamLine(raw []byte, lineNumber int, result *ampStreamResult, usage **models.UsageStats, toolIndex map[string]int, callbacks ampStreamCallbacks) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	var line ampStreamLine
	if err := json.Unmarshal(trimmed, &line); err != nil {
		return fmt.Errorf("amp stream line %d is not valid JSON: %w", lineNumber, err)
	}
	if line.SessionID != "" && result.SessionID == "" {
		result.SessionID = line.SessionID
	}

	switch line.Type {
	case "system":
		if line.Subtype != "init" || result.HasInit {
			return nil
		}
		result.HasInit = true
		result.Model = line.AgentMode
		if callbacks.OnInit != nil {
			callbacks.OnInit()
		}
	case "assistant":
		if line.Message == nil {
			return nil
		}
		if callbacks.OnAssistant != nil {
			callbacks.OnAssistant()
		}
		if u := line.Message.Usage; u != nil {
			if *usage == nil {
				*usage = &models.UsageStats{}
			}
			(*usage).InputTokens += u.InputTokens
			(*usage).OutputTokens += u.OutputTokens
			(*usage).CacheReadTokens += u.CacheReadInputTokens
			(*usage).CacheWriteTokens += u.CacheCreationInputTokens
		}
		for _, block := range line.Message.Content {
			if block.Type != "tool_use" || block.Name == "" {
				continue
			}
			call := models.ToolCall{ID: block.ID, Name: block.Name}
			if block.Input != nil {
				// Unknown keys land in Arguments.Extra, so argument matchers
				// see the complete input bag.
				_ = mapstructure.Decode(block.Input, &call.Arguments)
			}
			if block.ID != "" {
				toolIndex[block.ID] = len(result.ToolCalls)
			}
			result.ToolCalls = append(result.ToolCalls, call)
			if block.Name == "skill" {
				if name, ok := block.Input["name"].(string); ok && name != "" {
					result.SkillInvocations = append(result.SkillInvocations, SkillInvocation{Name: name})
				}
			}
			if callbacks.OnToolUse != nil {
				callbacks.OnToolUse()
			}
		}
	case "user":
		if line.Message == nil {
			return nil
		}
		for _, block := range line.Message.Content {
			if block.Type != "tool_result" {
				continue
			}
			i, ok := toolIndex[block.ToolUseID]
			if !ok {
				continue
			}
			result.ToolCalls[i].Success = !block.IsError
			result.ToolCalls[i].Result = &copilot.ToolExecutionCompleteResult{Content: ampToolResultText(block.Content)}
		}
	case "result":
		result.HasResult = true
		result.ResultSubtype = line.Subtype
		result.IsError = line.IsError
		if line.Result != nil {
			result.FinalOutput = *line.Result
		}
		if line.Duration != nil {
			result.DurationMs = *line.Duration
		}
		if line.NumTurns != nil {
			if *usage == nil {
				*usage = &models.UsageStats{}
			}
			(*usage).Turns = *line.NumTurns
		}
	}
	return nil
}

// ampToolResultText returns a tool result's text: a JSON string is unquoted,
// any other JSON value (such as content blocks) is kept verbatim.
func ampToolResultText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text
	}
	return string(raw)
}
