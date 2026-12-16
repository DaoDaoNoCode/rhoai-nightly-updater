package cluster

import (
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
)

// useGitOpsProfile runs the test as the gitops profile's server does
// (pkg/api SetProfile): RHOAI's Subscription is read by its name only.
func useGitOpsProfile(t *testing.T) {
	rhoai.SetGitOpsProfile(true)
	t.Cleanup(func() { rhoai.SetGitOpsProfile(false) })
}
