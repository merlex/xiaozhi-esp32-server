package observability

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
)

// Collector buffers structured diagnostic events and bounded UTC hourly aggregates
// and flushes them asynchronously to disk without blocking audio or session loops.
type Collector struct {
	enabled       bool
	dir           string
	retentionDays int
	maxBytes      int64
	flushInterval time.Duration
	nowFn         func() time.Time

	eventCh  chan Event
	flushReq chan chan struct{}
	seq      atomic.Uint64

	droppedEvents     atomic.Uint64
	droppedAggregates atomic.Uint64
	diskErrors        atomic.Uint64

	mu           sync.Mutex
	buckets      map[int64]map[string]*DeviceBucket // hourUnix -> deviceID -> delta bucket (unflushed)
	residentKeys int

	// Aggregate readers and flushes share one disk+delta snapshot. Producers only
	// take mu, so recording telemetry never waits for aggregate disk I/O.
	aggregateMu sync.RWMutex

	// flushedCache holds last error message only (never recursive slog).
	lastErrMu sync.Mutex
	lastErr   string

	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	closeOnce sync.Once
	closed    atomic.Bool
}

// New creates and starts a Collector for cfg.
// When cfg.Enabled is false, the Collector acts as a lightweight no-op.
func New(cfg config.ObservabilityConfig) *Collector {
	qsize := cfg.QueueSize
	if qsize < 64 {
		qsize = 2048
	}
	flush := cfg.FlushInterval.D()
	if flush < 100*time.Millisecond {
		flush = 5 * time.Second
	}
	retDays := cfg.RetentionDays
	if retDays < 1 {
		retDays = 7
	}
	maxBytes := cfg.MaxBytes
	if maxBytes < 1024*1024 {
		maxBytes = 100 * 1024 * 1024
	}
	dir := cfg.Dir
	if dir == "" {
		dir = "data/observability"
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := &Collector{
		enabled:       cfg.Enabled,
		dir:           dir,
		retentionDays: retDays,
		maxBytes:      maxBytes,
		flushInterval: flush,
		nowFn:         func() time.Time { return time.Now().UTC() },
		eventCh:       make(chan Event, qsize),
		flushReq:      make(chan chan struct{}, 4),
		buckets:       map[int64]map[string]*DeviceBucket{},
		ctx:           ctx,
		cancel:        cancel,
	}
	if cfg.Enabled {
		c.wg.Add(1)
		go c.run()
	}
	return c
}

// Close flushes pending events and aggregates within ctx and stops background work.
func (c *Collector) Close(ctx context.Context) {
	if c == nil {
		return
	}
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		c.cancel()
		done := make(chan struct{})
		go func() {
			c.wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-ctx.Done():
		}
	})
}

// DroppedEvents returns the cumulative count of dropped diagnostic events.
func (c *Collector) DroppedEvents() uint64 {
	if c == nil {
		return 0
	}
	return c.droppedEvents.Load()
}

// DroppedAggregates returns the cumulative count of overflow/dropped aggregate updates.
func (c *Collector) DroppedAggregates() uint64 {
	if c == nil {
		return 0
	}
	return c.droppedAggregates.Load()
}

// DiskErrors returns the cumulative count of disk write failures.
func (c *Collector) DiskErrors() uint64 {
	if c == nil {
		return 0
	}
	return c.diskErrors.Load()
}

// Emit queues a sanitized event without ever blocking the caller.
func (c *Collector) Emit(ev Event) {
	if c == nil || !c.enabled || c.closed.Load() {
		return
	}
	now := c.nowFn()
	if ev.TS.IsZero() {
		ev.TS = now
	} else {
		ev.TS = ev.TS.UTC()
	}
	seq := c.seq.Add(1)
	if ev.EventID == "" {
		ev.EventID = fmt.Sprintf("%d-%d", ev.TS.UnixMilli(), seq)
	}
	ev.Level = normalizeLevel(ev.Level)
	ev.Stage = normalizeStage(ev.Stage)
	ev.Outcome = normalizeOutcome(ev.Outcome)
	ev.DeviceID = clampString(ev.DeviceID, 96)
	ev.SessionID = clampString(ev.SessionID, 64)
	ev.ErrorCode = clampString(ev.ErrorCode, 48)
	ev.ToolName = clampString(ev.ToolName, 64)
	ev.Message = clampString(ev.Message, MaxMessageLen)

	select {
	case c.eventCh <- ev:
	default:
		c.droppedEvents.Add(1)
	}
}

// mutateBucket updates both the device bucket and AllDevicesKey bucket under strict memory caps.
func (c *Collector) mutateBucket(ts time.Time, deviceID string, fn func(*DeviceBucket)) {
	if c == nil || !c.enabled {
		return
	}
	hour := ts.UTC().Truncate(time.Hour).Unix()
	c.mu.Lock()
	defer c.mu.Unlock()

	if deviceID == "" {
		deviceID = AllDevicesKey
	}
	apply := func(dev string) {
		devs, ok := c.buckets[hour]
		if !ok {
			if len(c.buckets) >= MaxBuckets {
				c.evictOldestBucketLocked()
			}
			if len(c.buckets) >= MaxBuckets {
				c.droppedAggregates.Add(1)
				return
			}
			devs = map[string]*DeviceBucket{}
			c.buckets[hour] = devs
		}
		b, ok := devs[dev]
		if !ok {
			if c.residentKeys >= MaxResidentKeys || (dev != AllDevicesKey && len(devs) >= MaxDevices) {
				if dev != AllDevicesKey {
					c.droppedAggregates.Add(1)
					ov, okOv := devs[OverflowDevice]
					if !okOv {
						if c.residentKeys >= MaxResidentKeys {
							return
						}
						ov = newDeviceBucket()
						devs[OverflowDevice] = ov
						c.residentKeys++
					}
					fn(ov)
					return
				}
				c.droppedAggregates.Add(1)
				return
			}
			b = newDeviceBucket()
			devs[dev] = b
			c.residentKeys++
		}
		fn(b)
	}

	apply(AllDevicesKey)
	if deviceID != AllDevicesKey {
		apply(deviceID)
	}
}

func (c *Collector) evictOldestBucketLocked() {
	var oldest int64
	found := false
	for h := range c.buckets {
		if !found || h < oldest {
			oldest = h
			found = true
		}
	}
	if !found {
		return
	}
	removed := len(c.buckets[oldest])
	delete(c.buckets, oldest)
	c.residentKeys -= removed
	if c.residentKeys < 0 {
		c.residentKeys = 0
	}
	c.droppedAggregates.Add(uint64(removed))
}

func addLatency(b *DeviceBucket, stage string, ms float64) {
	if b.Latencies == nil {
		b.Latencies = map[string]LatencyAgg{}
	}
	cur := b.Latencies[stage]
	cur.add(ms)
	b.Latencies[stage] = cur
}

func addStageError(b *DeviceBucket, stage string) {
	st := normalizeStage(stage)
	if st == "" {
		st = "other"
	}
	if b.StageErrors == nil {
		b.StageErrors = map[string]int64{}
	}
	b.StageErrors[st]++
}

// RecordSession records a connection event and aggregate counter.
func (c *Collector) RecordSession(deviceID, sessionID, transport, kind, reason string) {
	if c == nil || !c.enabled {
		return
	}
	now := c.nowFn()
	if kind == "session_connect" {
		c.mutateBucket(now, deviceID, func(b *DeviceBucket) {
			b.Connections++
		})
	}
	msg := transport
	if reason != "" {
		msg = transport + ": " + reason
	}
	c.Emit(Event{
		TS:        now,
		Level:     "info",
		Kind:      kind,
		DeviceID:  deviceID,
		SessionID: sessionID,
		Stage:     "transport",
		Message:   msg,
	})
}

// RecordLatency records a stage latency (in ms) in aggregates.
func (c *Collector) RecordLatency(deviceID, stage string, d time.Duration) {
	if c == nil || !c.enabled {
		return
	}
	st := normalizeStage(stage)
	if st == "" {
		return
	}
	ms := float64(d.Microseconds()) / 1000.0
	c.mutateBucket(c.nowFn(), deviceID, func(b *DeviceBucket) {
		addLatency(b, st, ms)
	})
}

// RecordStageError records a normalized stage error in aggregates and emits a warning event.
func (c *Collector) RecordStageError(deviceID, sessionID string, turnID uint64, stage, errCode, msg string) {
	if c == nil || !c.enabled {
		return
	}
	now := c.nowFn()
	st := normalizeStage(stage)
	c.mutateBucket(now, deviceID, func(b *DeviceBucket) {
		addStageError(b, st)
	})
	c.Emit(Event{
		TS:        now,
		Level:     "warn",
		Kind:      "stage_error",
		DeviceID:  deviceID,
		SessionID: sessionID,
		TurnID:    turnID,
		Stage:     st,
		Outcome:   "error",
		ErrorCode: errCode,
		Message:   msg,
	})
}

// RecordTurnStart records the start of a logical user turn (diagnostic event only;
// aggregate turn outcome counters are incremented once on finish/abort/timeout).
func (c *Collector) RecordTurnStart(deviceID, sessionID string, turnID uint64) {
	if c == nil || !c.enabled {
		return
	}
	c.Emit(Event{
		TS:        c.nowFn(),
		Level:     "info",
		Kind:      "turn_start",
		DeviceID:  deviceID,
		SessionID: sessionID,
		TurnID:    turnID,
		Message:   "turn started",
	})
}

// RecordTurnOutcome records a logical turn outcome (ok | error | aborted | timeout)
// and emits the matching diagnostic event.
func (c *Collector) RecordTurnOutcome(deviceID, sessionID string, turnID uint64, outcome string, totalDur time.Duration, reason string) {
	if c == nil || !c.enabled {
		return
	}
	now := c.nowFn()
	out := normalizeOutcome(outcome)
	ms := float64(totalDur.Microseconds()) / 1000.0
	c.mutateBucket(now, deviceID, func(b *DeviceBucket) {
		switch out {
		case "ok":
			b.TurnsOK++
		case "error":
			b.TurnsError++
		case "aborted":
			b.TurnsAborted++
		case "timeout":
			b.TurnsTimeout++
		}
		if totalDur > 0 {
			addLatency(b, "turn_total", ms)
		}
	})
	kind := "turn_finish"
	level := "info"
	if out == "aborted" || out == "timeout" {
		kind = "turn_abort"
		if out == "timeout" {
			level = "warn"
		}
	} else if out == "error" {
		level = "error"
	}
	c.Emit(Event{
		TS:         now,
		Level:      level,
		Kind:       kind,
		DeviceID:   deviceID,
		SessionID:  sessionID,
		TurnID:     turnID,
		DurationMS: ms,
		Outcome:    out,
		ErrorCode:  reason,
		Message:    "turn " + out,
	})
}

// RecordToolCall records tool invocation stats (never arguments or results).
func (c *Collector) RecordToolCall(deviceID, sessionID string, turnID uint64, toolName string, dur time.Duration, isErr bool) {
	if c == nil || !c.enabled {
		return
	}
	now := c.nowFn()
	ms := float64(dur.Microseconds()) / 1000.0
	tn := clampString(toolName, 64)
	if tn == "" {
		tn = "unknown"
	}
	c.mutateBucket(now, deviceID, func(b *DeviceBucket) {
		if b.Tools == nil {
			b.Tools = map[string]ToolAgg{}
		}
		key := tn
		if _, exists := b.Tools[key]; !exists && len(b.Tools) >= MaxToolKeys {
			key = OverflowTool
		}
		ta := b.Tools[key]
		ta.Calls++
		if isErr {
			ta.Errors++
		}
		b.Tools[key] = ta
		addLatency(b, "tool_call", ms)
		if isErr {
			addStageError(b, "tool")
		}
	})
	outcome := "ok"
	level := "info"
	if isErr {
		outcome = "error"
		level = "warn"
	}
	c.Emit(Event{
		TS:         now,
		Level:      level,
		Kind:       "tool_call",
		DeviceID:   deviceID,
		SessionID:  sessionID,
		TurnID:     turnID,
		Stage:      "tool",
		DurationMS: ms,
		Outcome:    outcome,
		ToolName:   tn,
		Message:    "tool call " + outcome,
	})
}

// RecordVisionExplain records a Vision HTTP endpoint outcome and latency without
// storing images, questions, tokens, or VLM answer text.
func (c *Collector) RecordVisionExplain(deviceID, outcome, errorCode string, imageBytes int, dur time.Duration) {
	if c == nil || !c.enabled {
		return
	}
	now := c.nowFn()
	out := normalizeOutcome(outcome)
	ms := float64(dur.Microseconds()) / 1000.0
	c.mutateBucket(now, deviceID, func(b *DeviceBucket) {
		addLatency(b, "vision", ms)
		if out != "ok" {
			addStageError(b, "vision")
		}
	})
	level := "info"
	kind := "vision_explain"
	if out != "ok" {
		level = "warn"
		kind = "stage_error"
	}
	c.Emit(Event{
		TS:         now,
		Level:      level,
		Kind:       kind,
		DeviceID:   deviceID,
		Stage:      "vision",
		DurationMS: ms,
		Outcome:    out,
		ErrorCode:  errorCode,
		Message:    "vision explain " + out + " image_bytes=" + strconv.Itoa(imageBytes),
	})
}

// RecordDeviceCommand logs an admin push command audit event without storing
// notification text, alert messages, or custom.payload bodies.
func (c *Collector) RecordDeviceCommand(deviceID, cmdType, transport, outcome, errCode string) {
	if c == nil || !c.enabled {
		return
	}
	out := normalizeOutcome(outcome)
	level := "info"
	if out != "ok" {
		level = "warn"
	}
	msg := "device command " + clampString(cmdType, 32)
	if transport != "" {
		msg += " via " + clampString(transport, 16)
	}
	c.Emit(Event{
		TS:        c.nowFn(),
		Level:     level,
		Kind:      "device_command",
		DeviceID:  deviceID,
		Stage:     "transport",
		Outcome:   out,
		ErrorCode: errCode,
		Message:   msg,
	})
}

// RecordWakeWord logs a handled wake-word detection event without storing arbitrary text.
func (c *Collector) RecordWakeWord(deviceID, sessionID, mode, outcome string) {
	if c == nil || !c.enabled {
		return
	}
	out := normalizeOutcome(outcome)
	c.Emit(Event{
		TS:        c.nowFn(),
		Level:     "info",
		Kind:      "wake_word",
		DeviceID:  deviceID,
		SessionID: sessionID,
		Stage:     "transport",
		Outcome:   out,
		Message:   "wake word handled: " + clampString(mode, 16),
	})
}

// RecordOTACheck logs an OTA check without storing activation codes, challenges, or serial numbers.
func (c *Collector) RecordOTACheck(deviceID, outcome, errCode, boardModel, version string) {
	if c == nil || !c.enabled {
		return
	}
	out := normalizeOutcome(outcome)
	level := "info"
	if out != "ok" {
		level = "warn"
	}
	msg := "ota check " + out
	if bm := clampString(boardModel, 64); bm != "" {
		msg += " board=" + bm
	}
	if v := clampString(version, 32); v != "" {
		msg += " version=" + v
	}
	c.Emit(Event{
		TS:        c.nowFn(),
		Level:     level,
		Kind:      "ota_check",
		DeviceID:  deviceID,
		Stage:     "ota",
		Outcome:   out,
		ErrorCode: errCode,
		Message:   msg,
	})
}

// RecordOTAActivate logs a device activation attempt without storing codes, challenges, HMACs, or keys.
func (c *Collector) RecordOTAActivate(deviceID string, actVersion int, outcome, errCode string) {
	if c == nil || !c.enabled {
		return
	}
	out := normalizeOutcome(outcome)
	level := "info"
	if out != "ok" {
		level = "warn"
	}
	msg := "ota activate v" + strconv.Itoa(actVersion) + " " + out
	c.Emit(Event{
		TS:        c.nowFn(),
		Level:     level,
		Kind:      "ota_activate",
		DeviceID:  deviceID,
		Stage:     "ota",
		Outcome:   out,
		ErrorCode: errCode,
		Message:   msg,
	})
}

// RecordOTAAdmin logs an admin OTA action (bind, revoke, upload, target, push-asset) without secrets.
func (c *Collector) RecordOTAAdmin(action, targetID, outcome, errCode string) {
	if c == nil || !c.enabled {
		return
	}
	out := normalizeOutcome(outcome)
	level := "info"
	if out != "ok" {
		level = "warn"
	}
	c.Emit(Event{
		TS:        c.nowFn(),
		Level:     level,
		Kind:      "device_command",
		DeviceID:  targetID,
		Stage:     "ota",
		Outcome:   out,
		ErrorCode: errCode,
		Message:   "ota admin " + clampString(action, 40) + " " + out,
	})
}

// RecordRadio records online radio playback lifecycle and duration.
func (c *Collector) RecordRadio(deviceID, sessionID string, turnID uint64, kind string, dur time.Duration, isErr bool, errCode string) {
	if c == nil || !c.enabled {
		return
	}
	now := c.nowFn()
	ms := float64(dur.Microseconds()) / 1000.0
	c.mutateBucket(now, deviceID, func(b *DeviceBucket) {
		if kind == "radio_start" {
			b.RadioStreams++
		}
		if dur > 0 {
			b.RadioMS += dur.Milliseconds()
			addLatency(b, "media_stream", ms)
		}
		if isErr {
			b.RadioErrors++
			addStageError(b, "media")
		}
	})
	level := "info"
	outcome := "ok"
	if isErr {
		level = "warn"
		outcome = "error"
	}
	c.Emit(Event{
		TS:         now,
		Level:      level,
		Kind:       kind,
		DeviceID:   deviceID,
		SessionID:  sessionID,
		TurnID:     turnID,
		Stage:      "media",
		DurationMS: ms,
		Outcome:    outcome,
		ErrorCode:  errCode,
		Message:    kind,
	})
}

// RecordConfigChange records a settings save or YAML reload (field names only, never secrets).
func (c *Collector) RecordConfigChange(revision, source string, changedFields []string) {
	if c == nil || !c.enabled {
		return
	}
	msg := source + " rev=" + revision
	if len(changedFields) > 0 {
		joined := ""
		for i, f := range changedFields {
			if i > 0 {
				joined += ","
			}
			joined += f
			if len(joined) > 160 {
				joined += "..."
				break
			}
		}
		msg += " fields=" + joined
	}
	c.Emit(Event{
		TS:      c.nowFn(),
		Level:   "info",
		Kind:    "config_change",
		Stage:   "config",
		Outcome: "ok",
		Message: msg,
	})
}

func (c *Collector) run() {
	defer c.wg.Done()
	aggTicker := time.NewTicker(c.flushInterval)
	defer aggTicker.Stop()
	evTicker := time.NewTicker(250 * time.Millisecond)
	defer evTicker.Stop()

	var batch []Event
	const maxBatch = 128

	flushEvents := func() {
		if len(batch) == 0 {
			return
		}
		if err := writeEventsBatch(c.dir, batch); err != nil {
			c.diskErrors.Add(1)
			c.droppedEvents.Add(uint64(len(batch)))
			c.setLastErr(err.Error())
		}
		batch = batch[:0]
	}

	drainAndFlushAll := func() {
		for {
			select {
			case ev := <-c.eventCh:
				batch = append(batch, ev)
				if len(batch) >= maxBatch {
					flushEvents()
				}
			default:
				flushEvents()
				c.flushAggregates()
				_ = pruneRetention(c.dir, c.nowFn(), c.retentionDays, c.maxBytes)
				return
			}
		}
	}

	for {
		select {
		case ev := <-c.eventCh:
			batch = append(batch, ev)
			if len(batch) >= maxBatch {
				flushEvents()
			}
		case done := <-c.flushReq:
			drainAndFlushAll()
			close(done)
		case <-evTicker.C:
			flushEvents()
		case <-aggTicker.C:
			flushEvents()
			c.flushAggregates()
			_ = pruneRetention(c.dir, c.nowFn(), c.retentionDays, c.maxBytes)
		case <-c.ctx.Done():
			drainAndFlushAll()
			return
		}
	}
}

func (c *Collector) setLastErr(msg string) {
	c.lastErrMu.Lock()
	c.lastErr = msg
	c.lastErrMu.Unlock()
}

// FlushNow asks the single background writer goroutine to drain events,
// flush hourly aggregates, and run retention pruning, waiting for completion.
func (c *Collector) FlushNow() {
	if c == nil || !c.enabled || c.closed.Load() {
		return
	}
	done := make(chan struct{})
	select {
	case c.flushReq <- done:
	case <-c.ctx.Done():
		return
	}
	select {
	case <-done:
	case <-c.ctx.Done():
	}
}

func (c *Collector) flushAggregates() {
	c.aggregateMu.Lock()
	defer c.aggregateMu.Unlock()

	c.mu.Lock()
	if len(c.buckets) == 0 {
		c.mu.Unlock()
		return
	}
	// Take ownership of current dirty deltas so we can release the lock during disk I/O.
	snap := c.buckets
	c.buckets = map[int64]map[string]*DeviceBucket{}
	c.residentKeys = 0
	c.mu.Unlock()

	byDay := map[string]map[int64]map[string]DeviceBucket{}
	for h, devs := range snap {
		day := time.Unix(h, 0).UTC().Format("20060102")
		if byDay[day] == nil {
			byDay[day] = map[int64]map[string]DeviceBucket{}
		}
		m := make(map[string]DeviceBucket, len(devs))
		for dev, b := range devs {
			m[dev] = b.clone()
		}
		byDay[day][h] = m
	}

	failedDays := map[string]map[int64]map[string]DeviceBucket{}
	for day, hours := range byDay {
		path := c.dir + "/" + aggFileName(day)
		df, corrupt, err := loadDayAggFile(path, day)
		if corrupt {
			c.diskErrors.Add(1)
			// Never silently overwrite a corrupt aggregate: preserve it for manual recovery.
			if renameErr := os.Rename(path, path+".corrupt"); renameErr != nil {
				failedDays[day] = hours
				c.diskErrors.Add(1)
				c.setLastErr(renameErr.Error())
				continue
			}
			// Persist incomplete marker inside the replacement aggregate so restarts
			// and later .corrupt retention pruning keep reporting data loss for this day.
			df.Incomplete = true
			if err != nil {
				c.setLastErr(err.Error())
			} else {
				c.setLastErr("quarantined corrupt aggregate: " + path)
			}
		} else if err != nil {
			failedDays[day] = hours
			c.diskErrors.Add(1)
			c.setLastErr(err.Error())
			continue
		}
		for h, devs := range hours {
			hk := strconv.FormatInt(h, 10)
			if df.Hours[hk] == nil {
				df.Hours[hk] = map[string]DeviceBucket{}
			}
			for dev, delta := range devs {
				if dev != AllDevicesKey && dev != OverflowDevice {
					if _, exists := df.Hours[hk][dev]; !exists && len(df.Hours[hk]) >= MaxDevices {
						c.droppedAggregates.Add(1)
						ov := df.Hours[hk][OverflowDevice]
						ov.merge(delta)
						df.Hours[hk][OverflowDevice] = ov
						continue
					}
				}
				cur := df.Hours[hk][dev]
				cur.merge(delta)
				df.Hours[hk][dev] = cur
			}
		}
		raw, err := json.Marshal(df)
		if err != nil {
			failedDays[day] = hours
			c.diskErrors.Add(1)
			continue
		}
		if err := writeFileAtomic(path, raw); err != nil {
			failedDays[day] = hours
			c.diskErrors.Add(1)
			c.setLastErr(err.Error())
		}
	}

	// Restore only deltas whose day failed; already written days must not be merged twice.
	if len(failedDays) > 0 {
		for _, hours := range failedDays {
			for h, devs := range hours {
				for dev, b := range devs {
					cp := b.clone()
					c.mu.Lock()
					dm, ok := c.buckets[h]
					if !ok {
						if len(c.buckets) >= MaxBuckets {
							c.droppedAggregates.Add(1)
							c.mu.Unlock()
							continue
						}
						dm = map[string]*DeviceBucket{}
						c.buckets[h] = dm
					}
					cur, ok := dm[dev]
					if !ok {
						if c.residentKeys >= MaxResidentKeys || (dev != AllDevicesKey && len(dm) >= MaxDevices) {
							c.droppedAggregates.Add(1)
							c.mu.Unlock()
							continue
						}
						cur = newDeviceBucket()
						dm[dev] = cur
						c.residentKeys++
					}
					cur.merge(cp)
					c.mu.Unlock()
				}
			}
		}
	}
}
