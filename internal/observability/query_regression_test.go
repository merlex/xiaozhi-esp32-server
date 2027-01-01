package observability

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

func TestEventCursorRemainsStableWhileSegmentsGrow(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 10, 0, 0, time.UTC)
	c := &Collector{enabled: true, dir: t.TempDir(), nowFn: func() time.Time { return now }}
	var events []Event
	for i := range 8 {
		events = append(events, Event{EventID: fmt.Sprint(i), TS: now.Add(time.Duration(i) * time.Second), DeviceID: "dev"})
	}
	// An older segment and interleaved nonmatching events exercise cross-file
	// pagination and prove the cursor is a scanned-line position, not a match count.
	events[0].TS = now.Add(-time.Hour)
	events = append(events, Event{EventID: "other-device", TS: now, DeviceID: "other"})
	if err := writeEventsBatch(c.dir, events); err != nil {
		t.Fatal(err)
	}
	filter := EventFilter{From: now.Add(-2 * time.Hour), To: now.Add(2 * time.Hour), DeviceID: "dev", Limit: 2}
	page := c.QueryEvents(filter)
	var ids []string
	for pageNo := range 4 {
		for _, ev := range page.Items {
			ids = append(ids, ev.EventID)
		}
		if page.NextCursor == "" {
			break
		}
		if err := writeEventsBatch(c.dir, []Event{
			{EventID: fmt.Sprint("new-", pageNo), TS: now.Add(time.Minute), DeviceID: "dev"},
			{EventID: fmt.Sprint("next-hour-", pageNo), TS: now.Add(time.Hour), DeviceID: "dev"},
		}); err != nil {
			t.Fatal(err)
		}
		filter.Cursor = page.NextCursor
		page = c.QueryEvents(filter)
	}
	want := []string{"7", "6", "5", "4", "3", "2", "1", "0"}
	if !slices.Equal(ids, want) {
		t.Fatalf("paged events=%v, want %v", ids, want)
	}
	if page.NextCursor != "" {
		t.Fatalf("unexpected extra page: %s", page.NextCursor)
	}
}

func TestStatisticsRemainConsistentDuringFlush(t *testing.T) {
	now := time.Now().UTC()
	c := &Collector{
		enabled: true, dir: t.TempDir(), nowFn: func() time.Time { return now },
		buckets: map[int64]map[string]*DeviceBucket{},
	}
	filter := StatsFilter{From: now.Truncate(time.Hour), To: now.Truncate(time.Hour).Add(time.Hour), DeviceID: "dev"}
	for i := range 200 {
		c.mutateBucket(now, fmt.Sprint("other-", i), func(b *DeviceBucket) { b.TurnsOK++ })
	}
	for attempt := range 30 {
		c.mutateBucket(now, "dev", func(b *DeviceBucket) { b.TurnsOK++ })
		done := make(chan struct{})
		go func() {
			c.flushAggregates()
			close(done)
		}()
		var badCount int64 = -1
		for range 10 {
			if got := c.QueryStatistics(filter).Summary.TurnsOK; got != int64(attempt+1) {
				badCount = got
				break
			}
		}
		<-done
		if badCount >= 0 {
			t.Fatalf("during flush turns_ok=%d, want %d", badCount, attempt+1)
		}
		if got := c.QueryStatistics(filter).Summary.TurnsOK; got != int64(attempt+1) {
			t.Fatalf("after flush turns_ok=%d, want %d", got, attempt+1)
		}
	}
}
