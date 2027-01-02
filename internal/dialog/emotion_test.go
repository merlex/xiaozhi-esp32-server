package dialog

import "testing"

func TestEmotionCatalog(t *testing.T) {
	names := EmotionNames()
	if len(names) != 21 {
		t.Fatalf("got %d canonical emotions, want 21", len(names))
	}
	for _, name := range names {
		if !IsValidEmotion(name) {
			t.Errorf("IsValidEmotion(%q) = false", name)
		}
		if EmotionEmoji(name) == "" {
			t.Errorf("EmotionEmoji(%q) is empty", name)
		}
	}
	if IsValidEmotion("unknown") || EmotionEmoji("unknown") != "" {
		t.Fatal("unknown emotion must not be valid")
	}
	if norm, ok := NormalizeEmotion("  Happy "); !ok || norm != "happy" {
		t.Fatalf("NormalizeEmotion = (%q, %v)", norm, ok)
	}
}

func TestExtractAndStripEmotion(t *testing.T) {
	cases := []struct {
		in       string
		wantEm   string
		wantOK   bool
		wantText string
	}{
		{"[emotion:happy] Привет!", "happy", true, "Привет!"},
		{"[EMOTION: Thinking] Думаю...", "thinking", true, "Думаю..."},
		{"[emotion:nonexistent] Привет", "neutral", true, "Привет"},
		{"[emotion:] Привет", "neutral", true, "Привет"},
		{"[emotion:happy]", "happy", true, ""},
		{"Отлично! 🙂", "happy", true, "Отлично! 🙂"},
		{"Привет без эмоций", "", false, "Привет без эмоций"},
		{"Сначала 🤔 потом 🙂", "thinking", true, "Сначала 🤔 потом 🙂"},
	}
	for _, tc := range cases {
		em, ok, stripped := ExtractEmotion(tc.in)
		if em != tc.wantEm || ok != tc.wantOK || stripped != tc.wantText {
			t.Errorf("ExtractEmotion(%q) = (%q, %v, %q), want (%q, %v, %q)",
				tc.in, em, ok, stripped, tc.wantEm, tc.wantOK, tc.wantText)
		}
	}
}
