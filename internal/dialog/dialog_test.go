package dialog

import (
	"reflect"
	"testing"
)

func TestSplitterEnglish(t *testing.T) {
	s := NewSplitter()
	got := s.Feed("Hello world. How are you? ")
	want := []string{"Hello world.", "How are you?"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v want %#v", got, want)
	}
	if rem := s.Flush(); rem != "" {
		t.Fatalf("unexpected remainder %q", rem)
	}
}

func TestSplitterStreamingAndFlush(t *testing.T) {
	s := NewSplitter()
	if got := s.Feed("Привет, как дел"); len(got) != 0 {
		t.Fatalf("unexpected sentences: %#v", got)
	}
	got := s.Feed("а? Отлично! Ещё текст")
	want := []string{"Привет, как дела?", "Отлично!"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v want %#v", got, want)
	}
	if rem := s.Flush(); rem != "Ещё текст" {
		t.Fatalf("remainder %q", rem)
	}
	if rem := s.Flush(); rem != "" {
		t.Fatalf("second flush must be empty, got %q", rem)
	}
}

func TestSplitterChinese(t *testing.T) {
	s := NewSplitter()
	got := s.Feed("你好。今天天气不错！")
	want := []string{"你好。", "今天天气不错！"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v want %#v", got, want)
	}
}

func TestSplitterMaxLen(t *testing.T) {
	s := NewSplitter()
	long := ""
	for i := 0; i < 200; i++ {
		long += "a"
	}
	got := s.Feed(long)
	if len(got) != 1 || len(got[0]) != 160 {
		t.Fatalf("expected one 160-char chunk, got %#v", got)
	}
	if rem := s.Flush(); len(rem) != 40 {
		t.Fatalf("remainder len = %d, want 40", len(rem))
	}
}

func TestHistoryStoreAndWindow(t *testing.T) {
	dir := t.TempDir()
	st := NewStore(dir)
	if got := st.Load("dev:1"); len(got) != 0 {
		t.Fatalf("expected empty history, got %#v", got)
	}
	msgs := []Message{
		{Role: "user", Content: "one"},
		{Role: "assistant", Content: "two"},
		{Role: "user", Content: "three"},
	}
	if err := st.Append("dev:1", msgs...); err != nil {
		t.Fatal(err)
	}
	if err := st.Append("dev:1", Message{Role: "assistant", Content: "four"}); err != nil {
		t.Fatal(err)
	}
	got := st.Load("dev:1")
	if len(got) != 4 || got[0].Content != "one" || got[3].Content != "four" {
		t.Fatalf("loaded %#v", got)
	}
	if got[0].TS == 0 {
		t.Fatal("timestamp not set")
	}

	w := Window(got, 2, 0)
	if len(w) != 2 || w[0].Content != "three" || w[1].Content != "four" {
		t.Fatalf("window by count: %#v", w)
	}
	w = Window(got, 0, 7) // "four"(4) + "three"(5) = 9 > 7
	if len(w) != 1 || w[0].Content != "four" {
		t.Fatalf("window by chars: %#v", w)
	}
	if got := Window(nil, 5, 5); got != nil {
		t.Fatalf("nil window = %#v", got)
	}
}

func TestSanitizeDeviceID(t *testing.T) {
	cases := map[string]string{
		"aa:bb:cc": "aa_bb_cc",
		"":         "unknown",
		"..":       "unknown",
		"dev-1_2":  "dev-1_2",
	}
	for in, want := range cases {
		if got := SanitizeDeviceID(in); got != want {
			t.Errorf("SanitizeDeviceID(%q) = %q, want %q", in, got, want)
		}
	}
}
