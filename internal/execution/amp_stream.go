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
	"github.com/microsoft/waza/internal/secretvalues"
)

// ampStreamResult is the observed outcome of one `amp -x --stream-json` run.
// Fields are populated only from lines that were actually observed; a run
// that never emitted a result line has HasResult false.
type ampStreamResult struct {
	// Lines counts the output lines read, including blank and unknown ones.
	Lines            int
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
	// Events mirrors assistant text and tool calls as SDK session events, so
	// results carry the same transcript and tool_events as Copilot runs.
	Events []copilot.SessionEvent
	// Usage is nil when no usage and no result turn count was observed. Token
	// counts come from the result line's usage when present, otherwise from
	// the sum of assistant usage.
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
	Error     *string     `json:"error"` // reason on a failed result line
	IsError   bool        `json:"is_error"`
	NumTurns  *int        `json:"num_turns"`
	Usage     *ampUsage   `json:"usage"` // run totals on a result line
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
// callers can still report what was observed. Every occurrence of a value
// that secrets returns, called afresh for each line, is redacted from the line
// before it is decoded, so nothing built from the stream (events, tool calls,
// final output) carries one.
func parseAmpStream(r io.Reader, secrets func() secretvalues.Set, callbacks ampStreamCallbacks) (*ampStreamResult, error) {
	result := &ampStreamResult{}
	var usage *models.UsageStats
	toolIndex := map[string]int{}

	reader := bufio.NewReader(r)
	lineNumber := 0
	for {
		raw, readErr := reader.ReadBytes('\n')
		if len(raw) > 0 {
			lineNumber++
			result.Lines = lineNumber
			if err := applyAmpStreamLine(raw, lineNumber, secrets(), result, &usage, toolIndex, callbacks); err != nil {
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

func applyAmpStreamLine(raw []byte, lineNumber int, secrets secretvalues.Set, result *ampStreamResult, usage **models.UsageStats, toolIndex map[string]int, callbacks ampStreamCallbacks) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	trimmed = redactAmpLine(trimmed, secrets)
	var line ampStreamLine
	if err := json.Unmarshal(trimmed, &line); err != nil {
		return fmt.Errorf("amp stream line %d is not valid JSON: %w", lineNumber, err)
	}
	if line.SessionID != "" && result.SessionID == "" {
		result.SessionID = line.SessionID
	}

	switch line.Type {
	case "system":
		applyAmpInit(&line, result, callbacks)
	case "assistant":
		if line.Message != nil {
			applyAmpAssistant(line.Message, result, usage, toolIndex, callbacks)
		}
	case "user":
		if line.Message != nil {
			applyAmpToolResults(line.Message, result, toolIndex)
		}
	case "result":
		applyAmpResult(&line, result, usage)
	}
	return nil
}

// redactAmpLine returns a JSON line with secrets redacted from every string,
// including object keys. It works on decoded strings, so a secret is found
// however the line escapes it, and re-encodes the line, so the result stays
// valid JSON. A line that is not exactly one JSON value is returned unchanged
// for the caller to reject.
func redactAmpLine(line []byte, secrets secretvalues.Set) []byte {
	if secrets.Empty() {
		return line
	}
	decoder := json.NewDecoder(bytes.NewReader(line))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return line
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return line
	}
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(redactJSONStrings(value, secrets)); err != nil {
		return line
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n"))
}

func redactJSONStrings(value any, secrets secretvalues.Set) any {
	switch v := value.(type) {
	case string:
		redacted, _ := secrets.Redact(v)
		return redacted
	case []any:
		for i := range v {
			v[i] = redactJSONStrings(v[i], secrets)
		}
		return v
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			redactedKey, _ := secrets.Redact(key)
			out[redactedKey] = redactJSONStrings(item, secrets)
		}
		return out
	default:
		return value
	}
}

// applyAmpInit records the first init line.
func applyAmpInit(line *ampStreamLine, result *ampStreamResult, callbacks ampStreamCallbacks) {
	if line.Subtype != "init" || result.HasInit {
		return
	}
	result.HasInit = true
	result.Model = line.AgentMode
	if callbacks.OnInit != nil {
		callbacks.OnInit()
	}
}

// applyAmpAssistant sums an assistant message's usage and records its tool calls.
func applyAmpAssistant(message *ampMessage, result *ampStreamResult, usage **models.UsageStats, toolIndex map[string]int, callbacks ampStreamCallbacks) {
	if callbacks.OnAssistant != nil {
		callbacks.OnAssistant()
	}
	if u := message.Usage; u != nil {
		if *usage == nil {
			*usage = &models.UsageStats{}
		}
		(*usage).InputTokens += u.InputTokens
		(*usage).OutputTokens += u.OutputTokens
		(*usage).CacheReadTokens += u.CacheReadInputTokens
		(*usage).CacheWriteTokens += u.CacheCreationInputTokens
	}
	for _, block := range message.Content {
		if block.Type == "text" && block.Text != "" {
			result.Events = append(result.Events, copilot.SessionEvent{Data: &copilot.AssistantMessageData{Content: block.Text}})
		}
		if block.Type != "tool_use" || block.Name == "" {
			continue
		}
		recordAmpToolUse(block, result, toolIndex)
		if callbacks.OnToolUse != nil {
			callbacks.OnToolUse()
		}
	}
}

// recordAmpToolUse records a tool call and its start event and, for the skill
// tool, a skill invocation.
func recordAmpToolUse(block ampContentBlock, result *ampStreamResult, toolIndex map[string]int) {
	result.Events = append(result.Events, copilot.SessionEvent{Data: &copilot.ToolExecutionStartData{ToolCallID: block.ID, ToolName: block.Name, Arguments: block.Input}})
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
}

// applyAmpToolResults completes the tool calls a user message answers.
func applyAmpToolResults(message *ampMessage, result *ampStreamResult, toolIndex map[string]int) {
	for _, block := range message.Content {
		if block.Type != "tool_result" {
			continue
		}
		i, ok := toolIndex[block.ToolUseID]
		if !ok {
			continue
		}
		result.ToolCalls[i].Success = !block.IsError
		result.ToolCalls[i].Result = &copilot.ToolExecutionCompleteResult{Content: ampToolResultText(block.Content)}
		result.Events = append(result.Events, copilot.SessionEvent{Data: &copilot.ToolExecutionCompleteData{ToolCallID: block.ToolUseID, Success: !block.IsError, Result: result.ToolCalls[i].Result}})
	}
}

// applyAmpResult records the final result line.
func applyAmpResult(line *ampStreamLine, result *ampStreamResult, usage **models.UsageStats) {
	result.HasResult = true
	result.ResultSubtype = line.Subtype
	result.IsError = line.IsError
	// A failed run carries its reason in error, a successful one its answer in result.
	switch {
	case line.IsError && line.Error != nil:
		result.FinalOutput = *line.Error
	case line.Result != nil:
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
	if u := line.Usage; u != nil {
		if *usage == nil {
			*usage = &models.UsageStats{}
		}
		(*usage).InputTokens = u.InputTokens
		(*usage).OutputTokens = u.OutputTokens
		(*usage).CacheReadTokens = u.CacheReadInputTokens
		(*usage).CacheWriteTokens = u.CacheCreationInputTokens
	}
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
