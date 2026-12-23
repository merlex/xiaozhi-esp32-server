package dialog

import "strings"

// Splitter incrementally splits streamed LLM text into sentences.
type Splitter struct {
	buf    []rune
	maxLen int
}

func NewSplitter() *Splitter { return &Splitter{maxLen: 160} }

func isBoundary(r rune) bool {
	switch r {
	case '.', '!', '?', ';', '。', '！', '？', '；', '\n':
		return true
	}
	return false
}

// Feed adds a text delta and returns any completed sentences.
func (s *Splitter) Feed(delta string) []string {
	var out []string
	for _, r := range delta {
		s.buf = append(s.buf, r)
		if isBoundary(r) {
			out = append(out, s.flushLocked())
			continue
		}
		if len(s.buf) >= s.maxLen {
			out = append(out, strings.TrimSpace(string(s.buf)))
			s.buf = s.buf[:0]
		}
	}
	return out
}

// Flush returns and clears any remaining text.
func (s *Splitter) Flush() string {
	if len(s.buf) == 0 {
		return ""
	}
	return s.flushLocked()
}

func (s *Splitter) flushLocked() string {
	text := strings.TrimSpace(string(s.buf))
	s.buf = s.buf[:0]
	return text
}
