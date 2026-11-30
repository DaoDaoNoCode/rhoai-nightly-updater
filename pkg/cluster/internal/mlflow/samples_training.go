package mlflow

import (
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// The training sample: experiment trainingExperiment with three runs (step
// metrics loss and accuracy, params learning_rate and epochs), and
// registered model trainingModel with two versions and the alias
// "champion". It is metadata only: no artifacts, so the model's Download
// and Serve actions have nothing to fetch. Both names are in the
// ServiceAccount's resourceNames (deploy/template.yaml).
const (
	TrainingExperiment = "nightly-sample-training"
	TrainingModel      = "nightly-sample-classifier"
	TrainingAlias      = "champion"
)

type mlflowRegisteredModel struct {
	Name string `json:"name"`
	// CreationTimestamp is set when the model is created; a model deleted
	// (a hard delete) and made again has another one.
	CreationTimestamp mlflowMillis `json:"creation_timestamp"`
	Tags              []mlflowTag  `json:"tags"`
	Aliases           []struct {
		Alias   string `json:"alias"`
		Version string `json:"version"`
	} `json:"aliases"`
}

func (m *mlflowRegisteredModel) marked(sample string) bool {
	for _, t := range m.Tags {
		if t.Key == SampleMarkerKey && t.Value == sample {
			return true
		}
	}
	return false
}

func (m *mlflowRegisteredModel) hasAlias(alias string) bool {
	for _, a := range m.Aliases {
		if a.Alias == alias {
			return true
		}
	}
	return false
}

// registeredModel returns the model, or nil when there is none
// (GetRegisteredModel: registeredmodels get, named; rules_base.py:659-662).
func (t *Target) registeredModel(name string) (*mlflowRegisteredModel, error) {
	var out struct {
		RegisteredModel mlflowRegisteredModel `json:"registered_model"`
	}
	err := t.api.sendJSON("GET", "/api/2.0/mlflow/registered-models/get", url.Values{"name": {name}}, nil, &out)
	if IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &out.RegisteredModel, nil
}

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

// sampleIdentity is a SampleStatus Identity: its parts ("key=value"), ""
// when a value is unknown.
func sampleIdentity(parts ...string) string {
	if slices.ContainsFunc(parts, func(p string) bool { return p == "" || strings.HasSuffix(p, "=") }) {
		return ""
	}
	return strings.Join(parts, ",")
}

func experimentMarked(e *mlflowExperiment, sample string) bool {
	v, ok := e.tag(SampleMarkerKey)
	return ok && v == sample
}

func trainingStatus(t *Target) types.SampleStatus {
	s := types.SampleStatus{}
	exp, err := t.experimentByName(TrainingExperiment)
	if err != nil {
		return statusFromError(s, err)
	}
	model, err := t.registeredModel(TrainingModel)
	if err != nil {
		return statusFromError(s, err)
	}
	switch {
	case exp != nil && !experimentMarked(exp, SampleTraining):
		s.State, s.Message, s.Actions = "foreign", foreignMessage("Experiment '"+TrainingExperiment+"'"), []string{}
		return s
	case model != nil && !model.marked(SampleTraining):
		s.State, s.Message, s.Actions = "foreign", foreignMessage("Registered model '"+TrainingModel+"'"), []string{}
		return s
	}
	if exp != nil && exp.active() {
		s.Link = t.ExperimentLink(exp.ExperimentID)
		if model != nil && exp.ExperimentID != "" && model.CreationTimestamp != "" {
			// A restored experiment keeps its ID; the registered model is
			// made again by an Add after a remove (a hard delete).
			s.Identity = sampleIdentity("experiment="+exp.ExperimentID, "model="+string(model.CreationTimestamp))
		}
	}
	switch {
	case exp == nil && model == nil:
		s.State, s.Actions = "absent", []string{"add"}
	case exp != nil && !exp.active() && model == nil:
		s.State, s.Actions = "removed", []string{"add"}
		s.Message = "Removed: the experiment is in MLflow's deleted view. Add restores it."
	case exp != nil && exp.active() && model != nil && model.hasAlias(TrainingAlias):
		s.State, s.Actions = "present", []string{"remove"}
	default:
		s.State, s.Actions = "partial", []string{"add", "remove"}
		if exp == nil || !exp.active() {
			s.Missing = append(s.Missing, "experiment")
		}
		if model == nil {
			s.Missing = append(s.Missing, "registered model")
		} else if !model.hasAlias(TrainingAlias) {
			s.Missing = append(s.Missing, "alias "+TrainingAlias)
		}
	}
	return s
}
