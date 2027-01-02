// Package observability provides bounded diagnostic event logging and
// hourly UTC aggregate statistics backed by rotated JSONL/JSON files.
package observability

import (
	"time"
)

const (
	MaxBuckets      = 168  // 7 days of hourly buckets
	MaxDevices      = 512  // per bucket
	MaxResidentKeys = 4096 // total (bucket, device) entries in memory
	MaxToolKeys     = 64   // per (bucket, device)
	MaxMessageLen   = 256
	OverflowDevice  = "_overflow"
	OverflowTool    = "_other"
	AllDevicesKey   = "_all"
)

// Event is a single sanitized diagnostic record (no dialogue, audio, args, or secrets).
type Event struct {
	EventID    string    `json:"event_id"`
	TS         time.Time `json:"ts"`
	Level      string    `json:"level"` // info | warn | error
	Kind       string    `json:"kind"`  // session_connect | session_disconnect | turn_start | turn_finish | turn_abort | stage_error | tool_call | vision_explain | radio_start | radio_stop | radio_error | config_change | device_command | wake_word | ota_check | ota_activate
	DeviceID   string    `json:"device_id,omitempty"`
	SessionID  string    `json:"session_id,omitempty"`
	TurnID     uint64    `json:"turn_id,omitempty"`
	Stage      string    `json:"stage,omitempty"` // asr | llm | tts | tool | media | config | transport | ota | other
	DurationMS float64   `json:"duration_ms,omitempty"`
	Outcome    string    `json:"outcome,omitempty"`    // ok | error | aborted | timeout
	ErrorCode  string    `json:"error_code,omitempty"` // short normalized code
	ToolName   string    `json:"tool_name,omitempty"`
	Message    string    `json:"message,omitempty"`
}

// LatencyAgg stores count/sum/max in milliseconds.
type LatencyAgg struct {
	Count int64   `json:"count"`
	SumMS float64 `json:"sum_ms"`
	MaxMS float64 `json:"max_ms"`
}

func (l *LatencyAgg) add(ms float64) {
	if ms < 0 {
		ms = 0
	}
	l.Count++
	l.SumMS += ms
	if ms > l.MaxMS {
		l.MaxMS = ms
	}
}

func (l *LatencyAgg) merge(other LatencyAgg) {
	l.Count += other.Count
	l.SumMS += other.SumMS
	if other.MaxMS > l.MaxMS {
		l.MaxMS = other.MaxMS
	}
}

// LatencyView is the JSON API representation of a latency aggregate.
type LatencyView struct {
	Count int64   `json:"count"`
	AvgMS float64 `json:"avg_ms"`
	MaxMS float64 `json:"max_ms"`
}

func (l LatencyAgg) view() LatencyView {
	avg := 0.0
	if l.Count > 0 {
		avg = l.SumMS / float64(l.Count)
	}
	return LatencyView{Count: l.Count, AvgMS: avg, MaxMS: l.MaxMS}
}

// ToolAgg stores per-tool invocation counters.
type ToolAgg struct {
	Calls  int64 `json:"calls"`
	Errors int64 `json:"errors"`
}

// DeviceBucket holds hourly metrics for one device (or AllDevicesKey).
type DeviceBucket struct {
	Connections  int64                 `json:"connections"`
	TurnsOK      int64                 `json:"turns_ok"`
	TurnsError   int64                 `json:"turns_error"`
	TurnsAborted int64                 `json:"turns_aborted"`
	TurnsTimeout int64                 `json:"turns_timeout"`
	RadioStreams int64                 `json:"radio_streams"`
	RadioErrors  int64                 `json:"radio_errors"`
	RadioMS      int64                 `json:"radio_ms"`
	StageErrors  map[string]int64      `json:"stage_errors,omitempty"`
	Tools        map[string]ToolAgg    `json:"tools,omitempty"`
	Latencies    map[string]LatencyAgg `json:"latencies,omitempty"`
}

func newDeviceBucket() *DeviceBucket {
	return &DeviceBucket{}
}

func (b *DeviceBucket) clone() DeviceBucket {
	cp := *b
	if len(b.StageErrors) > 0 {
		cp.StageErrors = make(map[string]int64, len(b.StageErrors))
		for k, v := range b.StageErrors {
			cp.StageErrors[k] = v
		}
	}
	if len(b.Tools) > 0 {
		cp.Tools = make(map[string]ToolAgg, len(b.Tools))
		for k, v := range b.Tools {
			cp.Tools[k] = v
		}
	}
	if len(b.Latencies) > 0 {
		cp.Latencies = make(map[string]LatencyAgg, len(b.Latencies))
		for k, v := range b.Latencies {
			cp.Latencies[k] = v
		}
	}
	return cp
}

func (b *DeviceBucket) merge(o DeviceBucket) {
	b.Connections += o.Connections
	b.TurnsOK += o.TurnsOK
	b.TurnsError += o.TurnsError
	b.TurnsAborted += o.TurnsAborted
	b.TurnsTimeout += o.TurnsTimeout
	b.RadioStreams += o.RadioStreams
	b.RadioErrors += o.RadioErrors
	b.RadioMS += o.RadioMS
	if len(o.StageErrors) > 0 {
		if b.StageErrors == nil {
			b.StageErrors = make(map[string]int64, len(o.StageErrors))
		}
		for k, v := range o.StageErrors {
			b.StageErrors[k] += v
		}
	}
	if len(o.Tools) > 0 {
		if b.Tools == nil {
			b.Tools = make(map[string]ToolAgg, len(o.Tools))
		}
		for k, v := range o.Tools {
			cur := b.Tools[k]
			cur.Calls += v.Calls
			cur.Errors += v.Errors
			if len(b.Tools) >= MaxToolKeys {
				if _, exists := b.Tools[k]; !exists {
					ov := b.Tools[OverflowTool]
					ov.Calls += v.Calls
					ov.Errors += v.Errors
					b.Tools[OverflowTool] = ov
					continue
				}
			}
			b.Tools[k] = cur
		}
	}
	if len(o.Latencies) > 0 {
		if b.Latencies == nil {
			b.Latencies = make(map[string]LatencyAgg, len(o.Latencies))
		}
		for k, v := range o.Latencies {
			cur := b.Latencies[k]
			cur.merge(v)
			b.Latencies[k] = cur
		}
	}
}

// EventFilter specifies query parameters for GET /admin/api/events.
type EventFilter struct {
	From      time.Time
	To        time.Time
	DeviceID  string
	SessionID string
	Level     string
	Kind      string
	Limit     int
	Cursor    string
}

// EventPage is the response payload for GET /admin/api/events.
type EventPage struct {
	Items             []Event `json:"items"`
	NextCursor        string  `json:"next_cursor,omitempty"`
	DroppedEvents     uint64  `json:"dropped_events"`
	DroppedAggregates uint64  `json:"dropped_aggregates"`
	Incomplete        bool    `json:"incomplete"`
	AvailableFrom     string  `json:"available_from,omitempty"`
	AvailableTo       string  `json:"available_to,omitempty"`
}

// StatsFilter specifies query parameters for GET /admin/api/statistics.
type StatsFilter struct {
	From     time.Time
	To       time.Time
	DeviceID string // empty = all devices
}

// StatsBucketView is one hourly UTC entry in the statistics response.
type StatsBucketView struct {
	BucketStart  string                 `json:"bucket_start"`
	Partial      bool                   `json:"partial,omitempty"`
	Connections  int64                  `json:"connections"`
	TurnsOK      int64                  `json:"turns_ok"`
	TurnsError   int64                  `json:"turns_error"`
	TurnsAborted int64                  `json:"turns_aborted"`
	TurnsTimeout int64                  `json:"turns_timeout"`
	RadioStreams int64                  `json:"radio_streams"`
	RadioErrors  int64                  `json:"radio_errors"`
	RadioMS      int64                  `json:"radio_ms"`
	StageErrors  map[string]int64       `json:"stage_errors,omitempty"`
	Tools        map[string]ToolAgg     `json:"tools,omitempty"`
	Latencies    map[string]LatencyView `json:"latencies,omitempty"`
}

// StatsResponse is the response payload for GET /admin/api/statistics.
type StatsResponse struct {
	RequestedFrom        string            `json:"requested_from"`
	RequestedTo          string            `json:"requested_to"`
	EffectiveFrom        string            `json:"effective_from"`
	EffectiveTo          string            `json:"effective_to"`
	Bucket               string            `json:"bucket"`
	DeviceID             string            `json:"device_id,omitempty"`
	PartialCurrentBucket bool              `json:"partial_current_bucket"`
	Incomplete           bool              `json:"incomplete"`
	DroppedEvents        uint64            `json:"dropped_events"`
	DroppedAggregates    uint64            `json:"dropped_aggregates"`
	AvailableFrom        string            `json:"available_from,omitempty"`
	AvailableTo          string            `json:"available_to,omitempty"`
	Units                map[string]string `json:"units"`
	Summary              StatsBucketView   `json:"summary"`
	Buckets              []StatsBucketView `json:"buckets"`
}

func normalizeStage(s string) string {
	switch s {
	case "asr", "llm", "tts", "tool", "vision", "media", "config", "transport", "ota", "first_audio", "turn_total", "tool_call", "media_stream":
		return s
	default:
		if s == "" {
			return ""
		}
		return "other"
	}
}

func normalizeOutcome(s string) string {
	switch s {
	case "ok", "error", "aborted", "timeout":
		return s
	default:
		if s == "" {
			return ""
		}
		return "error"
	}
}

func normalizeLevel(s string) string {
	switch s {
	case "debug", "info", "warn", "error":
		return s
	default:
		return "info"
	}
}

func clampString(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}
