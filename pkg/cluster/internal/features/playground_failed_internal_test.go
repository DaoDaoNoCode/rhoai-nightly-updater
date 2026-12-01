package features

import (
	"strings"
	"testing"
)

// A failed playground's advice follows who owns it: this tool's offers
// Delete and Set up here; someone else's, which this tool neither deletes
// nor sets up, points to the dashboard's Gen AI studio.
func TestFailedPlaygroundAdviceFollowsOwnership(t *testing.T) {
	failed := &GenAIServer{Name: "lsd-genai-playground", Phase: "Failed"}
	if s := playgroundItem("dev", failed, true); !s.TerminalError || !strings.Contains(s.Message, "delete it and set it up again") {
		t.Fatalf("owned: %+v", s)
	}
	s := playgroundItem("dev", failed, false)
	if !s.TerminalError || strings.Contains(s.Message, "set it up again") || !strings.Contains(s.Message, "Gen AI studio") {
		t.Fatalf("foreign: %+v", s)
	}
}
