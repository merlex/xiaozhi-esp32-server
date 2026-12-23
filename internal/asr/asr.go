package asr

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/audio"
	"github.com/merlex/xiaozhi-esp32-server/internal/config"
)

// Recognizer converts mono PCM16 speech into text.
type Recognizer interface {
	Transcribe(ctx context.Context, pcm []int16, sampleRate int) (string, error)
}

// New builds the recognizer selected by config.
func New(cfg config.ASRConfig) (Recognizer, error) {
	switch cfg.Provider {
	case "openai_http":
		c := cfg.OpenAIHTTP
		timeout := c.Timeout.D()
		if timeout <= 0 {
			timeout = 30 * time.Second
		}
		return &openaiHTTP{
			baseURL:  strings.TrimRight(c.BaseURL, "/"),
			apiKey:   c.APIKey,
			model:    c.Model,
			language: c.Language,
			client:   &http.Client{Timeout: timeout},
		}, nil
	case "funasr_ws":
		c := cfg.FunASRWS
		timeout := c.Timeout.D()
		if timeout <= 0 {
			timeout = 30 * time.Second
		}
		return &funasrWS{url: c.URL, apiKey: c.APIKey, timeout: timeout}, nil
	default:
		return nil, fmt.Errorf("unsupported asr provider %q", cfg.Provider)
	}
}

type openaiHTTP struct {
	baseURL  string
	apiKey   string
	model    string
	language string
	client   *http.Client
}

func (p *openaiHTTP) Transcribe(ctx context.Context, pcm []int16, sampleRate int) (string, error) {
	wav := audio.EncodeWAV(pcm, sampleRate)
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", "speech.wav")
	if err != nil {
		return "", err
	}
	if _, err := fw.Write(wav); err != nil {
		return "", err
	}
	_ = mw.WriteField("model", p.model)
	if p.language != "" {
		_ = mw.WriteField("language", p.language)
	}
	if err := mw.Close(); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/audio/transcriptions", &body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("asr request: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("asr http %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("asr decode response: %w", err)
	}
	return strings.TrimSpace(out.Text), nil
}
