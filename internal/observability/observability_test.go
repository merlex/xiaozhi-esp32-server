package observability

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/config"
)

func jsonMarshalForTest(v any) ([]byte, error) { return json.Marshal(v) }

func testObsConfig(dir string) config.ObservabilityConfig {
	return config.ObservabilityConfig{
		Enabled:       true,
		Dir:           dir,
		RetentionDays: 7,
		MaxBytes:      10 * 1024 * 1024,
		FlushInterval: config.Duration(10 * time.Second),
		QueueSize:     128,
	}
}

func TestEventsStatsRoundingAndRestartRecovery(t *testing.T) {
	dir := t.TempDir()
	baseTime := time.Date(2026, 12, 31, 14, 25, 0, 0, time.UTC)

	c := New(testObsConfig(dir))
	c.nowFn = func() time.Time { return baseTime }

	c.RecordSession("dev-1", "s1", "websocket", "session_connect", "")
	c.RecordTurnOutcome("dev-1", "s1", 1, "ok", 500*time.Millisecond, "")
	c.RecordTurnOutcome("dev-1", "s1", 2, "aborted", 200*time.Millisecond, "abort")
	c.RecordTurnOutcome("dev-1", "s1", 3, "timeout", 60*time.Second, "llm_budget_exceeded")
	c.RecordToolCall("dev-1", "s1", 1, "builtin__weather", 120*time.Millisecond, false)
	c.RecordVisionExplain("dev-1", "ok", "", 1234, 200*time.Millisecond)
	c.RecordVisionExplain("dev-1", "error", "upstream_error", 1234, 300*time.Millisecond)
	c.RecordRadio("dev-1", "s1", 1, "radio_start", 0, false, "")
	c.RecordRadio("dev-1", "s1", 1, "radio_stop", 15*time.Second, false, "")
	c.RecordLatency("dev-1", "first_audio", 350*time.Millisecond)
	c.Close(context.Background())

	// Append a truncated JSONL line to verify query tolerates crash tails.
	evPath := filepath.Join(dir, eventsFileName(baseTime))
	f, err := os.OpenFile(evPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"event_id":"broken","ts":`)
	_ = f.Close()

	// Reopen collector after simulated restart.
	c2 := New(testObsConfig(dir))
	c2.nowFn = func() time.Time { return baseTime.Add(10 * time.Minute) }
	defer c2.Close(context.Background())

	page := c2.QueryEvents(EventFilter{
		From:     baseTime.Add(-time.Hour),
		To:       baseTime.Add(time.Hour),
		DeviceID: "dev-1",
		Limit:    3,
	})
	if len(page.Items) != 3 || page.NextCursor == "" || !page.Incomplete {
		t.Fatalf("unexpected first event page: len=%d cursor=%q incomplete=%v", len(page.Items), page.NextCursor, page.Incomplete)
	}
	page2 := c2.QueryEvents(EventFilter{
		From:     baseTime.Add(-time.Hour),
		To:       baseTime.Add(time.Hour),
		DeviceID: "dev-1",
		Limit:    10,
		Cursor:   page.NextCursor,
	})
	if len(page2.Items) == 0 {
		t.Fatal("expected second page of events")
	}

	// Query with non-hour-aligned boundaries -> verify requested/effective & partial_current_bucket.
	stats := c2.QueryStatistics(StatsFilter{
		From:     time.Date(2026, 12, 31, 14, 10, 0, 0, time.UTC),
		To:       time.Date(2026, 12, 31, 14, 50, 0, 0, time.UTC),
		DeviceID: "dev-1",
	})
	if stats.EffectiveFrom != "2026-12-31T14:00:00Z" || stats.EffectiveTo != "2026-12-31T15:00:00Z" {
		t.Fatalf("unexpected effective bounds: %s .. %s", stats.EffectiveFrom, stats.EffectiveTo)
	}
	if !stats.PartialCurrentBucket {
		t.Fatal("expected partial_current_bucket=true")
	}
	if stats.Summary.TurnsOK != 1 || stats.Summary.TurnsAborted != 1 || stats.Summary.TurnsTimeout != 1 ||
		stats.Summary.Connections != 1 || stats.Summary.RadioMS != 15000 || stats.Summary.Tools["builtin__weather"].Calls != 1 {
		t.Fatalf("unexpected summary stats: %+v", stats.Summary)
	}
	if stats.Summary.Latencies["first_audio"].AvgMS != 350 {
		t.Fatalf("unexpected first_audio latency: %+v", stats.Summary.Latencies["first_audio"])
	}
}

func TestPartialAggregateFlushFailureRestoresOnlyFailedDay(t *testing.T) {
	dir := t.TempDir()
	c := New(testObsConfig(dir))
	defer c.Close(context.Background())

	day1 := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	c.mutateBucket(day1, "dev1", func(b *DeviceBucket) { b.TurnsOK++ })
	c.mutateBucket(day2, "dev1", func(b *DeviceBucket) { b.TurnsOK++ })

	// Make day2 aggregate unreadable (a directory) so only that day fails.
	blocker := filepath.Join(dir, aggFileName("20261231"))
	if err := os.MkdirAll(blocker, 0o755); err != nil {
		t.Fatal(err)
	}
	c.flushAggregates()
	if c.DiskErrors() == 0 {
		t.Fatal("expected disk error for failed day")
	}
	df1, corrupt1, err := loadDayAggFile(filepath.Join(dir, aggFileName("20261230")), "20261230")
	if err != nil || corrupt1 {
		t.Fatalf("day1 aggregate load failed: corrupt=%v err=%v", corrupt1, err)
	}
	h1 := strconv.FormatInt(day1.Unix(), 10)
	if got := df1.Hours[h1]["dev1"].TurnsOK; got != 1 {
		t.Fatalf("day1 TurnsOK after partial flush = %d, want 1", got)
	}
	c.mu.Lock()
	_, day1Restored := c.buckets[day1.Unix()]
	day2Bucket := c.buckets[day2.Unix()]
	day2Restored := int64(0)
	if day2Bucket != nil && day2Bucket["dev1"] != nil {
		day2Restored = day2Bucket["dev1"].TurnsOK
	}
	c.mu.Unlock()
	if day1Restored {
		t.Fatal("successfully written day1 delta must not be restored")
	}
	if day2Restored != 1 {
		t.Fatalf("failed day2 delta restored=%d, want 1", day2Restored)
	}

	// Clear the blocker and flush restored day2 delta; day1 must not be duplicated.
	if err := os.RemoveAll(blocker); err != nil {
		t.Fatal(err)
	}
	c.flushAggregates()
	df1b, _, err := loadDayAggFile(filepath.Join(dir, aggFileName("20261230")), "20261230")
	if err != nil {
		t.Fatal(err)
	}
	if got := df1b.Hours[h1]["dev1"].TurnsOK; got != 1 {
		t.Fatalf("day1 duplicated after second flush: TurnsOK=%d, want 1", got)
	}
	df2, corrupt2, err := loadDayAggFile(filepath.Join(dir, aggFileName("20261231")), "20261231")
	if err != nil || corrupt2 {
		t.Fatalf("day2 aggregate after retry: corrupt=%v err=%v", corrupt2, err)
	}
	h2 := strconv.FormatInt(day2.Unix(), 10)
	if got := df2.Hours[h2]["dev1"].TurnsOK; got != 1 {
		t.Fatalf("day2 TurnsOK after retry = %d, want 1", got)
	}
}

func TestCorruptAggregateIsQuarantinedAndMarksIncomplete(t *testing.T) {
	dir := t.TempDir()
	day := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(dir, aggFileName("20261231"))
	if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := New(testObsConfig(dir))
	defer c.Close(context.Background())
	c.nowFn = func() time.Time { return day }
	c.mutateBucket(day, "dev1", func(b *DeviceBucket) { b.TurnsOK++ })
	c.flushAggregates()

	if c.DiskErrors() == 0 {
		t.Fatal("corrupt aggregate must mark disk/incomplete state")
	}
	backupRaw, err := os.ReadFile(path + ".corrupt")
	if err != nil || string(backupRaw) != "{broken" {
		t.Fatalf("corrupt metadata was not quarantined: raw=%q err=%v", backupRaw, err)
	}
	df, corrupt, err := loadDayAggFile(path, "20261231")
	if err != nil || corrupt {
		t.Fatalf("new aggregate invalid: corrupt=%v err=%v", corrupt, err)
	}
	h := strconv.FormatInt(day.Unix(), 10)
	if got := df.Hours[h]["dev1"].TurnsOK; got != 1 {
		t.Fatalf("new aggregate TurnsOK = %d, want 1", got)
	}
	stats := c.QueryStatistics(StatsFilter{From: day, To: day.Add(time.Hour), DeviceID: "dev1"})
	if !stats.Incomplete || stats.Summary.TurnsOK != 1 {
		t.Fatalf("unexpected stats after corrupt recovery: %+v", stats)
	}

	// Read-only query against a corrupt file must also report incomplete without modifying it.
	dir2 := t.TempDir()
	badPath := filepath.Join(dir2, aggFileName("20261231"))
	if err := os.WriteFile(badPath, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	c2 := New(testObsConfig(dir2))
	defer c2.Close(context.Background())
	stats2 := c2.QueryStatistics(StatsFilter{From: day, To: day.Add(time.Hour), DeviceID: "dev1"})
	if !stats2.Incomplete {
		t.Fatal("stats query must report incomplete for corrupt aggregate file")
	}
	if raw, err := os.ReadFile(badPath); err != nil || string(raw) != "{broken" {
		t.Fatalf("query must not modify corrupt aggregate: raw=%q err=%v", raw, err)
	}
}

func TestBoundedMemoryUnderDiskFailureAndRetentionPruning(t *testing.T) {
	// Point dir to an existing regular file so all disk writes fail cleanly.
	tmp := t.TempDir()
	blocker := filepath.Join(tmp, "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := New(testObsConfig(blocker))
	defer c.Close(context.Background())

	for i := 0; i < 2000; i++ {
		c.RecordTurnOutcome(fmt.Sprintf("dev-%d", i), "s", uint64(i), "ok", 10*time.Millisecond, "")
	}
	c.FlushNow()

	c.mu.Lock()
	rk := c.residentKeys
	c.mu.Unlock()
	if rk > MaxResidentKeys {
		t.Fatalf("residentKeys=%d exceeded cap %d", rk, MaxResidentKeys)
	}
	if c.DroppedAggregates() == 0 {
		t.Fatal("expected dropped_aggregates > 0 when > MaxDevices written")
	}
	if c.DiskErrors() == 0 {
		t.Fatal("expected disk errors recorded on unwritable dir")
	}

	// Test age & byte retention pruning on a real directory.
	dir := t.TempDir()
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	oldFile := filepath.Join(dir, "events-20261201-00.jsonl")
	newFile1 := filepath.Join(dir, "events-20261230-00.jsonl")
	newFile2 := filepath.Join(dir, "events-20261231-11.jsonl")
	_ = os.WriteFile(oldFile, make([]byte, 100), 0o600)
	_ = os.WriteFile(newFile1, make([]byte, 200), 0o600)
	_ = os.WriteFile(newFile2, make([]byte, 200), 0o600)

	if err := pruneRetention(dir, now, 7, 250); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(oldFile); !os.IsNotExist(err) {
		t.Fatal("old file should be pruned by age")
	}
	if _, err := os.Stat(newFile1); !os.IsNotExist(err) {
		t.Fatal("older file should be pruned by max_bytes")
	}
	if _, err := os.Stat(newFile2); err != nil {
		t.Fatal("newest file should be kept")
	}

	// Test .corrupt aggregate backup retention by age and max_bytes priority.
	dirCorrupt := t.TempDir()
	oldCorrupt := filepath.Join(dirCorrupt, "aggregates-20261201.json.corrupt")
	recentCorrupt := filepath.Join(dirCorrupt, "aggregates-20261231.json.corrupt")
	healthy := filepath.Join(dirCorrupt, "aggregates-20261230.json")
	_ = os.WriteFile(oldCorrupt, make([]byte, 50), 0o600)
	_ = os.WriteFile(recentCorrupt, make([]byte, 200), 0o600)
	_ = os.WriteFile(healthy, make([]byte, 200), 0o600)

	if err := pruneRetention(dirCorrupt, now, 7, 250); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(oldCorrupt); !os.IsNotExist(err) {
		t.Fatal("old .corrupt aggregate should be pruned by age")
	}
	if _, err := os.Stat(recentCorrupt); !os.IsNotExist(err) {
		t.Fatal("recent .corrupt aggregate should be pruned before healthy segment when over max_bytes")
	}
	if _, err := os.Stat(healthy); err != nil {
		t.Fatal("healthy aggregate should be kept after pruning .corrupt backup")
	}
}

func TestQueryEventsBoundedMemoryAndCancellation(t *testing.T) {
	dir := t.TempDir()
	baseTime := time.Date(2026, 12, 31, 14, 0, 0, 0, time.UTC)
	evPath := filepath.Join(dir, eventsFileName(baseTime))
	f, err := os.Create(evPath)
	if err != nil {
		t.Fatal(err)
	}
	// Write ~10 MiB of valid JSONL events (~200 bytes each -> 50k events).
	payload := make([]byte, 0, 1024)
	for i := 0; i < 50000; i++ {
		payload = payload[:0]
		ts := baseTime.Add(time.Duration(i%3500) * time.Second).Format(time.RFC3339)
		payload = fmt.Appendf(payload, `{"event_id":"ev-%d","ts":%q,"level":"info","kind":"turn_finish","device_id":"dev-1","message":"padding-padding-padding-padding-padding-padding-padding-padding-padding-padding-12345"}`+"\n", i, ts)
		if _, err := f.Write(payload); err != nil {
			f.Close()
			t.Fatal(err)
		}
	}
	info, _ := f.Stat()
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if info.Size() < 8*1024*1024 {
		t.Fatalf("expected large test segment, got %d bytes", info.Size())
	}

	c := &Collector{enabled: true, dir: dir, nowFn: func() time.Time { return baseTime.Add(time.Hour) }}
	filter := EventFilter{From: baseTime.Add(-time.Hour), To: baseTime.Add(2 * time.Hour), DeviceID: "dev-1", Limit: 1}

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	page := c.QueryEventsContext(context.Background(), filter)
	runtime.ReadMemStats(&after)

	if len(page.Items) != 1 || page.Items[0].EventID != "ev-49999" || page.NextCursor == "" {
		t.Fatalf("unexpected page from large segment: len=%d first=%+v cursor=%q", len(page.Items), page.Items, page.NextCursor)
	}
	delta := after.TotalAlloc - before.TotalAlloc
	if delta > 2*1024*1024 {
		t.Fatalf("expected bounded allocation (<2 MiB) for Limit=1 on %d-byte segment, got %d bytes", info.Size(), delta)
	}

	// Verify pre-cancelled context aborts immediately and marks incomplete.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	cPage := c.QueryEventsContext(canceledCtx, filter)
	if !cPage.Incomplete || len(cPage.Items) != 0 {
		t.Fatalf("expected incomplete empty page on cancelled ctx, got incomplete=%v len=%d", cPage.Incomplete, len(cPage.Items))
	}
}

func TestCorruptAggregateIncompletePersistsAcrossRestartAndPrune(t *testing.T) {
	dir := t.TempDir()
	badDay := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	goodDay := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	badPath := filepath.Join(dir, aggFileName("20261231"))
	if err := os.WriteFile(badPath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := New(testObsConfig(dir))
	c.nowFn = func() time.Time { return badDay }
	c.mutateBucket(goodDay, "dev1", func(b *DeviceBucket) { b.TurnsOK++ })
	c.mutateBucket(badDay, "dev1", func(b *DeviceBucket) { b.TurnsOK++ })
	c.Close(context.Background())

	// Simulate restart with fresh collector (diskErrors == 0).
	c2 := New(testObsConfig(dir))
	defer c2.Close(context.Background())
	statsBad := c2.QueryStatistics(StatsFilter{From: badDay, To: badDay.Add(time.Hour), DeviceID: "dev1"})
	if !statsBad.Incomplete {
		t.Fatal("expected incomplete=true after restart for quarantined corrupt day")
	}
	statsGood := c2.QueryStatistics(StatsFilter{From: goodDay, To: goodDay.Add(time.Hour), DeviceID: "dev1"})
	if statsGood.Incomplete {
		t.Fatal("unaffected day must remain incomplete=false")
	}

	// Simulate retention pruning removing the .corrupt backup; persisted marker must survive.
	if err := os.Remove(badPath + ".corrupt"); err != nil {
		t.Fatal(err)
	}
	statsAfterPrune := c2.QueryStatistics(StatsFilter{From: badDay, To: badDay.Add(time.Hour), DeviceID: "dev1"})
	if !statsAfterPrune.Incomplete {
		t.Fatal("expected incomplete=true to persist even after .corrupt backup is pruned")
	}
}

func TestQueryStatisticsBoundedMemoryOnLargeAggregateAndOnDiskCap(t *testing.T) {
	dir := t.TempDir()
	day := time.Date(2026, 12, 31, 14, 0, 0, 0, time.UTC)
	dayStr := day.Format("20060102")
	hourStr := strconv.FormatInt(day.Unix(), 10)

	// Build a ~3 MiB daily aggregate file with 16,001 distinct device keys.
	df := dailyAggFile{
		Version: 1,
		Day:     dayStr,
		Hours:   map[string]map[string]DeviceBucket{hourStr: {}},
	}
	for i := range 16000 {
		id := fmt.Sprintf("dev-%05d", i)
		df.Hours[hourStr][id] = DeviceBucket{TurnsOK: 1, Connections: 1, RadioMS: 100}
	}
	df.Hours[hourStr]["dev-target"] = DeviceBucket{TurnsOK: 42, Connections: 7}
	raw, err := jsonMarshalForTest(df)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) < 2*1024*1024 {
		t.Fatalf("expected large aggregate file >= 2 MiB, got %d bytes", len(raw))
	}
	if err := os.WriteFile(filepath.Join(dir, aggFileName(dayStr)), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	c := &Collector{enabled: true, dir: dir, nowFn: func() time.Time { return day.Add(time.Hour) }}
	filter := StatsFilter{From: day, To: day.Add(time.Hour), DeviceID: "dev-target"}

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	stats := c.QueryStatisticsContext(context.Background(), filter)
	runtime.ReadMemStats(&after)

	if stats.Incomplete || stats.Summary.TurnsOK != 42 || stats.Summary.Connections != 7 {
		t.Fatalf("unexpected target stats: %+v", stats)
	}
	delta := after.TotalAlloc - before.TotalAlloc
	if delta > 1024*1024 {
		t.Fatalf("expected bounded allocation (<1 MiB) for single-device query on %d-byte file, got %d bytes", len(raw), delta)
	}

	// Verify cancelled context stops early and sets Incomplete=true.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	cStats := c.QueryStatisticsContext(canceledCtx, filter)
	if !cStats.Incomplete {
		t.Fatal("expected incomplete=true on cancelled stats query")
	}

	// Verify on-disk MaxDevices cap across repeated flushes.
	dirCap := t.TempDir()
	cCap := New(testObsConfig(dirCap))
	defer cCap.Close(context.Background())
	cCap.nowFn = func() time.Time { return day }
	for batch := range 3 {
		for i := range 250 {
			cCap.mutateBucket(day, fmt.Sprintf("d-%d-%d", batch, i), func(b *DeviceBucket) { b.TurnsOK++ })
		}
		cCap.flushAggregates()
	}
	loaded, corrupt, err := loadDayAggFile(filepath.Join(dirCap, aggFileName(dayStr)), dayStr)
	if err != nil || corrupt {
		t.Fatalf("load capped agg failed: corrupt=%v err=%v", corrupt, err)
	}
	if got := len(loaded.Hours[hourStr]); got > MaxDevices+1 {
		t.Fatalf("on-disk device keys exceeded MaxDevices cap: got %d, max %d (+overflow)", got, MaxDevices)
	}
	if cCap.DroppedAggregates() == 0 {
		t.Fatal("expected dropped_aggregates > 0 when flushing > MaxDevices across batches")
	}
}

func TestAvailableRangeSeparateForEventsAndStats(t *testing.T) {
	dir := t.TempDir()
	ts := time.Date(2026, 12, 31, 18, 30, 0, 0, time.UTC)

	c := New(testObsConfig(dir))
	c.nowFn = func() time.Time { return ts }
	c.mutateBucket(ts, "dev-1", func(b *DeviceBucket) { b.TurnsOK++ })
	c.Close(context.Background())

	// Simulate rotated event logs: only aggregates-20261231.json remains.
	c2 := New(testObsConfig(dir))
	c2.nowFn = func() time.Time { return ts.Add(time.Hour) }
	defer c2.Close(context.Background())

	stats := c2.QueryStatistics(StatsFilter{From: ts.Add(-24 * time.Hour), To: ts.Add(time.Hour), DeviceID: "dev-1"})
	if stats.AvailableFrom != "2026-12-31T18:00:00Z" || stats.AvailableTo != "2026-12-31T19:00:00Z" {
		t.Fatalf("unexpected stats available range: %s .. %s", stats.AvailableFrom, stats.AvailableTo)
	}
	evPage := c2.QueryEvents(EventFilter{From: ts.Add(-24 * time.Hour), To: ts.Add(time.Hour), DeviceID: "dev-1"})
	if evPage.AvailableFrom != "" || evPage.AvailableTo != "" {
		t.Fatalf("events available range should be empty without JSONL files, got %s .. %s", evPage.AvailableFrom, evPage.AvailableTo)
	}
}

func TestCorruptAggregateTrailingGarbageDetected(t *testing.T) {
	dir := t.TempDir()
	day := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	dayStr := day.Format("20060102")
	hourStr := strconv.FormatInt(day.Unix(), 10)
	aggPath := filepath.Join(dir, aggFileName(dayStr))

	validRaw, err := json.Marshal(dailyAggFile{
		Version: 1,
		Day:     dayStr,
		Hours: map[string]map[string]DeviceBucket{
			hourStr: {"dev-1": {TurnsOK: 1}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Trailing whitespace alone is valid JSON.
	if err := os.WriteFile(aggPath, append(append([]byte(nil), validRaw...), []byte("  \n\t")...), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &Collector{enabled: true, dir: dir, nowFn: func() time.Time { return day.Add(time.Hour) }}
	okStats := c.QueryStatistics(StatsFilter{From: day, To: day.Add(time.Hour), DeviceID: "dev-1"})
	if okStats.Incomplete || okStats.Summary.TurnsOK != 1 {
		t.Fatalf("valid JSON with trailing whitespace failed: %+v", okStats)
	}

	// Trailing non-whitespace garbage must be rejected as corrupt/incomplete.
	if err := os.WriteFile(aggPath, append(append([]byte(nil), validRaw...), []byte("BROKEN-TAIL")...), 0o600); err != nil {
		t.Fatal(err)
	}
	badStats := c.QueryStatistics(StatsFilter{From: day, To: day.Add(time.Hour), DeviceID: "dev-1"})
	if !badStats.Incomplete || badStats.Summary.TurnsOK != 0 {
		t.Fatalf("expected incomplete=true and discarded data on trailing garbage, got %+v", badStats)
	}
	if _, _, found := scanAggFileHourBounds(aggPath, dayStr); found {
		t.Fatal("scanAggFileHourBounds must reject aggregate with trailing garbage")
	}
}
