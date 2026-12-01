package mlflow

import (
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// A user who is not a cluster-admin is told why MLflow cannot take sample
// data in words true for them (rc.2): not "Set it up first", which they
// cannot, and no MLflow link their page does not show. Who sets MLflow up
// is said only when it is not deployed; the other reasons are as they are.
func TestSamplesStatusForUserReason(t *testing.T) {
	for _, tc := range []struct{ reason, want string }{
		{"MLflow is not deployed. Set it up first.", "MLflow is not deployed on this cluster. A cluster-admin sets it up."},
		{mlflowNoStatusURLReason, "This MLflow reports no https address in its CR (status.url), which sample data needs: it is not supported on this MLflow release."},
		{"MLflow is not ready.", "MLflow is not ready."},
		{"MLflow is being deleted.", "MLflow is being deleted."},
		{"", ""},
	} {
		got := SamplesStatusForUser(&types.MLflowSamplesStatus{Project: "p", Reason: tc.reason, Samples: []types.SampleStatus{}})
		if got.Reason != tc.want {
			t.Errorf("%q: got %q, want %q", tc.reason, got.Reason, tc.want)
		}
		if UserSampleReason(tc.reason) != tc.want {
			t.Errorf("UserSampleReason(%q) = %q", tc.reason, UserSampleReason(tc.reason))
		}
	}
}
