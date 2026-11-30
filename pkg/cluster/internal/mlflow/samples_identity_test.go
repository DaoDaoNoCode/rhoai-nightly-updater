package mlflow

import (
	"encoding/json"
	"testing"
)

// MLflow sends a creation timestamp as a JSON number (or, from protobuf
// JSON, a string); one that is absent, zero or of another shape leaves the
// sample without an identity, which a project recipe's Clean up never
// removes by.
func TestSampleIdentityFromCreationTimestamps(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{`{"creation_timestamp": 1700000000000}`, "created=1700000000000"},
		{`{"creation_timestamp": "1700000000000"}`, "created=1700000000000"},
		{`{"creation_timestamp": null}`, ""},
		{`{"creation_timestamp": 0}`, ""},
		{`{"creation_timestamp": "soon"}`, ""},
		{`{}`, ""},
	} {
		var srv mcpServer
		if err := json.Unmarshal([]byte(tc.body), &srv); err != nil {
			t.Fatalf("%s: %v", tc.body, err)
		}
		if got := registryIdentity(srv.CreationTimestamp); got != tc.want {
			t.Errorf("%s: identity %q, want %q", tc.body, got, tc.want)
		}
	}
	if got := sampleIdentity("experiment=7", "model="); got != "" {
		t.Errorf("an identity with an unknown part: %q", got)
	}
	if got := sampleIdentity("experiment=7", "model=1700000000000"); got != "experiment=7,model=1700000000000" {
		t.Errorf("identity %q", got)
	}
}
