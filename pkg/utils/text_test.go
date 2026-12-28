package utils

import (
	"errors"
	"strings"
	"testing"
)

func TestNormalizeSeverity(t *testing.T) {
	cases := map[string]string{
		"critical": "critical",
		"  HIGH ":  "high",
		"Medium":   "medium",
		"low":      "low",
		"":         "medium",
		"unknown":  "medium",
		"PAGE":     "medium",
	}
	for in, want := range cases {
		if got := NormalizeSeverity(in); got != want {
			t.Errorf("NormalizeSeverity(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestExtractJSONObject_NestedAndStrings(t *testing.T) {
	in := `prefix {"a":"with } brace","b":{"c":1}} suffix`
	got := ExtractJSONObject(in)
	if !strings.HasPrefix(got, `{"a"`) || !strings.HasSuffix(got, `}}`) {
		t.Fatalf("bad extract: %q", got)
	}
}

func TestExtractJSONObject_NoBrace(t *testing.T) {
	if got := ExtractJSONObject("no json here"); got != "" {
		t.Fatalf("want empty, got %q", got)
	}
}

func TestExtractJSONObject_Unbalanced(t *testing.T) {
	if got := ExtractJSONObject(`{"a":1`); got != "" {
		t.Fatalf("unbalanced should yield empty, got %q", got)
	}
}

func TestExtractJSONObject_EscapedQuoteInString(t *testing.T) {
	in := `{"a":"he said \"hi}\" then left"}`
	got := ExtractJSONObject(in)
	if got != in {
		t.Fatalf("escape handling broke: %q", got)
	}
}

func TestOneLine(t *testing.T) {
	if got := OneLine("hello\nworld\r!", 0); got != "hello world !" {
		t.Fatalf("newline collapse: %q", got)
	}
	if got := OneLine("abcdef", 3); got != "abc…" {
		t.Fatalf("truncation: %q", got)
	}
	if got := OneLine("abc", 10); got != "abc" {
		t.Fatalf("no-op: %q", got)
	}
}

func TestValidTextAndFirstBytes(t *testing.T) {
	if got := ValidText("caf\xe9 \x00 ok é"); got != "caf\uFFFD \uFFFD ok é" {
		t.Errorf("valid text = %q", got)
	}
	for limit, want := range map[int]string{0: "", 1: "a", 2: "a", 3: "aé", 9: "aéb"} {
		if got := FirstBytes("aéb", limit); got != want {
			t.Errorf("the first %d bytes are %q, want %q", limit, got, want)
		}
	}
	err := SafeError(errors.New("answer \xff\x00"))
	if err.Error() != "answer \uFFFD\uFFFD" {
		t.Errorf("a safe error = %q", err)
	}
}
