package cluster

import "github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"

// The server's profile as the RHOAI readers need it (internal/rhoai), under
// the names pkg/api uses.

// SetGitOpsProfile is rhoai.SetGitOpsProfile.
func SetGitOpsProfile(on bool) {
	rhoai.SetGitOpsProfile(on)
}
