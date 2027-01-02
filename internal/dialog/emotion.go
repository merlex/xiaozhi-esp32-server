package dialog

import (
	"regexp"
	"strings"
)

// Canonical emotions match managed_components/78__xiaozhi-fonts/include/noto_emoji.h.
type emotionEntry struct {
	name  string
	emoji string
}

var canonicalEmotions = []emotionEntry{
	{"neutral", "\xf0\x9f\x98\xb6"},
	{"happy", "\xf0\x9f\x99\x82"},
	{"laughing", "\xf0\x9f\x98\x86"},
	{"funny", "\xf0\x9f\x98\x82"},
	{"sad", "\xf0\x9f\x98\x94"},
	{"angry", "\xf0\x9f\x98\xa0"},
	{"crying", "\xf0\x9f\x98\xad"},
	{"loving", "\xf0\x9f\x98\x8d"},
	{"embarrassed", "\xf0\x9f\x98\xb3"},
	{"surprised", "\xf0\x9f\x98\xaf"},
	{"shocked", "\xf0\x9f\x98\xb1"},
	{"thinking", "\xf0\x9f\xa4\x94"},
	{"winking", "\xf0\x9f\x98\x89"},
	{"cool", "\xf0\x9f\x98\x8e"},
	{"relaxed", "\xf0\x9f\x98\x8c"},
	{"delicious", "\xf0\x9f\xa4\xa4"},
	{"kissy", "\xf0\x9f\x98\x98"},
	{"confident", "\xf0\x9f\x98\x8f"},
	{"sleepy", "\xf0\x9f\x98\xb4"},
	{"silly", "\xf0\x9f\x98\x9c"},
	{"confused", "\xf0\x9f\x99\x84"},
}

var (
	emotionToEmoji = func() map[string]string {
		m := make(map[string]string, len(canonicalEmotions))
		for _, e := range canonicalEmotions {
			m[e.name] = e.emoji
		}
		return m
	}()
	emojiToEmotion = func() map[string]string {
		m := make(map[string]string, len(canonicalEmotions))
		for _, e := range canonicalEmotions {
			m[e.emoji] = e.name
		}
		return m
	}()
	emotionTagRe        = regexp.MustCompile(`(?i)\[emotion\s*:\s*([a-z0-9_-]*)\s*\]`)
	emotionMultiSpaceRe = regexp.MustCompile(`[ \t]{2,}`)
)

// EmotionNames returns a copy of the 21 canonical emotion names.
func EmotionNames() []string {
	out := make([]string, len(canonicalEmotions))
	for i, e := range canonicalEmotions {
		out[i] = e.name
	}
	return out
}

// IsValidEmotion reports whether name is one of the 21 canonical emotions.
func IsValidEmotion(name string) bool {
	_, ok := emotionToEmoji[strings.ToLower(strings.TrimSpace(name))]
	return ok
}

// NormalizeEmotion lowercases and trims name, returning it only if valid.
func NormalizeEmotion(name string) (string, bool) {
	n := strings.ToLower(strings.TrimSpace(name))
	if _, ok := emotionToEmoji[n]; ok {
		return n, true
	}
	return "", false
}

// EmotionEmoji returns the canonical UTF-8 emoji for name, or empty string if unknown.
func EmotionEmoji(name string) string {
	return emotionToEmoji[strings.ToLower(strings.TrimSpace(name))]
}

// EmotionSystemInstruction is appended to the LLM system messages when chat.emotions.enabled is true.
const EmotionSystemInstruction = "Always prefix your reply with one emotion tag from this list: [emotion:neutral], [emotion:happy], [emotion:laughing], [emotion:funny], [emotion:sad], [emotion:angry], [emotion:crying], [emotion:loving], [emotion:embarrassed], [emotion:surprised], [emotion:shocked], [emotion:thinking], [emotion:winking], [emotion:cool], [emotion:relaxed], [emotion:delicious], [emotion:kissy], [emotion:confident], [emotion:sleepy], [emotion:silly], [emotion:confused]. This overrides any instruction prohibiting emotion notes; keep the rest of the reply plain speakable text without emojis or markdown."

// StripEmotionTags removes all [emotion:...] tags from s and collapses duplicate horizontal whitespace.
func StripEmotionTags(s string) string {
	if !strings.Contains(strings.ToLower(s), "[emotion") {
		return s
	}
	out := emotionTagRe.ReplaceAllString(s, " ")
	out = emotionMultiSpaceRe.ReplaceAllString(out, " ")
	return strings.TrimSpace(out)
}

// ExtractEmotion extracts the first emotion from an [emotion:<name>] tag or a canonical Unicode emoji.
// If an [emotion:<name>] tag is present with an unknown name, it returns ("neutral", true, stripped).
// If no tag or canonical emoji is found, it returns ("", false, stripped).
func ExtractEmotion(s string) (emotion string, found bool, stripped string) {
	stripped = StripEmotionTags(s)

	if m := emotionTagRe.FindStringSubmatch(s); len(m) == 2 {
		if norm, ok := NormalizeEmotion(m[1]); ok {
			return norm, true, stripped
		}
		return "neutral", true, stripped
	}

	bestIdx := -1
	bestName := ""
	for emoji, name := range emojiToEmotion {
		if idx := strings.Index(s, emoji); idx >= 0 && (bestIdx == -1 || idx < bestIdx) {
			bestIdx = idx
			bestName = name
		}
	}
	if bestName != "" {
		return bestName, true, stripped
	}
	return "", false, stripped
}
