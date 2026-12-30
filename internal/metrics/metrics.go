package metrics

import (
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type stageStat struct {
	Count int64
	SumNS int64
	MaxNS int64
}

// Metrics holds process-wide counters and per-stage timings.
type Metrics struct {
	Start             time.Time
	ActiveSessions    atomic.Int64
	TotalSessions     atomic.Uint64
	Turns             atomic.Uint64
	DroppedFrames     atomic.Uint64
	Errors            atomic.Uint64
	ToolCalls         atomic.Uint64
	ToolErrors        atomic.Uint64
	ToolRounds        atomic.Uint64
	MediaStreams      atomic.Uint64
	LLMBudgetExceeded atomic.Uint64

	mu     sync.Mutex
	stages map[string]*stageStat
}

func New() *Metrics {
	return &Metrics{Start: time.Now(), stages: map[string]*stageStat{}}
}

// Observe records a stage duration.
func (m *Metrics) Observe(stage string, d time.Duration) {
	if d < 0 {
		d = 0
	}
	m.mu.Lock()
	st, ok := m.stages[stage]
	if !ok {
		st = &stageStat{}
		m.stages[stage] = st
	}
	st.Count++
	st.SumNS += int64(d)
	if int64(d) > st.MaxNS {
		st.MaxNS = int64(d)
	}
	m.mu.Unlock()
}

// Snapshot returns a JSON-serialisable status map.
func (m *Metrics) Snapshot() map[string]any {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	m.mu.Lock()
	stages := make(map[string]any, len(m.stages))
	for k, v := range m.stages {
		avg := int64(0)
		if v.Count > 0 {
			avg = v.SumNS / v.Count
		}
		stages[k] = map[string]any{
			"count":  v.Count,
			"avg_ms": float64(avg) / 1e6,
			"max_ms": float64(v.MaxNS) / 1e6,
		}
	}
	m.mu.Unlock()
	return map[string]any{
		"uptime_sec":          time.Since(m.Start).Seconds(),
		"goroutines":          runtime.NumGoroutine(),
		"rss_bytes":           rssBytes(),
		"heap_alloc":          ms.HeapAlloc,
		"heap_sys":            ms.HeapSys,
		"active_sessions":     m.ActiveSessions.Load(),
		"total_sessions":      m.TotalSessions.Load(),
		"turns":               m.Turns.Load(),
		"dropped_frames":      m.DroppedFrames.Load(),
		"errors":              m.Errors.Load(),
		"tool_calls":          m.ToolCalls.Load(),
		"tool_errors":         m.ToolErrors.Load(),
		"tool_rounds":         m.ToolRounds.Load(),
		"media_streams":       m.MediaStreams.Load(),
		"llm_budget_exceeded": m.LLMBudgetExceeded.Load(),
		"stages":              stages,
	}
}

func rssBytes() uint64 {
	// Linux: /proc/self/statm (pages). On other platforms fall back to MemStats.
	if b, err := os.ReadFile("/proc/self/statm"); err == nil {
		fields := strings.Fields(string(b))
		if len(fields) >= 2 {
			if pages, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
				return pages * uint64(os.Getpagesize())
			}
		}
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.Sys
}
