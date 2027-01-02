package dialog

import (
	"regexp"
	"strings"
	"unicode"
)

var (
	mdImageRe          = regexp.MustCompile(`!\[([^\]]*)\]\([^)]*\)`)
	mdLinkRe           = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	mdHeadingRe        = regexp.MustCompile(`(?m)^\s{0,3}#{1,6}\s*`)
	mdListRe           = regexp.MustCompile(`(?m)^\s*(?:[-*+•●▪◦]|\d+[.)])\s+`)
	mdCodeBlockRe      = regexp.MustCompile("(?s)```[^\n]*\n?(.*?)```")
	mdBoldStarRe       = regexp.MustCompile(`\*\*([^*\n]+)\*\*`)
	mdBoldUnderRe      = regexp.MustCompile(`__([^_\n]+)__`)
	actionStarRe       = regexp.MustCompile(`\*([^*\n]+)\*`)
	parentheticalRe    = regexp.MustCompile(`\(([^()]*)\)|\[([^\[\]]*)\]`)
	multiSpaceRe       = regexp.MustCompile(`\s+`)
	spaceBeforePunctRe = regexp.MustCompile(`\s+([,.;:!?…])`)
	remainingMDChars   = strings.NewReplacer("*", " ", "`", "", "#", "", "~", "", "_", " ")
)

// stageDirectionMarkers are lowercase prefixes/words that identify
// parenthetical stage directions such as "(улыбается)" or "(smiles)".
var stageDirectionMarkers = []string{
	"улыб", "смеё", "смеет", "смеют", "смеясь", "смех", "смешок", "смешлив",
	"хихик", "вздох", "вздых", "подмиг", "кива", "кивн", "пожима", "пожал",
	"шепч", "шёпот", "шепот", "зева", "зевн", "грустн", "весел", "весёл",
	"радостн", "задумчив", "игрив", "шутлив", "смущ", "ухмыл", "хмур",
	"удивл", "испуг", "smil", "laugh", "sigh", "wink", "nod", "giggl",
	"chuckl", "grin", "whisper", "shrug", "gasp",
}

// CleanForTTS turns model output into plain speakable text:
// strips emoji, markdown formatting, list markers, asterisk-wrapped stage
// directions and short parenthetical action/emotion notes. Returns "" when the
// text has no speakable letters or digits left.
func CleanForTTS(text string) string {
	if strings.TrimSpace(text) == "" {
		return ""
	}
	s := StripEmotionTags(text)
	s = mdImageRe.ReplaceAllString(s, "$1")
	s = mdLinkRe.ReplaceAllString(s, "$1")
	s = mdHeadingRe.ReplaceAllString(s, "")
	s = mdListRe.ReplaceAllString(s, "")
	s = mdCodeBlockRe.ReplaceAllString(s, "$1")
	s = mdBoldStarRe.ReplaceAllString(s, "$1")
	s = mdBoldUnderRe.ReplaceAllString(s, "$1")
	// "*улыбается*" / "*smiles*" stage directions are removed entirely.
	s = actionStarRe.ReplaceAllString(s, "")
	s = parentheticalRe.ReplaceAllStringFunc(s, func(m string) string {
		inner := strings.TrimSpace(strings.Trim(m, "()[]"))
		if looksLikeStageDirection(inner) {
			return ""
		}
		return m
	})

	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if stripRune(r) {
			continue
		}
		b.WriteRune(r)
	}
	s = b.String()
	s = remainingMDChars.Replace(s)
	s = multiSpaceRe.ReplaceAllString(s, " ")
	s = strings.TrimSpace(s)
	s = spaceBeforePunctRe.ReplaceAllString(s, "$1")
	if !hasSpeakable(s) {
		return ""
	}
	return s
}

func looksLikeStageDirection(content string) bool {
	c := strings.ToLower(strings.TrimSpace(content))
	if c == "" || len([]rune(c)) > 40 {
		return false
	}
	if len(strings.Fields(c)) > 5 {
		return false
	}
	for _, m := range stageDirectionMarkers {
		if strings.Contains(c, m) {
			return true
		}
	}
	return false
}

func hasSpeakable(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

// stripRune reports whether r is an emoji, variation selector, zero-width or
// other decoration that should not be sent to TTS.
func stripRune(r rune) bool {
	switch {
	case r == 0x200D, r == 0x20E3, r == 0xFEFF:
		return true
	case r >= 0xFE00 && r <= 0xFE0F: // variation selectors
		return true
	case r >= 0xE0100 && r <= 0xE01EF: // variation selectors supplement
		return true
	case r >= 0x200B && r <= 0x200F: // zero-width & direction marks
		return true
	case r >= 0x202A && r <= 0x202E:
		return true
	case r >= 0x2060 && r <= 0x2064:
		return true
	case r >= 0x2190 && r <= 0x21FF: // arrows
		return true
	case r >= 0x2300 && r <= 0x23FF: // misc technical (watch, hourglass, media)
		return true
	case r >= 0x2600 && r <= 0x27BF: // misc symbols & dingbats
		return true
	case r >= 0x2B00 && r <= 0x2BFF: // stars, arrows
		return true
	case r >= 0x1F000 && r <= 0x1FAFF: // emoji, pictographs, flags, skin tones
		return true
	case r == 0x00A9, r == 0x00AE, r == 0x2122, r == 0x3030, r == 0x303D, r == 0x3297, r == 0x3299:
		return true
	}
	return false
}
