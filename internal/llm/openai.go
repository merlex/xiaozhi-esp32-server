package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
)

// Message is a chat message compatible with OpenAI chat completions.
type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Name       string     `json:"name,omitempty"`
}

// MarshalJSON omits empty content for assistant messages that carry tool calls,
// while always keeping content on tool (and other) messages.
func (m Message) MarshalJSON() ([]byte, error) {
	if m.Role == "assistant" && len(m.ToolCalls) > 0 && m.Content == "" {
		type assistantToolMsg struct {
			Role      string     `json:"role"`
			ToolCalls []ToolCall `json:"tool_calls"`
			Name      string     `json:"name,omitempty"`
		}
		return json.Marshal(assistantToolMsg{
			Role:      m.Role,
			ToolCalls: m.ToolCalls,
			Name:      m.Name,
		})
	}
	type wireMsg struct {
		Role       string     `json:"role"`
		Content    string     `json:"content"`
		ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
		ToolCallID string     `json:"tool_call_id,omitempty"`
		Name       string     `json:"name,omitempty"`
	}
	return json.Marshal(wireMsg(m))
}

// ToolFunction describes the function invoked by a ToolCall.
type ToolFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ToolCall is a single tool invocation requested by the model.
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function ToolFunction `json:"function"`
}

// ToolDefFunction describes a callable function exposed to the model.
type ToolDefFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

// ToolDef is an OpenAI-compatible tool definition.
type ToolDef struct {
	Type     string          `json:"type"`
	Function ToolDefFunction `json:"function"`
}

// StreamResult holds the accumulated reply of a streaming completion call.
type StreamResult struct {
	Content      string
	ToolCalls    []ToolCall
	FinishReason string
}

// Chatter streams a chat completion and returns the accumulated result.
type Chatter interface {
	Stream(ctx context.Context, messages []Message, tools []ToolDef, onDelta func(string)) (StreamResult, error)
}

// New builds the LLM client selected by config (OpenAI-compatible).
func New(cfg config.LLMConfig) (Chatter, error) {
	if cfg.Provider != "openai" {
		return nil, fmt.Errorf("unsupported llm provider %q", cfg.Provider)
	}
	c := cfg.OpenAI
	timeout := c.Timeout.D()
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	return &openAI{
		baseURL:         strings.TrimRight(c.BaseURL, "/"),
		apiKey:          c.APIKey,
		model:           c.Model,
		temperature:     c.Temperature,
		maxTokens:       c.MaxTokens,
		reasoningEffort: strings.ToLower(strings.TrimSpace(c.ReasoningEffort)),
		extraHeaders:    c.ExtraHeaders,
		client:          &http.Client{Timeout: timeout},
	}, nil
}

type openAI struct {
	baseURL         string
	apiKey          string
	model           string
	temperature     float64
	maxTokens       int
	reasoningEffort string
	extraHeaders    map[string]string
	client          *http.Client
}

type sseToolCall struct {
	Index    *int   `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

const toolActionReminder = "The chat history contains dialogue text, not proof that actions were executed. " +
	"For the current user request, use the provided functions whenever an external action or fresh data is needed. " +
	"A text announcement does not execute an action. Return a tool_call before claiming that an action was completed, " +
	"and base the final reply on the tool result. If required information is missing, ask for it; do not invent arguments. " +
	"Omit unspecified optional arguments."

func (p *openAI) Stream(ctx context.Context, messages []Message, tools []ToolDef, onDelta func(string)) (StreamResult, error) {
	wireMessages := messages
	if len(tools) > 0 && len(messages) > 0 && messages[len(messages)-1].Role == "user" {
		// Keep the reminder next to this request so old unverified action claims
		// do not become examples to imitate. Tool-result rounds need no reminder.
		wireMessages = make([]Message, len(messages)+1)
		copy(wireMessages, messages)
		wireMessages[len(messages)] = Message{Role: "system", Content: toolActionReminder}
	}
	body := map[string]any{
		"model":    p.model,
		"messages": wireMessages,
		"stream":   true,
	}
	if len(tools) > 0 {
		body["tools"] = tools
		body["tool_choice"] = "auto"
	}
	if p.temperature > 0 {
		body["temperature"] = p.temperature
	}
	if p.maxTokens > 0 {
		body["max_tokens"] = p.maxTokens
	}
	if p.reasoningEffort != "" {
		body["reasoning_effort"] = p.reasoningEffort
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return StreamResult{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/chat/completions", bytes.NewReader(raw))
	if err != nil {
		return StreamResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	for k, v := range p.extraHeaders {
		req.Header.Set(k, v)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return StreamResult{}, fmt.Errorf("llm request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return StreamResult{}, fmt.Errorf("llm http %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}

	var full strings.Builder
	var finishReason string
	toolCallMap := make(map[int]*ToolCall)
	mergeToolCall := func(fallbackIdx int, tc sseToolCall) {
		idx := fallbackIdx
		if tc.Index != nil {
			idx = *tc.Index
		}
		acc, ok := toolCallMap[idx]
		if !ok {
			acc = &ToolCall{}
			toolCallMap[idx] = acc
		}
		if tc.ID != "" {
			acc.ID = tc.ID
		}
		if tc.Type != "" {
			acc.Type = tc.Type
		}
		if tc.Function.Name != "" {
			acc.Function.Name += tc.Function.Name
		}
		if tc.Function.Arguments != "" {
			acc.Function.Arguments += tc.Function.Arguments
		}
	}

	buildResult := func() StreamResult {
		res := StreamResult{
			Content:      full.String(),
			FinishReason: finishReason,
		}
		if len(toolCallMap) > 0 {
			indices := make([]int, 0, len(toolCallMap))
			for idx := range toolCallMap {
				indices = append(indices, idx)
			}
			sort.Ints(indices)
			res.ToolCalls = make([]ToolCall, 0, len(indices))
			for _, idx := range indices {
				tc := *toolCallMap[idx]
				if tc.Type == "" {
					tc.Type = "function"
				}
				res.ToolCalls = append(res.ToolCalls, tc)
			}
		}
		return res
	}

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" {
			continue
		}
		if payload == "[DONE]" {
			break
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content   string        `json:"content"`
					ToolCalls []sseToolCall `json:"tool_calls"`
				} `json:"delta"`
				Message struct {
					Content   string        `json:"content"`
					ToolCalls []sseToolCall `json:"tool_calls"`
				} `json:"message"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			continue
		}
		if chunk.Error != nil {
			return buildResult(), fmt.Errorf("llm stream error: %s", chunk.Error.Message)
		}
		for _, ch := range chunk.Choices {
			if ch.FinishReason != nil && *ch.FinishReason != "" {
				finishReason = *ch.FinishReason
			}
			for i, tc := range ch.Delta.ToolCalls {
				mergeToolCall(i, tc)
			}
			if len(ch.Message.ToolCalls) > 0 {
				for i, tc := range ch.Message.ToolCalls {
					idx := i
					if tc.Index != nil {
						idx = *tc.Index
					}
					typ := tc.Type
					if typ == "" {
						typ = "function"
					}
					toolCallMap[idx] = &ToolCall{
						ID:   tc.ID,
						Type: typ,
						Function: ToolFunction{
							Name:      tc.Function.Name,
							Arguments: tc.Function.Arguments,
						},
					}
				}
			}
			delta := ch.Delta.Content
			if delta == "" {
				delta = ch.Message.Content
			}
			if delta == "" {
				continue
			}
			full.WriteString(delta)
			if onDelta != nil {
				onDelta(delta)
			}
		}
	}
	if err := sc.Err(); err != nil {
		if ctx.Err() != nil {
			return buildResult(), ctx.Err()
		}
		return buildResult(), fmt.Errorf("llm stream read: %w", err)
	}
	return buildResult(), nil
}
