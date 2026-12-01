package mlflow

import (
	"errors"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// SampleStates are the samples of project as RunSamples finds them before
// an add or a remove, for a project recipe's step (internal/recipe): c is
// the signed-in user's client, whose token asks MLflow, and whose facts
// client reads the MLflow CR, as RunSamples reads them; no other read. Not
// Available, with the Reason, when MLflow cannot take samples now. The
// caller checked the project is one of the user's (the gate).
func SampleStates(c *kube.Client, project string) (*types.MLflowSamplesStatus, error) {
	u := c.SignedInUser()
	if u == nil {
		return nil, errors.New("there is no signed-in user's client to ask MLflow with")
	}
	t, why, err := sampleTarget(c, project, u.BearerToken())
	if err != nil {
		return nil, err
	}
	st := &types.MLflowSamplesStatus{Project: project, Samples: []types.SampleStatus{}}
	if t == nil {
		st.Reason, st.NotDeployed = why.reason, why.notDeployed
		if c.ProjectUser() {
			st.Reason = UserSampleReason(why.reason)
		}
		return st, nil
	}
	st.Available, st.MLflowURL = true, t.UI
	samples := mlflowSamples()
	for _, id := range SampleIDs {
		s := samples[id].status(t)
		s.ID, s.Name = id, mlflowSampleNames[id]
		st.Samples = append(st.Samples, s)
	}
	return st, nil
}
