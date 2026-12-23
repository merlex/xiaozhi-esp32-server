package tts

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/difyz9/edge-tts-go/pkg/communicate"

	"github.com/merlex/xiaozhi-esp32-server/internal/audio"
	"github.com/merlex/xiaozhi-esp32-server/internal/config"
)

// Result is synthesized mono PCM16 audio and its sample rate.
type Result struct {
	PCM        []int16
	SampleRate int
}

// Synthesizer converts a text sentence into PCM audio.
type Synthesizer interface {
	Synthesize(ctx context.Context, text string) (Result, error)
}

// New builds the TTS provider selected by config.
func New(cfg config.TTSConfig) (Synthesizer, error) {
	switch cfg.Provider {
	case "edge":
		e := cfg.Edge
		return &edgeTTS{voice: e.Voice, rate: e.Rate, volume: e.Volume, pitch: e.Pitch, connectTimeout: e.ConnectTimeout, receiveTimeout: e.ReceiveTimeout}, nil
	case "openai":
		o := cfg.OpenAI
		timeout := o.Timeout.D()
		if timeout <= 0 {
			timeout = 30 * time.Second
		}
		format := o.ResponseFormat
		if format == "" {
			format = "pcm"
		}
		return &openAITTS{
			baseURL: strings.TrimRight(o.BaseURL, "/"),
			apiKey:  o.APIKey,
			model:   o.Model,
			voice:   o.Voice,
			format:  format,
			client:  &http.Client{Timeout: timeout},
		}, nil
	default:
		return nil, fmt.Errorf("unsupported tts provider %q", cfg.Provider)
	}
}

type edgeTTS struct {
	voice          string
	rate           string
	volume         string
	pitch          string
	connectTimeout int
	receiveTimeout int
}

func (p *edgeTTS) Synthesize(ctx context.Context, text string) (Result, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return Result{}, nil
	}
	comm, err := communicate.NewCommunicate(text, p.voice, p.rate, p.volume, p.pitch, "", p.connectTimeout, p.receiveTimeout)
	if err != nil {
		return Result{}, fmt.Errorf("edge tts init: %w", err)
	}
	chunks, errs := comm.Stream(ctx)
	var mp3Data bytes.Buffer
	for chunks != nil || errs != nil {
		select {
		case <-ctx.Done():
			return Result{}, ctx.Err()
		case ch, ok := <-chunks:
			if !ok {
				chunks = nil
				continue
			}
			if ch.Type == "audio" && len(ch.Data) > 0 {
				mp3Data.Write(ch.Data)
			}
		case err, ok := <-errs:
			if !ok {
				errs = nil
				continue
			}
			if err != nil {
				return Result{}, fmt.Errorf("edge tts stream: %w", err)
			}
		}
	}
	if mp3Data.Len() == 0 {
		return Result{}, fmt.Errorf("edge tts: no audio received")
	}
	pcm, sr, err := audio.DecodeMP3(mp3Data.Bytes())
	if err != nil {
		return Result{}, fmt.Errorf("edge tts mp3 decode: %w", err)
	}
	return Result{PCM: pcm, SampleRate: sr}, nil
}

type openAITTS struct {
	baseURL string
	apiKey  string
	model   string
	voice   string
	format  string
	client  *http.Client
}

func (p *openAITTS) Synthesize(ctx context.Context, text string) (Result, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return Result{}, nil
	}
	body, err := json.Marshal(map[string]any{
		"model":           p.model,
		"input":           text,
		"voice":           p.voice,
		"response_format": p.format,
	})
	if err != nil {
		return Result{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/audio/speech", bytes.NewReader(body))
	if err != nil {
		return Result{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return Result{}, fmt.Errorf("tts request: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return Result{}, err
	}
	if resp.StatusCode/100 != 2 {
		return Result{}, fmt.Errorf("tts http %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	// response_format=pcm: raw s16le mono 24 kHz (OpenAI-compatible default).
	return Result{PCM: audio.BytesToInt16(raw), SampleRate: 24000}, nil
}
