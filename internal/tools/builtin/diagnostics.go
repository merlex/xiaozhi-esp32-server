package builtin

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/media"
	"github.com/merlex/xiaozhi-esp32-server/internal/netguard"
)

// NewsDiagnostic is the structured result of probing an RSS/Atom feed.
type NewsDiagnostic struct {
	OK           bool     `json:"ok"`
	LatencyMS    float64  `json:"latency_ms"`
	FeedTitle    string   `json:"feed_title,omitempty"`
	ItemCount    int      `json:"item_count"`
	SampleTitles []string `json:"sample_titles,omitempty"`
	Error        string   `json:"error,omitempty"`
}

// RadioDiagnostic is the structured result of preflighting an MP3 stream URL.
// It never initiates playback on any connected device.
type RadioDiagnostic struct {
	OK          bool    `json:"ok"`
	LatencyMS   float64 `json:"latency_ms"`
	ContentType string  `json:"content_type,omitempty"`
	Error       string  `json:"error,omitempty"`
}

// WeatherDiagnostic is the structured result of testing Open-Meteo city resolution & forecast.
type WeatherDiagnostic struct {
	OK            bool    `json:"ok"`
	LatencyMS     float64 `json:"latency_ms"`
	ResolvedPlace string  `json:"resolved_place,omitempty"`
	Summary       string  `json:"summary,omitempty"`
	Error         string  `json:"error,omitempty"`
}

// SearchDiagnostic is the structured result of testing Tavily/Yandex search.
type SearchDiagnostic struct {
	OK          bool    `json:"ok"`
	LatencyMS   float64 `json:"latency_ms"`
	Provider    string  `json:"provider,omitempty"`
	ResultCount int     `json:"result_count"`
	Error       string  `json:"error,omitempty"`
}

func msSince(start time.Time) float64 {
	return float64(time.Since(start).Microseconds()) / 1000
}

func sanitizeDiagErr(err error, secrets ...string) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	for _, s := range secrets {
		if len(s) >= 4 {
			msg = strings.ReplaceAll(msg, s, "***")
		}
	}
	if len(msg) > 256 {
		msg = msg[:256]
	}
	return msg
}

func validateDiagURL(raw string) (string, error) {
	u, err := netguard.ParseURL(raw)
	if err != nil {
		return "", err
	}
	return u.String(), nil
}

// DiagnoseNewsFeed fetches and parses a candidate RSS/Atom URL using the public-only netguard policy.
func DiagnoseNewsFeed(ctx context.Context, rawURL string, client *http.Client) NewsDiagnostic {
	start := time.Now()
	target, err := validateDiagURL(rawURL)
	if err != nil {
		return NewsDiagnostic{OK: false, LatencyMS: msSince(start), Error: err.Error()}
	}
	if client == nil {
		client = netguard.NewClient(netguard.Policy{AllowPrivate: false, DialTimeout: 8 * time.Second, ClientTimeout: 8 * time.Second, MaxRedirects: 3})
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return NewsDiagnostic{OK: false, LatencyMS: msSince(start), Error: sanitizeDiagErr(err)}
	}
	req.Header.Set("User-Agent", "xiaozhi-go/0.1")
	resp, err := client.Do(req)
	if err != nil {
		return NewsDiagnostic{OK: false, LatencyMS: msSince(start), Error: sanitizeDiagErr(err)}
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return NewsDiagnostic{OK: false, LatencyMS: msSince(start), Error: fmt.Sprintf("http %d", resp.StatusCode)}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return NewsDiagnostic{OK: false, LatencyMS: msSince(start), Error: sanitizeDiagErr(err)}
	}
	items, err := parseFeedXML(body)
	if err != nil {
		return NewsDiagnostic{OK: false, LatencyMS: msSince(start), Error: sanitizeDiagErr(err)}
	}
	// Try to extract feed title safely.
	var titleOnly struct {
		Channel struct {
			Title string `xml:"title"`
		} `xml:"channel"`
		Title string `xml:"title"`
	}
	_ = xml.Unmarshal(body, &titleOnly)
	title := strings.TrimSpace(titleOnly.Channel.Title)
	if title == "" {
		title = strings.TrimSpace(titleOnly.Title)
	}
	if len(items) == 0 && title == "" {
		return NewsDiagnostic{OK: false, LatencyMS: msSince(start), Error: "unsupported or empty RSS/Atom feed"}
	}
	samples := make([]string, 0, min(len(items), 3))
	for i := 0; i < len(items) && i < 3; i++ {
		samples = append(samples, items[i].Title)
	}
	return NewsDiagnostic{
		OK:           true,
		LatencyMS:    msSince(start),
		FeedTitle:    title,
		ItemCount:    len(items),
		SampleTitles: samples,
	}
}

// DiagnoseRadioStation runs media.Preflight using the exact same allowPrivate policy as playback.
func DiagnoseRadioStation(ctx context.Context, rawURL string, timeout time.Duration, allowPrivate bool) RadioDiagnostic {
	start := time.Now()
	target, err := validateDiagURL(rawURL)
	if err != nil {
		return RadioDiagnostic{OK: false, LatencyMS: msSince(start), Error: err.Error()}
	}
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	if err := media.Preflight(ctx, target, timeout, allowPrivate); err != nil {
		return RadioDiagnostic{OK: false, LatencyMS: msSince(start), Error: sanitizeDiagErr(err)}
	}
	return RadioDiagnostic{
		OK:          true,
		LatencyMS:   msSince(start),
		ContentType: "audio/mpeg",
	}
}

// DiagnoseWeather resolves city and fetches current weather through Open-Meteo using public-only policy.
func DiagnoseWeather(ctx context.Context, cfg *config.Config, city string, opts ...Option) WeatherDiagnostic {
	start := time.Now()
	tmp := config.Default()
	if cfg != nil {
		*tmp = *cfg
	}
	c := strings.TrimSpace(city)
	if c == "" {
		c = strings.TrimSpace(tmp.Tools.Weather.DefaultCity)
	}
	if c == "" {
		return WeatherDiagnostic{OK: false, LatencyMS: msSince(start), Error: "city is required"}
	}
	p := NewProvider(tmp, opts...)
	args, _ := json.Marshal(map[string]string{"city": c})
	res, err := p.callWeather(ctx, args)
	if err != nil || res.IsError {
		msg := res.Content
		if err != nil {
			msg = sanitizeDiagErr(err)
		}
		return WeatherDiagnostic{OK: false, LatencyMS: msSince(start), Error: msg}
	}
	place := c
	if idx := strings.Index(res.Content, ":"); idx > 0 {
		place = strings.TrimSpace(res.Content[:idx])
	}
	return WeatherDiagnostic{
		OK:            true,
		LatencyMS:     msSince(start),
		ResolvedPlace: place,
		Summary:       res.Content,
	}
}

// DiagnoseSearch runs a bounded search probe using the same searchClient netguard policy
// as builtin__search. Secrets are never returned or leaked in error messages.
func DiagnoseSearch(ctx context.Context, cfg config.SearchToolConfig, query string, opts ...Option) SearchDiagnostic {
	start := time.Now()
	prov := strings.ToLower(strings.TrimSpace(cfg.Provider))
	if prov == "" {
		return SearchDiagnostic{OK: false, LatencyMS: msSince(start), Error: "search provider is disabled"}
	}
	if prov != "tavily" && prov != "yandex" {
		return SearchDiagnostic{OK: false, LatencyMS: msSince(start), Provider: prov, Error: "unsupported search provider"}
	}
	if strings.TrimSpace(cfg.APIKey) == "" {
		return SearchDiagnostic{OK: false, LatencyMS: msSince(start), Provider: prov, Error: "api_key is required"}
	}
	if prov == "yandex" && strings.TrimSpace(cfg.FolderID) == "" {
		return SearchDiagnostic{OK: false, LatencyMS: msSince(start), Provider: prov, Error: "folder_id is required for yandex"}
	}
	if bu := strings.TrimSpace(cfg.BaseURL); bu != "" {
		if _, err := validateDiagURL(bu); err != nil {
			return SearchDiagnostic{OK: false, LatencyMS: msSince(start), Provider: prov, Error: err.Error()}
		}
	}
	q := strings.TrimSpace(query)
	if q == "" {
		q = "ping"
	}
	tmp := config.Default()
	tmp.Tools.Search = cfg
	p := NewProvider(tmp, opts...)
	args, _ := json.Marshal(map[string]string{"query": q})
	res, err := p.callSearch(ctx, args)
	if err != nil || res.IsError {
		msg := res.Content
		if err != nil {
			msg = sanitizeDiagErr(err, cfg.APIKey, cfg.FolderID)
		}
		return SearchDiagnostic{OK: false, LatencyMS: msSince(start), Provider: prov, Error: msg}
	}
	count := 0
	if res.Content != "" && res.Content != "ничего не найдено" {
		count = len(strings.Split(strings.TrimSpace(res.Content), "\n"))
	}
	return SearchDiagnostic{
		OK:          true,
		LatencyMS:   msSince(start),
		Provider:    prov,
		ResultCount: count,
	}
}
