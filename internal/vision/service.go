package vision

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/netguard"
	"github.com/merlex/xiaozhi-esp32-server/internal/observability"
)

var (
	ErrDisabled        = errors.New("vision is disabled")
	ErrBusy            = errors.New("too many concurrent vision requests")
	ErrUpstream        = errors.New("vision provider failed")
	ErrUpstreamTimeout = errors.New("vision provider timed out")
)

// Service implements the local OpenAI-compatible Vision/Explain endpoint and
// issues device credentials for both local and external Vision modes.
type Service struct {
	cfg              config.VisionConfig
	serverPublicURL  string
	httpListen       string
	mqttExternalHost string
	tokens           *TokenManager
	client           *http.Client
	sem              chan struct{}
	logger           *slog.Logger
	obs              *observability.Collector
	httpAddr         func() string
}

// NewService builds a Vision service snapshot.
func NewService(cfg *config.Config, tokens *TokenManager, logger *slog.Logger, obs *observability.Collector, httpAddr func() string) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	vc := cfg.Vision
	maxConc := vc.MaxConcurrency
	if maxConc < 1 {
		maxConc = 4
	}
	timeout := vc.Timeout.D()
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	policy := netguard.Policy{
		AllowPrivate:                 vc.AllowPrivateEndpoints,
		AllowedPrivateHosts:          append([]string(nil), vc.AllowedPrivateHosts...),
		DialTimeout:                  timeout,
		ClientTimeout:                timeout,
		MaxRedirects:                 3,
		DisallowCrossOriginRedirects: true,
	}
	return &Service{
		cfg:              vc,
		serverPublicURL:  cfg.Server.PublicHTTPURL,
		httpListen:       cfg.Server.HTTPListen,
		mqttExternalHost: cfg.MQTTUDP.MQTTExternalHost,
		tokens:           tokens,
		client:           netguard.NewClient(policy),
		sem:              make(chan struct{}, maxConc),
		logger:           logger,
		obs:              obs,
		httpAddr:         httpAddr,
	}
}

// Enabled reports whether Vision is configured.
func (s *Service) Enabled() bool {
	return s != nil && s.cfg.Enabled
}

// LocalEnabled reports whether the local POST /xiaozhi/vision/explain route is active.
func (s *Service) LocalEnabled() bool {
	return s != nil && s.cfg.Enabled && s.cfg.Provider == "openai"
}

// Provider returns the normalized vision provider mode.
func (s *Service) Provider() string {
	if s == nil {
		return ""
	}
	return s.cfg.Provider
}

// MaxImageBytes returns the configured image size limit.
func (s *Service) MaxImageBytes() int64 {
	if s == nil || s.cfg.MaxImageBytes <= 0 {
		return 4 * 1024 * 1024
	}
	return s.cfg.MaxImageBytes
}

// Timeout returns the configured upstream Vision timeout.
func (s *Service) Timeout() time.Duration {
	if s == nil || s.cfg.Timeout.D() <= 0 {
		return 30 * time.Second
	}
	return s.cfg.Timeout.D()
}

// TryAcquire reserves one Vision concurrency slot without blocking.
func (s *Service) TryAcquire() bool {
	if s == nil {
		return false
	}
	select {
	case s.sem <- struct{}{}:
		return true
	default:
		return false
	}
}

// Release frees one Vision concurrency slot.
func (s *Service) Release() {
	if s == nil {
		return
	}
	select {
	case <-s.sem:
	default:
	}
}

func hostPort(addr string) (string, string) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return "", ""
	}
	host, port, err := net.SplitHostPort(addr)
	if err == nil {
		return host, port
	}
	return addr, ""
}

func stripIPv6Brackets(host string) string {
	if len(host) >= 2 && host[0] == '[' && host[len(host)-1] == ']' {
		return host[1 : len(host)-1]
	}
	return host
}

func validHostChars(host string) bool {
	if host == "" {
		return false
	}
	for _, r := range host {
		if r <= 0x20 || r == 0x7f {
			return false
		}
	}
	return !strings.ContainsAny(host, " \t\r\n/@?#\\")
}

// ValidRequestHost validates an HTTP Host header value (host or host:port, including bracketed IPv6).
func ValidRequestHost(raw string) (string, bool) {
	if raw == "" {
		return "", false
	}
	for _, r := range raw {
		if r <= 0x20 || r == 0x7f {
			return "", false
		}
	}
	host := strings.TrimSpace(raw)
	if host == "" || !validHostChars(host) {
		return "", false
	}
	u, err := url.Parse("http://" + host)
	if err != nil || u.User != nil || u.Host != host || u.Hostname() == "" {
		return "", false
	}
	return host, true
}

func validConfiguredHost(raw string) string {
	host := stripIPv6Brackets(strings.TrimSpace(raw))
	if !validHostChars(host) {
		return ""
	}
	return host
}

// BaseURL resolves the HTTP origin reachable by a device for local Vision/devmedia URLs.
func (s *Service) BaseURL(reqHost, transport string) string {
	if s == nil {
		return ""
	}
	if v := strings.TrimSpace(s.cfg.PublicURL); v != "" {
		return strings.TrimRight(v, "/")
	}
	if v := strings.TrimSpace(s.serverPublicURL); v != "" {
		return strings.TrimRight(v, "/")
	}
	port := ""
	if s.httpAddr != nil {
		_, port = hostPort(s.httpAddr())
	}
	if port == "" {
		_, port = hostPort(s.httpListen)
	}
	if port == "" || port == "0" {
		return ""
	}
	host := ""
	if transport == "mqtt" {
		host = validConfiguredHost(s.mqttExternalHost)
	}
	if host == "" {
		if rh, ok := ValidRequestHost(reqHost); ok {
			if h, p, err := net.SplitHostPort(rh); err == nil {
				host = stripIPv6Brackets(h)
				if port == "" {
					port = p
				}
			} else {
				host = stripIPv6Brackets(rh)
			}
		}
	}
	if host == "" {
		host = "127.0.0.1"
	}
	if ip := net.ParseIP(host); (ip != nil && (ip.IsLoopback() || ip.IsUnspecified())) || strings.EqualFold(host, "localhost") {
		s.logger.Warn("device-facing URL uses loopback/unspecified host; set server.public_http_url or vision.public_url",
			"host", host, "port", port)
	}
	return "http://" + net.JoinHostPort(host, port)
}

// Credentials returns URL/token credentials the device should use for Vision.
func (s *Service) Credentials(deviceID, reqHost, transport string, ttl time.Duration) (string, string, time.Time, error) {
	if s == nil || !s.cfg.Enabled {
		return "", "", time.Time{}, ErrDisabled
	}
	if s.cfg.Provider == "external" {
		u := strings.TrimSpace(s.cfg.ExternalURL)
		if u == "" {
			return "", "", time.Time{}, ErrDisabled
		}
		return u, s.cfg.ExternalToken, time.Time{}, nil
	}
	base := s.BaseURL(reqHost, transport)
	if base == "" {
		return "", "", time.Time{}, errors.New("vision public URL is not resolvable")
	}
	token, exp, err := s.tokens.Issue(deviceID, ttl)
	if err != nil {
		return "", "", time.Time{}, err
	}
	return base + "/xiaozhi/vision/explain", token, exp, nil
}

// DetectLocalImageContentType validates supported Vision upload formats.
func DetectLocalImageContentType(data []byte) (string, bool) {
	switch {
	case len(data) >= 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF:
		return "image/jpeg", true
	case len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}):
		return "image/png", true
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return "image/webp", true
	default:
		return "", false
	}
}

// VerifyToken validates a device-bound HMAC Vision token.
func (s *Service) VerifyToken(deviceID, token string) bool {
	if s == nil || s.tokens == nil {
		return false
	}
	return s.tokens.Verify(deviceID, token)
}

// Explain calls the configured multimodal OpenAI-compatible VLM.
// The caller must hold a concurrency slot via TryAcquire/Release.
func (s *Service) Explain(ctx context.Context, deviceID, question string, image []byte, contentType string) (string, error) {
	if s == nil || !s.LocalEnabled() {
		return "", ErrDisabled
	}
	cfgc := s.cfg.OpenAI
	model := strings.TrimSpace(cfgc.Model)
	baseURL := strings.TrimRight(strings.TrimSpace(cfgc.BaseURL), "/")
	if model == "" || baseURL == "" {
		return "", fmt.Errorf("%w: vision.openai is not configured", ErrUpstream)
	}
	q := strings.TrimSpace(question)
	if q == "" {
		q = "Describe the image."
	}
	dataURI := "data:" + contentType + ";base64," + base64.StdEncoding.EncodeToString(image)
	messages := make([]map[string]any, 0, 2)
	if sp := strings.TrimSpace(s.cfg.SystemPrompt); sp != "" {
		messages = append(messages, map[string]any{"role": "system", "content": sp})
	}
	messages = append(messages, map[string]any{
		"role": "user",
		"content": []map[string]any{
			{"type": "text", "text": q},
			{"type": "image_url", "image_url": map[string]any{"url": dataURI}},
		},
	})
	body := map[string]any{
		"model":    model,
		"messages": messages,
	}
	if cfgc.MaxTokens > 0 {
		body["max_tokens"] = cfgc.MaxTokens
	}
	if cfgc.Temperature > 0 {
		body["temperature"] = cfgc.Temperature
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return "", fmt.Errorf("%w: encode request", ErrUpstream)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/chat/completions", bytes.NewReader(raw))
	if err != nil {
		return "", fmt.Errorf("%w: build request", ErrUpstream)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if cfgc.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfgc.APIKey)
	}
	for k, v := range cfgc.ExtraHeaders {
		req.Header.Set(k, v)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		if isTimeoutErr(err) || ctx.Err() == context.DeadlineExceeded {
			return "", ErrUpstreamTimeout
		}
		return "", fmt.Errorf("%w: request failed", ErrUpstream)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("%w: http %d", ErrUpstream, resp.StatusCode)
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	dec := json.NewDecoder(io.LimitReader(resp.Body, 2*1024*1024))
	if err := dec.Decode(&out); err != nil {
		return "", fmt.Errorf("%w: decode response", ErrUpstream)
	}
	if len(out.Choices) == 0 {
		return "", fmt.Errorf("%w: empty choices", ErrUpstream)
	}
	text := extractMessageText(out.Choices[0].Message.Content)
	if strings.TrimSpace(text) == "" {
		return "", fmt.Errorf("%w: empty answer", ErrUpstream)
	}
	return text, nil
}

func isTimeoutErr(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func extractMessageText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err == nil {
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			if p.Text != "" {
				out = append(out, p.Text)
			}
		}
		return strings.Join(out, "\n")
	}
	return ""
}

// NewNonce returns a random hex nonce (kept for tests).
func NewNonce() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
