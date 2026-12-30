package tts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/difyz9/edge-tts-go/pkg/communicate"

	"github.com/merlex/xiaozhi-esp32-server/internal/audio"
	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/metrics"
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

// Option configures optional dependencies of the TTS provider chain.
type Option func(*options)

type options struct {
	metrics *metrics.Metrics
}

// WithMetrics attaches process metrics (Edge semaphore wait, fallback usage).
func WithMetrics(m *metrics.Metrics) Option {
	return func(o *options) { o.metrics = m }
}

// New builds the TTS provider selected by config. If tts.fallback_provider is
// set, the primary provider is wrapped with a fallback tried on failure.
func New(cfg config.TTSConfig, opts ...Option) (Synthesizer, error) {
	var o options
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	primary, err := buildProvider(cfg, cfg.Provider, o.metrics)
	if err != nil {
		return nil, err
	}
	fb := strings.ToLower(strings.TrimSpace(cfg.FallbackProvider))
	if fb == "" || fb == cfg.Provider {
		return primary, nil
	}
	secondary, err := buildProvider(cfg, fb, o.metrics)
	if err != nil {
		return nil, fmt.Errorf("fallback tts (%s): %w", fb, err)
	}
	return &fallbackTTS{primary: primary, fallback: secondary, metrics: o.metrics}, nil
}

func buildProvider(cfg config.TTSConfig, provider string, m *metrics.Metrics) (Synthesizer, error) {
	switch provider {
	case "edge":
		e := cfg.Edge
		maxConc := e.MaxConcurrency
		if maxConc < 1 {
			maxConc = 1
		}
		maxRetries := e.MaxRetries
		if maxRetries < 0 {
			maxRetries = 0
		}
		backoff := e.RetryBackoff.D()
		if backoff < 0 {
			backoff = 0
		}
		return &edgeTTS{
			voice:          e.Voice,
			rate:           e.Rate,
			volume:         e.Volume,
			pitch:          e.Pitch,
			connectTimeout: e.ConnectTimeout,
			receiveTimeout: e.ReceiveTimeout,
			sem:            make(chan struct{}, maxConc),
			maxRetries:     maxRetries,
			retryBackoff:   backoff,
			metrics:        m,
		}, nil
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
		return nil, fmt.Errorf("unsupported tts provider %q", provider)
	}
}

// fallbackTTS tries the primary provider and falls back to the secondary one
// when the primary fails (after its own retries) for a non-cancelled request.
type fallbackTTS struct {
	primary  Synthesizer
	fallback Synthesizer
	metrics  *metrics.Metrics
}

func (p *fallbackTTS) Synthesize(ctx context.Context, text string) (Result, error) {
	if strings.TrimSpace(text) == "" {
		return Result{}, nil
	}
	res, err := p.primary.Synthesize(ctx, text)
	if err == nil && len(res.PCM) > 0 {
		return res, nil
	}
	if ctx.Err() != nil {
		return Result{}, ctx.Err()
	}
	primaryErr := err
	if primaryErr == nil {
		primaryErr = errors.New("tts: empty audio from primary provider")
	}
	start := time.Now()
	fbRes, fbErr := p.fallback.Synthesize(ctx, text)
	if p.metrics != nil {
		p.metrics.Observe("tts_fallback", time.Since(start))
	}
	if fbErr == nil && len(fbRes.PCM) > 0 {
		return fbRes, nil
	}
	if fbErr == nil {
		fbErr = errors.New("tts: empty audio from fallback provider")
	}
	return Result{}, fmt.Errorf("primary tts failed: %w; fallback tts failed: %v", primaryErr, fbErr)
}

type edgeTTS struct {
	voice          string
	rate           string
	volume         string
	pitch          string
	connectTimeout int
	receiveTimeout int

	sem          chan struct{} // process-wide concurrency limit for Edge websocket connections
	maxRetries   int
	retryBackoff time.Duration
	metrics      *metrics.Metrics
	streamFn     func(ctx context.Context, text string) (Result, error) // test hook; nil uses the real Edge client
}

// Synthesize converts a sentence to PCM, retrying transient Edge failures with
// exponential backoff. Each attempt acquires a semaphore slot only for the
// duration of one Edge websocket synthesis and releases it immediately after.
func (p *edgeTTS) Synthesize(ctx context.Context, text string) (Result, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return Result{}, nil
	}
	attempts := p.maxRetries + 1
	if attempts < 1 {
		attempts = 1
	}
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 && p.retryBackoff > 0 {
			delay := p.retryBackoff * time.Duration(1<<(attempt-1))
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return Result{}, ctx.Err()
			case <-timer.C:
			}
		}
		res, err := p.synthesizeOnce(ctx, text)
		if err == nil {
			return res, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		if !isRetryableEdgeError(err) {
			return Result{}, err
		}
	}
	return Result{}, lastErr
}

// synthesizeOnce acquires a semaphore slot and performs a single Edge synthesis.
func (p *edgeTTS) synthesizeOnce(ctx context.Context, text string) (Result, error) {
	if p.sem != nil {
		waitStart := time.Now()
		select {
		case p.sem <- struct{}{}:
			if p.metrics != nil {
				p.metrics.Observe("edge_tts_semaphore_wait", time.Since(waitStart))
			}
			defer func() { <-p.sem }()
		case <-ctx.Done():
			return Result{}, ctx.Err()
		}
	}
	if p.streamFn != nil {
		return p.streamFn(ctx, text)
	}
	return p.streamEdge(ctx, text)
}

func (p *edgeTTS) streamEdge(ctx context.Context, text string) (Result, error) {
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

// isRetryableEdgeError reports whether an Edge TTS error is likely transient
// (handshake rejection/rate limit, empty audio, timeout, connection reset).
func isRetryableEdgeError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, s := range []string{
		"bad handshake",
		"no audio received",
		"skew adjustment",
		"timeout",
		"temporary",
		"connection reset",
		"broken pipe",
		"unexpected eof",
		"eof",
		"too many requests",
		"service unavailable",
		"bad gateway",
		"429",
		"503",
	} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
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
