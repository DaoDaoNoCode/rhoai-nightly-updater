package mlflow

import (
	"encoding/json"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// MLflow sends a creation timestamp as a JSON number (or, from protobuf
// JSON, a string); one that is absent, zero or of another shape leaves the
// object without a known identity, which a project recipe's Clean up never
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
		var s types.SampleStatus
		setParts(&s, map[string]string{"created": string(srv.CreationTimestamp)})
		if s.Identity != tc.want {
			t.Errorf("%s: identity %q, want %q", tc.body, s.Identity, tc.want)
		}
	}
	var s types.SampleStatus
	setParts(&s, map[string]string{"model": "1700000000000", "experiment": "7"})
	if s.Identity != "experiment=7,model=1700000000000" {
		t.Errorf("identity %q", s.Identity)
	}
}

// Each object is checked on its own against the recorded identity: what
// is left after a Clean up removed part of a sample is still the run's; an
// object made again since (another creation time, or one the run did not
// have) makes the whole sample another one; an unknown value or a missing
// record cannot be told.
func TestSampleAsAdded(t *testing.T) {
	const recorded = "experiment=7,model=1700000000000"
	for _, tc := range []struct {
		name          string
		parts         map[string]string
		recorded      string
		same, changed bool
	}{
		{"both, as added", map[string]string{"experiment": "7", "model": "1700000000000"}, recorded, true, false},
		{"the experiment left after the model's delete", map[string]string{"experiment": "7"}, recorded, true, false},
		{"the model made again", map[string]string{"experiment": "7", "model": "1800000000000"}, recorded, false, true},
		{"a model the run did not make", map[string]string{"experiment": "7", "model": "1800000000000"}, "experiment=7", false, true},
		{"a creation time MLflow does not report", map[string]string{"experiment": "7", "model": ""}, recorded, false, false},
		{"a run recorded without identities", map[string]string{"experiment": "7"}, "", false, false},
		{"nothing there", nil, recorded, false, false},
	} {
		same, changed := AsAdded(types.SampleStatus{Parts: tc.parts}, tc.recorded)
		if same != tc.same || changed != tc.changed {
			t.Errorf("%s: same %v changed %v", tc.name, same, changed)
		}
	}
}
