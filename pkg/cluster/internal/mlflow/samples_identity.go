package mlflow

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// Sample identities: what tells a sample's objects from ones made again
// since under the same names (types.SampleStatus Parts and Identity). A
// project recipe run records the Identity of each sample it added; its
// Clean up removes an object of the sample only while it is still that
// one (AsAdded, then RunSamples with Expect, which reads each object again
// right before its delete). MLflow has no conditional delete: between that
// read and the delete by name (the registered model, the MCP server, the
// skill) someone could delete the object and make another of that name,
// which the delete would then remove. The experiment is deleted by its
// recorded ID, which no other experiment gets, right after a read that
// finds it active and no registered model of the sample's name (an Add
// that reused the experiment since makes one); an Add between that read
// and the delete (one request) would still have its experiment deleted
// (soft: Add restores it). The MCP server is read again right before its
// version's change and right before its delete.

// mlflowMillis is an MLflow timestamp in milliseconds, sent as a JSON
// number or string; "" when absent or of another shape.
type mlflowMillis string

func (m *mlflowMillis) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if n, err := strconv.ParseInt(s, 10, 64); err != nil || n <= 0 {
		*m = ""
		return nil
	}
	*m = mlflowMillis(s)
	return nil
}

// setParts sets s's Parts and its Identity ("" when a part's value is
// unknown, or there is none).
func setParts(s *types.SampleStatus, parts map[string]string) {
	s.Parts, s.Identity = parts, ""
	var out []string
	for _, k := range slices.Sorted(maps.Keys(parts)) {
		if parts[k] == "" {
			return
		}
		out = append(out, k+"="+parts[k])
	}
	s.Identity = strings.Join(out, ",")
}

// parseIdentity is an Identity's parts.
func parseIdentity(identity string) map[string]string {
	out := map[string]string{}
	for p := range strings.SplitSeq(identity, ",") {
		if k, v, ok := strings.Cut(p, "="); ok && k != "" && v != "" {
			out[k] = v
		}
	}
	return out
}

// creationParts are the Parts whose value is a creation time (ms).
var creationParts = []string{"model", "created"}

// CreatedSince reports whether s was made at since or later: it has a
// creation time, and each of its creation times (MLflow's clock) is not
// before since. A sample with no creation time, or one made earlier (by
// someone else before an Add that then found it there), is not.
func CreatedSince(s types.SampleStatus, since time.Time) bool {
	seen := false
	for _, k := range creationParts {
		v, ok := s.Parts[k]
		if !ok {
			continue
		}
		ms, err := strconv.ParseInt(v, 10, 64)
		if err != nil || ms < since.UnixMilli() {
			return false
		}
		seen = true
	}
	return seen
}

// AsAdded tells whether what is there of sample s (its Parts) is still
// what a run added (recorded, the Identity the run recorded): same, every
// object there is one the run made (a Clean up removes them); changed, an
// object there is another one (the sample was added again since: nothing
// of it is removed). Neither: it cannot be told (no recorded identity, an
// object whose creation time MLflow does not report, or none there).
func AsAdded(s types.SampleStatus, recorded string) (same, changed bool) {
	want := parseIdentity(recorded)
	unknown := len(want) == 0 || len(s.Parts) == 0
	for k, v := range s.Parts {
		switch {
		case v == "":
			unknown = true
		case want[k] != v && len(want) > 0:
			changed = true
		}
	}
	return !changed && !unknown, changed
}

// changedSince refuses an object that is not the one recorded.
func changedSince(what string) error {
	return &sampleRefusal{what + " is not the one this run added (it was made again since), so it is left unchanged."}
}

// removeTrainingAs removes what is left of the training sample that is
// still the run's: the registered model while its creation time is the
// recorded one (read right before its delete by name), and the experiment
// by its recorded ID while it is active and the tool's. A model of another
// creation time means the sample was added again since (a restored
// experiment keeps its ID): nothing is removed. Each object goes on its
// own, so a retry after one was removed removes the other.
func removeTrainingAs(t *Target, log func(string), want map[string]string) (string, error) {
	exp, model, err := t.trainingObjects()
	if err != nil {
		return "", err
	}
	if model != nil && (want["model"] == "" || string(model.CreationTimestamp) != want["model"]) {
		return "", changedSince("Registered model '" + TrainingModel + "'")
	}
	if exp != nil && exp.active() && exp.ExperimentID != want["experiment"] {
		return "", changedSince("Experiment '" + TrainingExperiment + "'")
	}
	removed := false
	if model != nil {
		if err := t.api.sendJSON("DELETE", "/api/2.0/mlflow/registered-models/delete", nil, map[string]any{"name": TrainingModel}, nil); err != nil && !IsNotFound(err) {
			return "", err
		}
		log("Deleted registered model '" + TrainingModel + "'")
		removed = true
	}
	if exp != nil && exp.active() {
		// Read both again right before the experiment's delete: an Add
		// since the model's delete restores no experiment (it is active)
		// but makes a new registered model, which makes the experiment the
		// new sample's.
		exp, model, err = t.trainingObjects()
		switch {
		case err != nil:
			return "", err
		case model != nil:
			return "", changedSince("Registered model '" + TrainingModel + "'")
		case exp == nil || !exp.active():
			return removedOrNothing(removed), nil
		case exp.ExperimentID != want["experiment"]:
			return "", changedSince("Experiment '" + TrainingExperiment + "'")
		}
		if err := t.api.sendJSON("POST", "/api/2.0/mlflow/experiments/delete", nil, map[string]any{"experiment_id": want["experiment"]}, nil); err != nil && !IsNotFound(err) {
			return "", err
		}
		log("Deleted experiment '" + TrainingExperiment + "' (MLflow keeps it in its deleted view until garbage collection)")
		removed = true
	}
	return removedOrNothing(removed), nil
}

// removedOrNothing is a remove's result: whether it removed anything.
func removedOrNothing(removed bool) string {
	if removed {
		return "removed"
	}
	return "nothing to remove"
}

// registryAsAdded reads the registry entry at path again and reports
// whether it is there and still the recorded one (its creation time).
func (t *Target) registryAsAdded(path, sample, what string, want map[string]string) (bool, error) {
	var e struct {
		Tags              map[string]string `json:"tags"`
		CreationTimestamp mlflowMillis      `json:"creation_timestamp"`
	}
	found, supported, err := t.registryEntry(path, &e)
	switch {
	case err != nil:
		return false, err
	case !supported || !found:
		return false, nil
	case e.Tags[SampleMarkerKey] != sample:
		return false, &sampleRefusal{foreignMessage(what)}
	case want["created"] == "" || string(e.CreationTimestamp) != want["created"]:
		return false, changedSince(what)
	}
	return true, nil
}

// removeMCPAs is removeMCP of the server only while it is the recorded
// one, read again right before each of its writes.
func removeMCPAs(t *Target, log func(string), want map[string]string) (string, error) {
	what := "MCP server '" + MCPSampleName + "'"
	if ok, err := t.registryAsAdded(mcpServerPath(""), SampleMCPServer, what, want); err != nil || !ok {
		return "nothing to remove", err
	}
	var ver struct {
		Status string `json:"status"`
	}
	err := t.api.sendJSON("GET", mcpServerPath("/versions/"+MCPSampleVersion), nil, nil, &ver)
	if err != nil && !IsNotFound(err) {
		return "", err
	}
	if err == nil && ver.Status == "active" {
		// The server read again right before the version's change: one
		// made again since the first read keeps its version as it is.
		if ok, err := t.registryAsAdded(mcpServerPath(""), SampleMCPServer, what, want); err != nil || !ok {
			return "nothing to remove", err
		}
		if err := t.api.sendJSON("PATCH", mcpServerPath("/versions/"+MCPSampleVersion), nil, map[string]string{"status": "deprecated"}, nil); err != nil {
			return "", err
		}
		log("Deprecated version " + MCPSampleVersion)
	}
	if ok, err := t.registryAsAdded(mcpServerPath(""), SampleMCPServer, what, want); err != nil || !ok {
		return "nothing to remove", err
	}
	if err := t.api.sendJSON("DELETE", mcpServerPath(""), nil, nil, nil); err != nil && !IsNotFound(err) {
		return "", err
	}
	log("Deleted MCP server '" + MCPSampleName + "'")
	return "removed", nil
}

// removeSkillAs is removeSkill of the skill only while it is the recorded
// one, read again right before its delete.
func removeSkillAs(t *Target, log func(string), want map[string]string) (string, error) {
	if ok, err := t.registryAsAdded(skillPath(""), SampleSkill, "Skill '"+SkillSampleName+"'", want); err != nil || !ok {
		return "nothing to remove", err
	}
	if err := t.api.sendJSON("DELETE", skillPath(""), nil, nil, nil); err != nil && !IsNotFound(err) {
		return "", err
	}
	log(fmt.Sprintf("Deleted skill '%s'", SkillSampleName))
	return "removed", nil
}
