package dialog

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Message is one dialogue message.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
	TS      int64  `json:"ts,omitempty"`
}

// Store persists per-device dialogue histories as JSONL files.
type Store struct {
	dir string
	mu  sync.Mutex
}

func NewStore(dir string) *Store {
	if dir == "" {
		dir = "data/devices"
	}
	return &Store{dir: dir}
}

// SanitizeDeviceID makes a device id safe for use as a directory name.
func SanitizeDeviceID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return "unknown"
	}
	var b strings.Builder
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	res := b.String()
	if res == "" || res == "." || res == ".." {
		return "unknown"
	}
	return res
}

func (s *Store) path(deviceID string) string {
	return filepath.Join(s.dir, SanitizeDeviceID(deviceID), "history.jsonl")
}

// Load reads all valid messages for a device; missing file returns nil.
func (s *Store) Load(deviceID string) []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := os.Open(s.path(deviceID))
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []Message
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var m Message
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			continue
		}
		out = append(out, m)
	}
	return out
}

// Append appends messages to the device JSONL file.
func (s *Store) Append(deviceID string, msgs ...Message) error {
	if len(msgs) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.path(deviceID)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	now := time.Now().UnixMilli()
	for _, m := range msgs {
		if m.TS == 0 {
			m.TS = now
		}
		b, err := json.Marshal(m)
		if err != nil {
			return err
		}
		if _, err := f.Write(append(b, '\n')); err != nil {
			return err
		}
	}
	return nil
}

// Window trims messages to the last maxMessages and maxChars (keeping newest).
func Window(msgs []Message, maxMessages, maxChars int) []Message {
	if len(msgs) == 0 {
		return nil
	}
	out := msgs
	if maxMessages > 0 && len(out) > maxMessages {
		out = out[len(out)-maxMessages:]
	}
	if maxChars > 0 {
		total := 0
		i := len(out)
		for i > 0 {
			n := len([]rune(out[i-1].Content))
			if total+n > maxChars && i < len(out) {
				break
			}
			total += n
			i--
		}
		out = out[i:]
	}
	res := make([]Message, len(out))
	copy(res, out)
	return res
}
