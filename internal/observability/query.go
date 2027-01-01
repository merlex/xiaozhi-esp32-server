package observability

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	maxQuerySpan        = 31 * 24 * time.Hour
	eventReadChunkBytes = 64 * 1024
	maxEventLineBytes   = 256 * 1024
)

type eventCursor struct {
	File   string `json:"f"`
	Offset *int64 `json:"o"` // exclusive byte offset from START of this file
}

func encodeCursor(c eventCursor) string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeCursor(s string) (eventCursor, bool) {
	if s == "" {
		return eventCursor{}, false
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return eventCursor{}, false
	}
	var c eventCursor
	if err := json.Unmarshal(b, &c); err != nil || c.File == "" || c.Offset == nil || *c.Offset < 0 {
		return eventCursor{}, false
	}
	return c, true
}

func matchesEvent(ev Event, f EventFilter) bool {
	if !f.From.IsZero() && ev.TS.Before(f.From) {
		return false
	}
	if !f.To.IsZero() && !ev.TS.Before(f.To) {
		return false
	}
	if f.DeviceID != "" && ev.DeviceID != f.DeviceID {
		return false
	}
	if f.SessionID != "" && ev.SessionID != f.SessionID {
		return false
	}
	if f.Level != "" && ev.Level != f.Level {
		return false
	}
	if f.Kind != "" && ev.Kind != f.Kind {
		return false
	}
	return true
}

// QueryEvents streams matching events across hourly JSONL segments in reverse chronological order.
func (c *Collector) QueryEvents(f EventFilter) EventPage {
	return c.QueryEventsContext(context.Background(), f)
}

// QueryEventsContext streams matching events respecting ctx cancellation and a bounded time span.
func (c *Collector) QueryEventsContext(ctx context.Context, f EventFilter) EventPage {
	if c == nil || !c.enabled {
		return EventPage{Items: []Event{}}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	now := c.nowFn()
	if f.To.IsZero() {
		f.To = now.Add(time.Second)
	} else {
		f.To = f.To.UTC()
	}
	if f.From.IsZero() {
		f.From = now.Add(-24 * time.Hour)
	} else {
		f.From = f.From.UTC()
	}
	if f.To.Sub(f.From) > maxQuerySpan {
		f.From = f.To.Add(-maxQuerySpan)
	}
	if f.Limit <= 0 {
		f.Limit = 50
	}
	if f.Limit > 200 {
		f.Limit = 200
	}

	availFrom, availTo := availableEventsRange(c.dir)
	page := EventPage{
		Items:             []Event{},
		DroppedEvents:     c.droppedEvents.Load(),
		DroppedAggregates: c.droppedAggregates.Load(),
		Incomplete:        c.droppedEvents.Load() > 0 || c.diskErrors.Load() > 0,
	}
	if !availFrom.IsZero() {
		page.AvailableFrom = availFrom.Format(time.RFC3339)
		page.AvailableTo = availTo.Format(time.RFC3339)
	}

	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return page
	}
	fromHour := f.From.Truncate(time.Hour)
	toHour := f.To.Truncate(time.Hour)
	var files []string
	for _, de := range entries {
		if de.IsDir() {
			continue
		}
		h, ok := parseEventFileHour(de.Name())
		if !ok {
			continue
		}
		if h.Before(fromHour) || h.After(toHour) {
			continue
		}
		files = append(files, de.Name())
	}
	sort.Sort(sort.Reverse(sort.StringSlice(files)))

	cur, hasCur := decodeCursor(f.Cursor)
	for _, fn := range files {
		if ctx.Err() != nil {
			page.Incomplete = true
			return page
		}
		if hasCur && fn > cur.File {
			continue
		}
		maxEnd := int64(-1)
		if hasCur && fn == cur.File {
			if *cur.Offset == 0 {
				continue
			}
			maxEnd = *cur.Offset
		}
		stopped := false
		incomplete := scanJSONLReverse(ctx, filepath.Join(c.dir, fn), maxEnd, func(raw []byte, lineEnd int64) bool {
			var ev Event
			if err := json.Unmarshal(raw, &ev); err != nil {
				page.Incomplete = true
				return false
			}
			if !matchesEvent(ev, f) {
				return false
			}
			if len(page.Items) >= f.Limit {
				page.NextCursor = encodeCursor(eventCursor{File: fn, Offset: new(lineEnd)})
				stopped = true
				return true
			}
			page.Items = append(page.Items, ev)
			return false
		})
		if incomplete {
			page.Incomplete = true
		}
		if stopped || ctx.Err() != nil {
			return page
		}
	}
	return page
}

// scanJSONLReverse streams JSONL lines from the end of path back toward offset 0
// using a fixed 64 KiB read buffer and a 256 KiB per-line memory bound.
// lineEnd is the exclusive byte offset of each line in the file.
// Returning true from onLine stops scanning immediately.
func scanJSONLReverse(ctx context.Context, path string, maxEnd int64, onLine func(line []byte, lineEnd int64) bool) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return true
	}
	size := fi.Size()
	if maxEnd < 0 || maxEnd > size {
		maxEnd = size
	}
	if maxEnd <= 0 {
		return false
	}

	buf := make([]byte, eventReadChunkBytes)
	var tail []byte
	tailEnd := maxEnd
	oversized := false
	incomplete := false
	pos := maxEnd

	for pos > 0 {
		if ctx.Err() != nil {
			return true
		}
		start := max(int64(0), pos-int64(len(buf)))
		n := int(pos - start)
		nr, err := f.ReadAt(buf[:n], start)
		if err != nil && err != io.EOF {
			return true
		}
		chunk := buf[:nr]
		for len(chunk) > 0 {
			if ctx.Err() != nil {
				return true
			}
			idx := bytes.LastIndexByte(chunk, '\n')
			if idx < 0 {
				if !oversized {
					if len(chunk)+len(tail) > maxEventLineBytes {
						oversized = true
						incomplete = true
						tail = tail[:0]
					} else {
						next := make([]byte, len(chunk)+len(tail))
						copy(next, chunk)
						copy(next[len(chunk):], tail)
						tail = next
					}
				}
				break
			}
			seg := chunk[idx+1:]
			if !oversized {
				if len(seg)+len(tail) > maxEventLineBytes {
					incomplete = true
				} else if len(seg)+len(tail) > 0 {
					var line []byte
					if len(tail) == 0 {
						line = seg
					} else {
						line = make([]byte, len(seg)+len(tail))
						copy(line, seg)
						copy(line[len(seg):], tail)
					}
					if onLine(line, tailEnd) {
						return incomplete
					}
				}
			}
			tail = tail[:0]
			oversized = false
			tailEnd = start + int64(idx)
			chunk = chunk[:idx]
		}
		pos = start
	}

	if ctx.Err() != nil {
		return true
	}
	if !oversized && len(tail) > 0 {
		onLine(tail, tailEnd)
	}
	return incomplete
}

func ceilHourUTC(t time.Time) time.Time {
	t = t.UTC()
	tr := t.Truncate(time.Hour)
	if t.Equal(tr) {
		return tr
	}
	return tr.Add(time.Hour)
}

func toBucketView(hourUnix int64, b DeviceBucket, isCurrentHour bool) StatsBucketView {
	v := StatsBucketView{
		BucketStart:  time.Unix(hourUnix, 0).UTC().Format(time.RFC3339),
		Partial:      isCurrentHour,
		Connections:  b.Connections,
		TurnsOK:      b.TurnsOK,
		TurnsError:   b.TurnsError,
		TurnsAborted: b.TurnsAborted,
		TurnsTimeout: b.TurnsTimeout,
		RadioStreams: b.RadioStreams,
		RadioErrors:  b.RadioErrors,
		RadioMS:      b.RadioMS,
	}
	if len(b.StageErrors) > 0 {
		v.StageErrors = make(map[string]int64, len(b.StageErrors))
		for k, val := range b.StageErrors {
			v.StageErrors[k] = val
		}
	}
	if len(b.Tools) > 0 {
		v.Tools = make(map[string]ToolAgg, len(b.Tools))
		for k, val := range b.Tools {
			v.Tools[k] = val
		}
	}
	if len(b.Latencies) > 0 {
		v.Latencies = make(map[string]LatencyView, len(b.Latencies))
		for k, val := range b.Latencies {
			v.Latencies[k] = val.view()
		}
	}
	return v
}

// QueryStatistics returns UTC hourly aggregates for [effectiveFrom, effectiveTo).
func (c *Collector) QueryStatistics(f StatsFilter) StatsResponse {
	return c.QueryStatisticsContext(context.Background(), f)
}

// QueryStatisticsContext returns UTC hourly aggregates respecting ctx cancellation and a bounded span.
func (c *Collector) QueryStatisticsContext(ctx context.Context, f StatsFilter) StatsResponse {
	if ctx == nil {
		ctx = context.Background()
	}
	now := time.Now().UTC()
	if c != nil {
		now = c.nowFn()
	}
	reqTo := f.To.UTC()
	if f.To.IsZero() {
		reqTo = now
	}
	reqFrom := f.From.UTC()
	if f.From.IsZero() {
		reqFrom = reqTo.Add(-24 * time.Hour)
	}
	if reqFrom.After(reqTo) {
		reqFrom, reqTo = reqTo, reqFrom
	}
	if reqTo.Sub(reqFrom) > maxQuerySpan {
		reqFrom = reqTo.Add(-maxQuerySpan)
	}
	effFrom := reqFrom.Truncate(time.Hour)
	effTo := ceilHourUTC(reqTo)
	if !effTo.After(effFrom) {
		effTo = effFrom.Add(time.Hour)
	}
	curHour := now.Truncate(time.Hour)
	partialCurrent := !effTo.Before(curHour.Add(time.Nanosecond)) && !effFrom.After(curHour)

	targetKey := AllDevicesKey
	if strings.TrimSpace(f.DeviceID) != "" {
		targetKey = strings.TrimSpace(f.DeviceID)
	}

	resp := StatsResponse{
		RequestedFrom:        reqFrom.Format(time.RFC3339),
		RequestedTo:          reqTo.Format(time.RFC3339),
		EffectiveFrom:        effFrom.Format(time.RFC3339),
		EffectiveTo:          effTo.Format(time.RFC3339),
		Bucket:               "1h",
		DeviceID:             strings.TrimSpace(f.DeviceID),
		PartialCurrentBucket: partialCurrent,
		Units: map[string]string{
			"latency":  "ms",
			"radio_ms": "ms",
			"bucket":   "1h UTC",
		},
		Buckets: []StatsBucketView{},
	}
	if c == nil || !c.enabled {
		return resp
	}
	c.aggregateMu.RLock()
	defer c.aggregateMu.RUnlock()

	resp.DroppedEvents = c.droppedEvents.Load()
	resp.DroppedAggregates = c.droppedAggregates.Load()
	resp.Incomplete = resp.DroppedAggregates > 0 || c.diskErrors.Load() > 0

	availFrom, availTo := availableStatsRange(c.dir)

	combined := map[int64]DeviceBucket{}

	// Stream persisted daily aggregate files spanning [effFrom, effTo), decoding only targetKey.
	corruptAny := false
	dayStart := time.Date(effFrom.Year(), effFrom.Month(), effFrom.Day(), 0, 0, 0, 0, time.UTC)
	for d := dayStart; d.Before(effTo); d = d.Add(24 * time.Hour) {
		if ctx.Err() != nil {
			corruptAny = true
			break
		}
		dayStr := d.Format("20060102")
		path := filepath.Join(c.dir, aggFileName(dayStr))
		fileInc, corrupt, err := streamDayAggForQuery(ctx, path, dayStr, effFrom, effTo, targetKey, combined)
		if fileInc || hasCorruptAggForDay(c.dir, dayStr) {
			corruptAny = true
		}
		if err != nil || corrupt {
			corruptAny = true
			continue
		}
	}

	// Overlay unflushed in-memory deltas and fold their hours into available bounds.
	c.mu.Lock()
	for h, devs := range c.buckets {
		ht := time.Unix(h, 0).UTC()
		if len(devs) > 0 {
			trunc := ht.Truncate(time.Hour)
			if availFrom.IsZero() || trunc.Before(availFrom) {
				availFrom = trunc
			}
			end := trunc.Add(time.Hour)
			if availTo.IsZero() || end.After(availTo) {
				availTo = end
			}
		}
		if ht.Before(effFrom) || !ht.Before(effTo) {
			continue
		}
		if db, ok := devs[targetKey]; ok {
			cur := combined[h]
			cur.merge(db.clone())
			combined[h] = cur
		}
	}
	c.mu.Unlock()
	if !availFrom.IsZero() {
		resp.AvailableFrom = availFrom.Format(time.RFC3339)
		resp.AvailableTo = availTo.Format(time.RFC3339)
	}

	var summary DeviceBucket
	for t := effFrom; t.Before(effTo); t = t.Add(time.Hour) {
		h := t.Unix()
		db := combined[h]
		summary.merge(db)
		resp.Buckets = append(resp.Buckets, toBucketView(h, db, t.Equal(curHour)))
	}
	resp.Summary = toBucketView(effFrom.Unix(), summary, partialCurrent)
	resp.Summary.BucketStart = effFrom.Format(time.RFC3339)
	if corruptAny {
		resp.Incomplete = true
	}
	return resp
}
