package observability

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

type dailyAggFile struct {
	Version    int                                `json:"version"`
	Day        string                             `json:"day"`                  // YYYYMMDD (UTC)
	Incomplete bool                               `json:"incomplete,omitempty"` // persisted when a corrupt segment was quarantined
	Hours      map[string]map[string]DeviceBucket `json:"hours"`                // hourUnixStr -> deviceID -> bucket
}

func eventsFileName(t time.Time) string {
	return "events-" + t.UTC().Format("20060102-15") + ".jsonl"
}

func aggFileName(day string) string {
	return "aggregates-" + day + ".json"
}

func parseEventFileHour(name string) (time.Time, bool) {
	if !strings.HasPrefix(name, "events-") || !strings.HasSuffix(name, ".jsonl") {
		return time.Time{}, false
	}
	ts := strings.TrimSuffix(strings.TrimPrefix(name, "events-"), ".jsonl")
	t, err := time.Parse("20060102-15", ts)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

func parseAggFileDay(name string) (time.Time, bool) {
	if !strings.HasPrefix(name, "aggregates-") || !strings.HasSuffix(name, ".json") {
		return time.Time{}, false
	}
	ts := strings.TrimSuffix(strings.TrimPrefix(name, "aggregates-"), ".json")
	t, err := time.Parse("20060102", ts)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

func parseCorruptAggFileDay(name string) (time.Time, bool) {
	const prefix = "aggregates-"
	const marker = ".json.corrupt"
	if !strings.HasPrefix(name, prefix) {
		return time.Time{}, false
	}
	idx := strings.Index(name, marker)
	if idx <= len(prefix) {
		return time.Time{}, false
	}
	suffix := name[idx+len(marker):]
	if suffix != "" && !strings.HasPrefix(suffix, ".") {
		return time.Time{}, false
	}
	t, err := time.Parse("20060102", name[len(prefix):idx])
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

func hasCorruptAggForDay(dir, day string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	want, err := time.Parse("20060102", day)
	if err != nil {
		return false
	}
	want = want.UTC()
	for _, de := range entries {
		if de.IsDir() {
			continue
		}
		if t, ok := parseCorruptAggFileDay(de.Name()); ok && t.Equal(want) {
			return true
		}
	}
	return false
}

func writeEventsBatch(dir string, batch []Event) error {
	if len(batch) == 0 {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	byFile := map[string][]Event{}
	for _, ev := range batch {
		fn := eventsFileName(ev.TS)
		byFile[fn] = append(byFile[fn], ev)
	}
	for fn, evs := range byFile {
		path := filepath.Join(dir, fn)
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		bw := bufio.NewWriterSize(f, 16*1024)
		var werr error
		for _, ev := range evs {
			b, err := json.Marshal(ev)
			if err != nil {
				continue
			}
			b = append(b, '\n')
			if _, err := bw.Write(b); err != nil {
				werr = err
				break
			}
		}
		if werr == nil {
			werr = bw.Flush()
		}
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			return werr
		}
	}
	return nil
}

// loadDayAggFile reads a daily aggregate file and distinguishes a missing file
// (empty aggregate, nil error) from corrupt content (corrupt=true) and I/O errors.
func loadDayAggFile(path string, day string) (dailyAggFile, bool, error) {
	df := dailyAggFile{
		Version: 1,
		Day:     day,
		Hours:   map[string]map[string]DeviceBucket{},
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return df, false, nil
		}
		return df, false, fmt.Errorf("read aggregate %s: %w", path, err)
	}
	var parsed dailyAggFile
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return df, true, fmt.Errorf("parse aggregate %s: %w", path, err)
	}
	if parsed.Version != 1 || parsed.Hours == nil || (parsed.Day != "" && parsed.Day != day) {
		return df, true, fmt.Errorf("corrupt aggregate %s: invalid version or structure", path)
	}
	parsed.Day = day
	if parsed.Hours == nil {
		parsed.Hours = map[string]map[string]DeviceBucket{}
	}
	return parsed, false, nil
}

func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".agg-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

type fileEntry struct {
	name      string
	path      string
	size      int64
	modTime   time.Time
	sortTS    time.Time
	isCorrupt bool
}

func pruneRetention(dir string, now time.Time, retentionDays int, maxBytes int64) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	cutoff := now.UTC().Add(-time.Duration(retentionDays) * 24 * time.Hour)
	var files []fileEntry
	var totalBytes int64
	for _, de := range entries {
		if de.IsDir() {
			continue
		}
		name := de.Name()
		var sortTS time.Time
		isCorrupt := false
		if t, ok := parseEventFileHour(name); ok {
			sortTS = t
		} else if t, ok := parseAggFileDay(name); ok {
			sortTS = t.Add(23 * time.Hour)
		} else if t, ok := parseCorruptAggFileDay(name); ok {
			sortTS = t.Add(23 * time.Hour)
			isCorrupt = true
		} else {
			continue
		}
		info, err := de.Info()
		if err != nil {
			continue
		}
		fe := fileEntry{
			name:      name,
			path:      filepath.Join(dir, name),
			size:      info.Size(),
			modTime:   info.ModTime().UTC(),
			sortTS:    sortTS,
			isCorrupt: isCorrupt,
		}
		if fe.sortTS.Before(cutoff) {
			_ = os.Remove(fe.path)
			continue
		}
		files = append(files, fe)
		totalBytes += fe.size
	}
	if maxBytes <= 0 || totalBytes <= maxBytes {
		return nil
	}
	// Prune corrupt backups before healthy segments when over max_bytes, oldest first.
	sort.Slice(files, func(i, j int) bool {
		if files[i].isCorrupt != files[j].isCorrupt {
			return files[i].isCorrupt
		}
		if !files[i].sortTS.Equal(files[j].sortTS) {
			return files[i].sortTS.Before(files[j].sortTS)
		}
		return files[i].name < files[j].name
	})
	for _, fe := range files {
		if totalBytes <= maxBytes {
			break
		}
		if err := os.Remove(fe.path); err == nil {
			totalBytes -= fe.size
		}
	}
	return nil
}

const (
	aggReadBufSize      = 32 * 1024
	maxAggKeyBytes      = 1024
	maxAggBucketBytes   = 256 * 1024
	maxAggJSONDepth     = 64
	aggStateVal         = 0
	aggStateObjKey      = 1
	aggStateObjColon    = 2
	aggStateObjAfterVal = 3
	aggStateArrValOrEnd = 4
	aggStateArrAfterVal = 5
)

type aggJSONFrame struct {
	kind  byte // '{' or '['
	state byte
}

// aggJSONReader streams daily aggregate JSON files with bounded memory and zero
// allocations when skipping non-matching hour or device buckets.
type aggJSONReader struct {
	br     *bufio.Reader
	keyBuf []byte
	valBuf []byte
	stack  []aggJSONFrame
}

func newAggJSONReader(r io.Reader) *aggJSONReader {
	return &aggJSONReader{
		br:     bufio.NewReaderSize(r, aggReadBufSize),
		keyBuf: make([]byte, 0, 128),
		valBuf: make([]byte, 0, 1024),
		stack:  make([]aggJSONFrame, 0, 16),
	}
}

func (r *aggJSONReader) readByte(dst *[]byte, maxBytes int) (byte, error) {
	b, err := r.br.ReadByte()
	if err != nil {
		return 0, err
	}
	if dst != nil {
		if len(*dst) >= maxBytes {
			return 0, fmt.Errorf("json value exceeds %d bytes", maxBytes)
		}
		*dst = append(*dst, b)
	}
	return b, nil
}

func (r *aggJSONReader) skipWS() error {
	for {
		b, err := r.br.ReadByte()
		if err != nil {
			return err
		}
		if b != ' ' && b != '\t' && b != '\r' && b != '\n' {
			return r.br.UnreadByte()
		}
	}
}

func (r *aggJSONReader) peekNonWS() (byte, error) {
	if err := r.skipWS(); err != nil {
		return 0, err
	}
	b, err := r.br.ReadByte()
	if err != nil {
		return 0, err
	}
	if err := r.br.UnreadByte(); err != nil {
		return 0, err
	}
	return b, nil
}

func (r *aggJSONReader) expectByte(want byte) error {
	if err := r.skipWS(); err != nil {
		return err
	}
	b, err := r.br.ReadByte()
	if err != nil {
		return err
	}
	if b != want {
		return fmt.Errorf("expected %q, got %q", want, b)
	}
	return nil
}

func (r *aggJSONReader) consumeString(dst *[]byte, maxBytes int) error {
	b, err := r.readByte(dst, maxBytes)
	if err != nil {
		return err
	}
	if b != '"' {
		return fmt.Errorf("expected '\"', got %q", b)
	}
	escaped := false
	for {
		c, err := r.readByte(dst, maxBytes)
		if err != nil {
			return err
		}
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' {
			escaped = true
			continue
		}
		if c == '"' {
			return nil
		}
		if c < 0x20 {
			return fmt.Errorf("control character in json string")
		}
	}
}

func (r *aggJSONReader) readKeyBuf() error {
	if err := r.skipWS(); err != nil {
		return err
	}
	b, err := r.br.ReadByte()
	if err != nil {
		return err
	}
	if b != '"' {
		return fmt.Errorf("expected object key string, got %q", b)
	}
	r.keyBuf = r.keyBuf[:0]
	hasEscape := false
	escaped := false
	for {
		c, err := r.br.ReadByte()
		if err != nil {
			return err
		}
		if escaped {
			r.keyBuf = append(r.keyBuf, c)
			escaped = false
			continue
		}
		if c == '\\' {
			hasEscape = true
			escaped = true
			r.keyBuf = append(r.keyBuf, c)
			continue
		}
		if c == '"' {
			break
		}
		if c < 0x20 {
			return fmt.Errorf("control character in json key")
		}
		if len(r.keyBuf) >= maxAggKeyBytes {
			return fmt.Errorf("json key exceeds %d bytes", maxAggKeyBytes)
		}
		r.keyBuf = append(r.keyBuf, c)
	}
	if hasEscape {
		quoted := make([]byte, 0, len(r.keyBuf)+2)
		quoted = append(quoted, '"')
		quoted = append(quoted, r.keyBuf...)
		quoted = append(quoted, '"')
		var s string
		if err := json.Unmarshal(quoted, &s); err != nil {
			return err
		}
		r.keyBuf = append(r.keyBuf[:0], s...)
	}
	return nil
}

func (r *aggJSONReader) consumeLiteral(lit string, dst *[]byte, maxBytes int) error {
	for i := 0; i < len(lit); i++ {
		c, err := r.readByte(dst, maxBytes)
		if err != nil {
			return err
		}
		if c != lit[i] {
			return fmt.Errorf("invalid json literal")
		}
	}
	return nil
}

func (r *aggJSONReader) consumeNumber(dst *[]byte, maxBytes int) error {
	sawDigit := false
	sawDot := false
	sawExp := false
	first := true
	for {
		b, err := r.br.ReadByte()
		if err != nil {
			if err == io.EOF && sawDigit {
				return nil
			}
			return err
		}
		ok := false
		switch {
		case b >= '0' && b <= '9':
			sawDigit = true
			ok = true
		case b == '-' && first:
			ok = true
		case b == '.' && !sawDot && !sawExp && sawDigit:
			sawDot = true
			ok = true
		case (b == 'e' || b == 'E') && !sawExp && sawDigit:
			sawExp = true
			ok = true
		case (b == '+' || b == '-') && sawExp:
			ok = true
		}
		if !ok {
			if err := r.br.UnreadByte(); err != nil {
				return err
			}
			if !sawDigit {
				return fmt.Errorf("invalid json number")
			}
			return nil
		}
		first = false
		if dst != nil {
			if len(*dst) >= maxBytes {
				return fmt.Errorf("json value exceeds %d bytes", maxBytes)
			}
			*dst = append(*dst, b)
		}
	}
}

func (r *aggJSONReader) consumeValue(dst *[]byte, maxBytes int) error {
	r.stack = r.stack[:0]
	state := byte(aggStateVal)
	for {
		if err := r.skipWS(); err != nil {
			return err
		}
		switch state {
		case aggStateVal:
			b, err := r.br.Peek(1)
			if err != nil {
				return err
			}
			switch b[0] {
			case '{':
				if len(r.stack) >= maxAggJSONDepth {
					return fmt.Errorf("json nesting exceeds %d", maxAggJSONDepth)
				}
				_, _ = r.readByte(dst, maxBytes)
				r.stack = append(r.stack, aggJSONFrame{kind: '{', state: aggStateObjKey})
				state = aggStateObjKey
			case '[':
				if len(r.stack) >= maxAggJSONDepth {
					return fmt.Errorf("json nesting exceeds %d", maxAggJSONDepth)
				}
				_, _ = r.readByte(dst, maxBytes)
				r.stack = append(r.stack, aggJSONFrame{kind: '[', state: aggStateArrValOrEnd})
				state = aggStateArrValOrEnd
			case '"':
				if err := r.consumeString(dst, maxBytes); err != nil {
					return err
				}
				state = r.afterValue()
			case 't':
				if err := r.consumeLiteral("true", dst, maxBytes); err != nil {
					return err
				}
				state = r.afterValue()
			case 'f':
				if err := r.consumeLiteral("false", dst, maxBytes); err != nil {
					return err
				}
				state = r.afterValue()
			case 'n':
				if err := r.consumeLiteral("null", dst, maxBytes); err != nil {
					return err
				}
				state = r.afterValue()
			default:
				if (b[0] >= '0' && b[0] <= '9') || b[0] == '-' {
					if err := r.consumeNumber(dst, maxBytes); err != nil {
						return err
					}
					state = r.afterValue()
				} else {
					return fmt.Errorf("unexpected json byte %q", b[0])
				}
			}
			if len(r.stack) == 0 {
				return nil
			}
		case aggStateObjKey:
			b, err := r.br.Peek(1)
			if err != nil {
				return err
			}
			if b[0] == '}' {
				_, _ = r.readByte(dst, maxBytes)
				r.stack = r.stack[:len(r.stack)-1]
				if len(r.stack) == 0 {
					return nil
				}
				state = r.afterValue()
				continue
			}
			if err := r.consumeString(dst, maxBytes); err != nil {
				return err
			}
			state = aggStateObjColon
		case aggStateObjColon:
			b, err := r.readByte(dst, maxBytes)
			if err != nil {
				return err
			}
			if b != ':' {
				return fmt.Errorf("expected ':', got %q", b)
			}
			state = aggStateVal
			r.stack[len(r.stack)-1].state = aggStateObjAfterVal
		case aggStateObjAfterVal:
			b, err := r.readByte(dst, maxBytes)
			if err != nil {
				return err
			}
			if b == ',' {
				state = aggStateObjKey
				// After comma, object MUST have a key, not '}'.
				if nb, err := r.peekNonWS(); err != nil {
					return err
				} else if nb != '"' {
					return fmt.Errorf("expected object key after ','")
				}
			} else if b == '}' {
				r.stack = r.stack[:len(r.stack)-1]
				if len(r.stack) == 0 {
					return nil
				}
				state = r.afterValue()
			} else {
				return fmt.Errorf("expected ',' or '}', got %q", b)
			}
		case aggStateArrValOrEnd:
			b, err := r.br.Peek(1)
			if err != nil {
				return err
			}
			if b[0] == ']' {
				_, _ = r.readByte(dst, maxBytes)
				r.stack = r.stack[:len(r.stack)-1]
				if len(r.stack) == 0 {
					return nil
				}
				state = r.afterValue()
				continue
			}
			state = aggStateVal
			r.stack[len(r.stack)-1].state = aggStateArrAfterVal
		case aggStateArrAfterVal:
			b, err := r.readByte(dst, maxBytes)
			if err != nil {
				return err
			}
			if b == ',' {
				state = aggStateVal
				r.stack[len(r.stack)-1].state = aggStateArrAfterVal
			} else if b == ']' {
				r.stack = r.stack[:len(r.stack)-1]
				if len(r.stack) == 0 {
					return nil
				}
				state = r.afterValue()
			} else {
				return fmt.Errorf("expected ',' or ']', got %q", b)
			}
		}
	}
}

func (r *aggJSONReader) afterValue() byte {
	if len(r.stack) == 0 {
		return aggStateVal
	}
	return r.stack[len(r.stack)-1].state
}

func (r *aggJSONReader) skipValue() error {
	return r.consumeValue(nil, 0)
}

func (r *aggJSONReader) readValueBytes(maxBytes int) ([]byte, error) {
	r.valBuf = r.valBuf[:0]
	if err := r.consumeValue(&r.valBuf, maxBytes); err != nil {
		return nil, err
	}
	return r.valBuf, nil
}

func (r *aggJSONReader) expectEOF() error {
	if err := r.skipWS(); err != nil {
		if err == io.EOF {
			return nil
		}
		return err
	}
	b, err := r.br.ReadByte()
	if err != nil {
		if err == io.EOF {
			return nil
		}
		return err
	}
	return fmt.Errorf("unexpected trailing byte %q", b)
}

// streamDayAggForQuery streams a daily aggregate JSON file and decodes ONLY
// buckets matching [effFrom, effTo) and targetKey, skipping all others with zero allocations.
func streamDayAggForQuery(ctx context.Context, path, day string, effFrom, effTo time.Time, targetKey string, into map[int64]DeviceBucket) (fileIncomplete bool, corrupt bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, false, nil
		}
		return false, false, fmt.Errorf("open aggregate %s: %w", path, err)
	}
	defer f.Close()

	r := newAggJSONReader(f)
	if err := r.expectByte('{'); err != nil {
		return false, true, fmt.Errorf("parse aggregate %s: %w", path, err)
	}
	dayInto := map[int64]DeviceBucket{}
	versionOK := false
	hasHours := false
	first := true
	for {
		if ctx.Err() != nil {
			return true, false, nil
		}
		b, err := r.peekNonWS()
		if err != nil {
			return false, true, fmt.Errorf("parse aggregate %s: %w", path, err)
		}
		if b == '}' {
			_ = r.expectByte('}')
			break
		}
		if !first {
			if err := r.expectByte(','); err != nil {
				return false, true, fmt.Errorf("parse aggregate %s: %w", path, err)
			}
		}
		first = false
		if err := r.readKeyBuf(); err != nil {
			return false, true, fmt.Errorf("parse aggregate %s: %w", path, err)
		}
		if err := r.expectByte(':'); err != nil {
			return false, true, fmt.Errorf("parse aggregate %s: %w", path, err)
		}
		switch string(r.keyBuf) {
		case "version":
			raw, err := r.readValueBytes(64)
			if err != nil {
				return false, true, fmt.Errorf("parse aggregate %s version: %w", path, err)
			}
			var v int
			if err := json.Unmarshal(raw, &v); err != nil || v != 1 {
				return false, true, fmt.Errorf("corrupt aggregate %s: invalid version", path)
			}
			versionOK = true
		case "day":
			raw, err := r.readValueBytes(64)
			if err != nil {
				return false, true, fmt.Errorf("parse aggregate %s day: %w", path, err)
			}
			var d string
			if err := json.Unmarshal(raw, &d); err != nil || (d != "" && d != day) {
				return false, true, fmt.Errorf("corrupt aggregate %s: invalid day", path)
			}
		case "incomplete":
			raw, err := r.readValueBytes(16)
			if err != nil {
				return false, true, fmt.Errorf("parse aggregate %s incomplete: %w", path, err)
			}
			var inc bool
			if err := json.Unmarshal(raw, &inc); err != nil {
				return false, true, fmt.Errorf("corrupt aggregate %s: invalid incomplete", path)
			}
			if inc {
				fileIncomplete = true
			}
		case "hours":
			nb, err := r.peekNonWS()
			if err != nil {
				return false, true, fmt.Errorf("parse aggregate %s hours: %w", path, err)
			}
			if nb == 'n' {
				if err := r.skipValue(); err != nil {
					return false, true, err
				}
				return false, true, fmt.Errorf("corrupt aggregate %s: null hours", path)
			}
			if err := r.expectByte('{'); err != nil {
				return false, true, fmt.Errorf("parse aggregate %s hours: %w", path, err)
			}
			hasHours = true
			hFirst := true
			for {
				if ctx.Err() != nil {
					return true, false, nil
				}
				hb, err := r.peekNonWS()
				if err != nil {
					return false, true, fmt.Errorf("parse aggregate %s hours: %w", path, err)
				}
				if hb == '}' {
					_ = r.expectByte('}')
					break
				}
				if !hFirst {
					if err := r.expectByte(','); err != nil {
						return false, true, fmt.Errorf("parse aggregate %s hours: %w", path, err)
					}
				}
				hFirst = false
				if err := r.readKeyBuf(); err != nil {
					return false, true, fmt.Errorf("parse aggregate %s hour key: %w", path, err)
				}
				if err := r.expectByte(':'); err != nil {
					return false, true, fmt.Errorf("parse aggregate %s hour value: %w", path, err)
				}
				h, hErr := strconv.ParseInt(string(r.keyBuf), 10, 64)
				ht := time.Unix(h, 0).UTC()
				if hErr != nil || ht.Before(effFrom) || !ht.Before(effTo) {
					if err := r.skipValue(); err != nil {
						return false, true, fmt.Errorf("skip aggregate %s hour: %w", path, err)
					}
					continue
				}
				if err := r.expectByte('{'); err != nil {
					return false, true, fmt.Errorf("parse aggregate %s devices: %w", path, err)
				}
				dFirst := true
				for {
					if ctx.Err() != nil {
						return true, false, nil
					}
					db, err := r.peekNonWS()
					if err != nil {
						return false, true, fmt.Errorf("parse aggregate %s devices: %w", path, err)
					}
					if db == '}' {
						_ = r.expectByte('}')
						break
					}
					if !dFirst {
						if err := r.expectByte(','); err != nil {
							return false, true, fmt.Errorf("parse aggregate %s devices: %w", path, err)
						}
					}
					dFirst = false
					if err := r.readKeyBuf(); err != nil {
						return false, true, fmt.Errorf("parse aggregate %s device key: %w", path, err)
					}
					if err := r.expectByte(':'); err != nil {
						return false, true, fmt.Errorf("parse aggregate %s device value: %w", path, err)
					}
					if string(r.keyBuf) != targetKey {
						if err := r.skipValue(); err != nil {
							return false, true, fmt.Errorf("skip aggregate %s device: %w", path, err)
						}
						continue
					}
					raw, err := r.readValueBytes(maxAggBucketBytes)
					if err != nil {
						return false, true, fmt.Errorf("read aggregate %s bucket: %w", path, err)
					}
					var bucket DeviceBucket
					if err := json.Unmarshal(raw, &bucket); err != nil {
						return false, true, fmt.Errorf("decode aggregate %s bucket: %w", path, err)
					}
					cur := dayInto[h]
					cur.merge(bucket)
					dayInto[h] = cur
				}
			}
		default:
			if err := r.skipValue(); err != nil {
				return false, true, fmt.Errorf("parse aggregate %s field: %w", path, err)
			}
		}
	}
	if !versionOK || !hasHours {
		return fileIncomplete, true, fmt.Errorf("corrupt aggregate %s: missing version or hours", path)
	}
	if err := r.expectEOF(); err != nil {
		return fileIncomplete, true, fmt.Errorf("corrupt aggregate %s: %w", path, err)
	}
	for h, db := range dayInto {
		cur := into[h]
		cur.merge(db)
		into[h] = cur
	}
	return fileIncomplete, false, nil
}

// scanAggFileHourBounds scans only the hour keys of a daily aggregate file
// (skipping device maps without decoding them) to determine actual min/max hours.
func scanAggFileHourBounds(path, day string) (minH, maxH time.Time, found bool) {
	f, err := os.Open(path)
	if err != nil {
		return time.Time{}, time.Time{}, false
	}
	defer f.Close()
	r := newAggJSONReader(f)
	if err := r.expectByte('{'); err != nil {
		return time.Time{}, time.Time{}, false
	}
	versionOK := false
	first := true
	for {
		b, err := r.peekNonWS()
		if err != nil {
			return time.Time{}, time.Time{}, false
		}
		if b == '}' {
			_ = r.expectByte('}')
			break
		}
		if !first {
			if err := r.expectByte(','); err != nil {
				return time.Time{}, time.Time{}, false
			}
		}
		first = false
		if err := r.readKeyBuf(); err != nil {
			return time.Time{}, time.Time{}, false
		}
		if err := r.expectByte(':'); err != nil {
			return time.Time{}, time.Time{}, false
		}
		switch string(r.keyBuf) {
		case "version":
			raw, err := r.readValueBytes(64)
			if err != nil {
				return time.Time{}, time.Time{}, false
			}
			var v int
			if err := json.Unmarshal(raw, &v); err != nil || v != 1 {
				return time.Time{}, time.Time{}, false
			}
			versionOK = true
		case "day":
			raw, err := r.readValueBytes(64)
			if err != nil {
				return time.Time{}, time.Time{}, false
			}
			var d string
			if err := json.Unmarshal(raw, &d); err != nil || (d != "" && d != day) {
				return time.Time{}, time.Time{}, false
			}
		case "hours":
			if err := r.expectByte('{'); err != nil {
				return time.Time{}, time.Time{}, false
			}
			hFirst := true
			for {
				hb, err := r.peekNonWS()
				if err != nil {
					return time.Time{}, time.Time{}, false
				}
				if hb == '}' {
					_ = r.expectByte('}')
					break
				}
				if !hFirst {
					if err := r.expectByte(','); err != nil {
						return time.Time{}, time.Time{}, false
					}
				}
				hFirst = false
				if err := r.readKeyBuf(); err != nil {
					return time.Time{}, time.Time{}, false
				}
				if err := r.expectByte(':'); err != nil {
					return time.Time{}, time.Time{}, false
				}
				if h, err := strconv.ParseInt(string(r.keyBuf), 10, 64); err == nil {
					ht := time.Unix(h, 0).UTC().Truncate(time.Hour)
					if !found || ht.Before(minH) {
						minH = ht
					}
					if !found || ht.After(maxH) {
						maxH = ht
					}
					found = true
				}
				if err := r.skipValue(); err != nil {
					return time.Time{}, time.Time{}, false
				}
			}
		default:
			if err := r.skipValue(); err != nil {
				return time.Time{}, time.Time{}, false
			}
		}
	}
	if !versionOK || !found {
		return time.Time{}, time.Time{}, false
	}
	if err := r.expectEOF(); err != nil {
		return time.Time{}, time.Time{}, false
	}
	return minH, maxH, true
}

func availableEventsRange(dir string) (time.Time, time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return time.Time{}, time.Time{}
	}
	var minT, maxT time.Time
	for _, de := range entries {
		if de.IsDir() {
			continue
		}
		t, ok := parseEventFileHour(de.Name())
		if !ok {
			continue
		}
		if minT.IsZero() || t.Before(minT) {
			minT = t
		}
		end := t.Add(time.Hour)
		if maxT.IsZero() || end.After(maxT) {
			maxT = end
		}
	}
	return minT, maxT
}

func availableStatsRange(dir string) (time.Time, time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return time.Time{}, time.Time{}
	}
	type aggFile struct {
		name string
		day  string
	}
	var files []aggFile
	for _, de := range entries {
		if de.IsDir() {
			continue
		}
		dt, ok := parseAggFileDay(de.Name())
		if !ok {
			continue
		}
		files = append(files, aggFile{name: de.Name(), day: dt.Format("20060102")})
	}
	if len(files) == 0 {
		return time.Time{}, time.Time{}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].day < files[j].day })

	var minT, maxT time.Time
	for _, af := range files {
		lo, _, ok := scanAggFileHourBounds(filepath.Join(dir, af.name), af.day)
		if ok {
			minT = lo
			break
		}
	}
	for i := len(files) - 1; i >= 0; i-- {
		af := files[i]
		_, hi, ok := scanAggFileHourBounds(filepath.Join(dir, af.name), af.day)
		if ok {
			maxT = hi.Add(time.Hour)
			break
		}
	}
	return minT, maxT
}
