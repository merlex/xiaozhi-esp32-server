package session

import (
	"encoding/json"
	"strings"
	"time"
	"unicode"

	"github.com/merlex/xiaozhi-esp32-server/internal/llm"
	"github.com/merlex/xiaozhi-esp32-server/internal/media"
	"github.com/merlex/xiaozhi-esp32-server/internal/tools"
)

type confirmDecision int

const (
	decisionUnknown confirmDecision = iota
	decisionAccept
	decisionReject
)

var (
	acceptPhrases = map[string]struct{}{
		"да":          {},
		"подтверждаю": {},
		"подтверди":   {},
		"yes":         {},
		"ок":          {},
		"окей":        {},
	}
	rejectPhrases = map[string]struct{}{
		"нет":            {},
		"отмена":         {},
		"cancel":         {},
		"не надо":        {},
		"да нет не надо": {},
		"давай отменим":  {},
	}
)

// pendingConfirm stores the paused tool-loop state awaiting explicit voice confirmation.
// It is owned exclusively by the Session event loop.
type pendingConfirm struct {
	msgs               []llm.Message
	assistantText      string
	remaining          []llm.ToolCall
	current            int
	toolName           string
	approvedDef        tools.ToolDef
	catalog            *tools.Catalog
	args               json.RawMessage
	createdAt          time.Time
	deadline           time.Time
	round              int
	format             string
	playback           *media.PlaybackRequest
	llmBudgetRemaining time.Duration
	// Logical turn identity preserved across confirm pause/resume for observability.
	logicalTurnID uint64
	turnStartedAt time.Time
	ttsErrorCode  string
}

// normalizeConfirmPhrase lowercases, replaces punctuation/symbols with spaces,
// collapses whitespace, and trims edges without concatenating distinct words.
func normalizeConfirmPhrase(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := true
	for _, r := range strings.ToLower(s) {
		if unicode.IsPunct(r) || unicode.IsSymbol(r) || unicode.IsSpace(r) {
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}
		b.WriteRune(r)
		lastSpace = false
	}
	return strings.TrimSpace(b.String())
}

// classifyConfirmReply matches the entire normalized phrase against fixed sets.
// Prefix matches and ambiguous phrases return decisionUnknown.
func classifyConfirmReply(s string) confirmDecision {
	norm := normalizeConfirmPhrase(s)
	if norm == "" {
		return decisionUnknown
	}
	if _, ok := acceptPhrases[norm]; ok {
		return decisionAccept
	}
	if _, ok := rejectPhrases[norm]; ok {
		return decisionReject
	}
	return decisionUnknown
}
