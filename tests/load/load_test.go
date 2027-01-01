package load

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/merlex/xiaozhi-esp32-server/internal/app"
	"github.com/merlex/xiaozhi-esp32-server/internal/audio"
)

// TestLoad runs the Q9 benchmark against the Go server with deterministic fake providers.
// It is skipped unless XIAOZHI_LOAD_TEST=1 because a full run takes ~30-60 seconds.
func TestLoad(t *testing.T) {
	if os.Getenv("XIAOZHI_LOAD_TEST") != "1" {
		t.Skip("set XIAOZHI_LOAD_TEST=1 to run the load/benchmark test")
	}

	provSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hi.\"}}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		case "/v1/audio/speech":
			pcm := make([]int16, 2880) // 2 frames @24k -> 2 frames @16k
			for i := range pcm {
				pcm[i] = int16(8000 * math.Sin(2*math.Pi*440*float64(i)/24000))
			}
			_, _ = w.Write(audio.Int16ToBytes(pcm))
		case "/v1/audio/transcriptions":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"text":"hello load"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer provSrv.Close()

	dir := t.TempDir()
	httpPort, wsPort := freePort(t), freePort(t)
	cfg := fmt.Sprintf(`
server:
  http_listen: "127.0.0.1:%d"
  ws_listen: "127.0.0.1:%d"
  public_ws_url: "ws://127.0.0.1:%d/xiaozhi/v1/"
admin:
  enabled: true
  token: "loadtoken"
  settings_file: %q
observability:
  enabled: true
  dir: %q
chat:
  system_prompt: "load test"
  idle_timeout: "120s"
  history_dir: %q
  registry_file: %q
asr:
  provider: openai_http
  openai_http:
    base_url: "%s/v1"
    api_key: "k"
    model: "m"
llm:
  provider: openai
  openai:
    base_url: "%s/v1"
    api_key: "k"
    model: "m"
tts:
  provider: openai
  openai:
    base_url: "%s/v1"
    api_key: "k"
    model: "m"
    voice: "v"
    response_format: "pcm"
log:
  level: "error"
`, httpPort, wsPort, wsPort, filepath.Join(dir, "admin", "settings.yaml"), filepath.Join(dir, "obs"), filepath.Join(dir, "devices"), filepath.Join(dir, "devices", "registry.json"),
		provSrv.URL, provSrv.URL, provSrv.URL)
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	a, err := app.New(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- a.Run(ctx) }()
	defer func() {
		cancel()
		select {
		case <-runDone:
		case <-time.After(5 * time.Second):
		}
	}()
	waitReady(t, a)
	adminURL := "http://" + a.HTTPAddr()

	status := func() map[string]any {
		req, _ := http.NewRequest(http.MethodGet, adminURL+"/admin/api/status", nil)
		req.Header.Set("Authorization", "Bearer loadtoken")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("status: %v", err)
		}
		defer resp.Body.Close()
		var m map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&m)
		return m
	}

	idle := status()
	fmt.Printf("LOAD idle rss_bytes=%v goroutines=%v\n", idle["rss_bytes"], idle["goroutines"])

	// Precompute one utterance (5 speech frames + 8 silence frames).
	enc, _ := audio.NewOpusEncoder()
	pcm := make([]int16, 960)
	for i := range pcm {
		pcm[i] = int16(12000 * math.Sin(2*math.Pi*440*float64(i)/16000))
	}
	speech, _ := enc.Encode(pcm)
	silence, _ := enc.Encode(make([]int16, 960))
	var frames [][]byte
	for i := 0; i < 5; i++ {
		frames = append(frames, speech)
	}
	for i := 0; i < 8; i++ {
		frames = append(frames, silence)
	}
	_, wsPortStr, _ := net.SplitHostPort(a.WSAddr())
	wsURL := "ws://" + a.WSAddr() + "/xiaozhi/v1/"
	_ = wsPortStr

	const turnsPerRun = 30
	configs := []int{1, 5}
	runs := 1 + 3 // warmup + 3 measured
	for _, sessions := range configs {
		for run := 0; run < runs; run++ {
			stats := runLoad(t, wsURL, sessions, turnsPerRun, frames)
			st := status()
			label := "measure"
			if run == 0 {
				label = "warmup"
			}
			fmt.Printf("LOAD sessions=%d run=%d(%s) turns=%d errors=%d turn_p50_ms=%.1f turn_p95_ms=%.1f first_audio_p50_ms=%.1f first_audio_p95_ms=%.1f rss_bytes=%v goroutines=%v active=%v\n",
				sessions, run, label, stats.turns, stats.errors,
				stats.turnP50, stats.turnP95, stats.firstP50, stats.firstP95,
				st["rss_bytes"], st["goroutines"], st["active_sessions"])
			if label == "measure" && stats.errors > 0 {
				t.Fatalf("errors in measured run: %d", stats.errors)
			}
		}
	}
}

type loadStats struct {
	turns, errors                        int
	turnP50, turnP95, firstP50, firstP95 float64
}

func runLoad(t *testing.T, wsURL string, sessions, turns int, frames [][]byte) loadStats {
	t.Helper()
	var mu sync.Mutex
	var turnLat, firstLat []float64
	errors := 0
	var wg sync.WaitGroup
	for s := 0; s < sessions; s++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()
			h := http.Header{}
			h.Set("device-id", fmt.Sprintf("load-dev-%d-%d", sessions, idx))
			h.Set("client-id", fmt.Sprintf("load-cid-%d", idx))
			conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: h})
			if err != nil {
				mu.Lock()
				errors++
				mu.Unlock()
				return
			}
			defer conn.Close(websocket.StatusNormalClosure, "")
			hello, _ := json.Marshal(map[string]any{
				"type": "hello", "version": 1, "transport": "websocket",
				"audio_params": map[string]any{"format": "opus", "sample_rate": 16000, "channels": 1, "frame_duration": 60},
			})
			if err := conn.Write(ctx, websocket.MessageText, hello); err != nil {
				mu.Lock()
				errors++
				mu.Unlock()
				return
			}
			if _, _, err := conn.Read(ctx); err != nil {
				mu.Lock()
				errors++
				mu.Unlock()
				return
			}
			for turn := 0; turn < turns; turn++ {
				start := time.Now()
				for _, f := range frames {
					if err := conn.Write(ctx, websocket.MessageBinary, f); err != nil {
						mu.Lock()
						errors++
						mu.Unlock()
						return
					}
				}
				sentAt := time.Now()
				var firstAudio time.Duration
				done := false
				for !done {
					typ, data, err := conn.Read(ctx)
					if err != nil {
						mu.Lock()
						errors++
						mu.Unlock()
						return
					}
					if typ == websocket.MessageBinary {
						if firstAudio == 0 {
							firstAudio = time.Since(sentAt)
						}
						continue
					}
					var m map[string]any
					_ = json.Unmarshal(data, &m)
					if m["type"] == "tts" && m["state"] == "stop" {
						done = true
					}
					if m["type"] == "error" {
						mu.Lock()
						errors++
						mu.Unlock()
						done = true
					}
				}
				total := time.Since(start)
				mu.Lock()
				if firstAudio > 0 {
					firstLat = append(firstLat, float64(firstAudio.Microseconds())/1000)
				}
				turnLat = append(turnLat, float64(total.Microseconds())/1000)
				mu.Unlock()
			}
		}(s)
	}
	wg.Wait()
	sort.Float64s(turnLat)
	sort.Float64s(firstLat)
	return loadStats{
		turns:    len(turnLat),
		errors:   errors,
		turnP50:  percentile(turnLat, 0.50),
		turnP95:  percentile(turnLat, 0.95),
		firstP50: percentile(firstLat, 0.50),
		firstP95: percentile(firstLat, 0.95),
	}
}

func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return p
}

func waitReady(t *testing.T, a *app.App) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if addr := a.HTTPAddr(); addr != "" {
			if resp, err := http.Get("http://" + addr + "/healthz"); err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode == 200 {
					return
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("server not ready")
}

var _ = strings.TrimSpace
