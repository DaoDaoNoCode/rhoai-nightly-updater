package serving

import (
	"strings"
	"testing"
)

// A model retired from the catalog cannot be set up again once deleted, so
// the spec-change refusal never advises deleting it; other models keep
// that advice.
func TestSpecChangedRefusalKeepsARetiredModel(t *testing.T) {
	retired := specChangedRefusal("qwen3-1-7b", "proj", []string{"spec.model.uri"}, "Nothing was changed.")
	if strings.Contains(retired, "delete the model there and set it up again") || !strings.Contains(retired, "cannot be set up again") ||
		!strings.Contains(retired, "Set it up again on the Models tab") {
		t.Fatalf("retired: %s", retired)
	}
	current := specChangedRefusal("qwen35-0-8b", "proj", []string{"spec.model.uri"}, "Nothing was changed.")
	if !strings.Contains(current, "delete the model there and set it up again") {
		t.Fatalf("current: %s", current)
	}
}
