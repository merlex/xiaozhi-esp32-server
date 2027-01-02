package dialog

import "testing"

func TestCleanForTTSEmoji(t *testing.T) {
	cases := map[string]string{
		"Привет! 😄 Чем могу помочь?":            "Привет! Чем могу помочь?",
		"Спокойной ночи! 😴":                     "Спокойной ночи!",
		"Звучит загадочно... 😏 Что-то смешное?": "Звучит загадочно... Что-то смешное?",
		"Хай и спин! 👋🧘‍♂️":                     "Хай и спин!",
		"Тихо-тихо! 😶‍🌫️":                       "Тихо-тихо!",
		"Ого 😲":                                 "Ого",
		"🇷🇺 Привет 👨‍👩‍👧‍👦":                     "Привет",
		"Готово ✅ и ок 👌":                       "Готово и ок",
		"Смайл 😄😴😏":                             "Смайл",
	}
	for in, want := range cases {
		if got := CleanForTTS(in); got != want {
			t.Errorf("CleanForTTS(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCleanForTTSMarkdown(t *testing.T) {
	cases := map[string]string{
		"Вы имеете в виду **ревьюера** (проверяющего)?": "Вы имеете в виду ревьюера (проверяющего)?",
		"## Заголовок\nТекст":                           "Заголовок Текст",
		"- первый\n- второй":                            "первый второй",
		"*   **Х** — может, «хм»?\n*   **СП** — Питер?": "Х — может, «хм»? СП — Питер?",
		"1. один\n2) два":                               "один два",
		"Смотри [тут](https://example.com)":             "Смотри тут",
		"Картинка ![кот](https://example.com/cat.png)":  "Картинка кот",
		"Запусти `make build`":                          "Запусти make build",
		"```sh\nmake test\n```":                         "make test",
		"__важно__ и ~~старое~~":                        "важно и старое",
	}
	for in, want := range cases {
		if got := CleanForTTS(in); got != want {
			t.Errorf("CleanForTTS(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCleanForTTSStageDirections(t *testing.T) {
	cases := map[string]string{
		"Привет! *улыбается* Как дела?":       "Привет! Как дела?",
		"Конечно (улыбается)! Сейчас помогу.": "Конечно! Сейчас помогу.",
		"Хорошо (smiles)":            "Хорошо",
		"Ответ: (2 плюс 2) — четыре": "Ответ: (2 плюс 2) — четыре",
		"Он сказал (по-моему) верно": "Он сказал (по-моему) верно",
		"[вздыхает] Ладно":           "Ладно",
		"*смеётся* Отлично!":         "Отлично!",
	}
	for in, want := range cases {
		if got := CleanForTTS(in); got != want {
			t.Errorf("CleanForTTS(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCleanForTTSWhitespaceAndEmpty(t *testing.T) {
	if got := CleanForTTS("  Привет ,   как   дела ?  "); got != "Привет, как дела?" {
		t.Errorf("whitespace cleanup = %q", got)
	}
	for _, in := range []string{"", "   ", "😄😴👋", "!!! 😄", "*улыбается*", "(смеётся)"} {
		if got := CleanForTTS(in); got != "" {
			t.Errorf("CleanForTTS(%q) = %q, want empty", in, got)
		}
	}
	// Regular Russian punctuation and quotes must survive.
	if got := CleanForTTS("«Привет», — сказал он… Всё хорошо!"); got != "«Привет», — сказал он… Всё хорошо!" {
		t.Errorf("punctuation changed: %q", got)
	}
}

func TestCleanForTTSEmotionTags(t *testing.T) {
	if got := CleanForTTS("[emotion:happy] Привет!"); got != "Привет!" {
		t.Errorf("CleanForTTS emotion tag = %q", got)
	}
	if got := CleanForTTS("[emotion:happy]"); got != "" {
		t.Errorf("CleanForTTS emotion-only = %q, want empty", got)
	}
}
