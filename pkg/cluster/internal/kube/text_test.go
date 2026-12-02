package kube

import (
	"strings"
	"testing"
)

func TestSentence(t *testing.T) {
	for in, want := range map[string]string{
		"the supported version line is v1.5.x":  "the supported version line is v1.5.x.",
		"the supported version line is v1.5.x.": "the supported version line is v1.5.x.",
		"Done!":                                 "Done!",
		"Really?":                               "Really?",
		"cut here...":                           "cut here...",
		"  spaced  ":                            "spaced.",
		"":                                      "",
	} {
		if got := Sentence(in); got != want {
			t.Errorf("Sentence(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTruncateAtWord(t *testing.T) {
	if got := TruncateAtWord("short text", 50); got != "short text" {
		t.Fatalf("short: %q", got)
	}
	msg := "DSCI PersesAvailable is not available (MetricsAndTracesNotConfigured: Metrics and traces not configured)"
	got := TruncateAtWord(msg, 50)
	body := strings.TrimSuffix(got, "...")
	if body == got || !strings.HasPrefix(msg, body) || len([]rune(body)) > 50 {
		t.Fatalf("cut = %q", got)
	}
	// It ends at a whole word: the next character of the message is a space.
	if next := msg[len(body):]; !strings.HasPrefix(next, " ") {
		t.Fatalf("cut mid-word: %q (next %q)", got, next)
	}
	// One long word: cut at the limit.
	if got := TruncateAtWord(strings.Repeat("a", 80), 50); got != strings.Repeat("a", 50)+"..." {
		t.Fatalf("long word: %q", got)
	}
}
