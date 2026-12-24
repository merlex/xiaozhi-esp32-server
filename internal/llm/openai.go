package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
)

// Message is a chat message.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Chatter streams a chat completion and returns the full reply.
type Chatter interface {
	Stream(ctx context.Context, messages []Message, onDelta func(string)) (string, error)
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

func (p *openAI) Stream(ctx context.Context, messages []Message, onDelta func(string)) (string, error) {
	body := map[string]any{
		"model":    p.model,
		"messages": messages,
		"stream":   true,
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
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/chat/completions", bytes.NewReader(raw))
	if err != nil {
		return "", err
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
		return "", fmt.Errorf("llm request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("llm http %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}

	var full strings.Builder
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
					Content string `json:"content"`
				} `json:"delta"`
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			continue
		}
		if chunk.Error != nil {
			return full.String(), fmt.Errorf("llm stream error: %s", chunk.Error.Message)
		}
		for _, ch := range chunk.Choices {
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
			return full.String(), ctx.Err()
		}
		return full.String(), fmt.Errorf("llm stream read: %w", err)
	}
	return full.String(), nil
}
