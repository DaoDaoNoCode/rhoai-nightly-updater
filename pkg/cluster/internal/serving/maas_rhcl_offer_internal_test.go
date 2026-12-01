package serving

import (
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/envkit"
)

// Publish's refusals name Upgrade Connectivity Link exactly when the MaaS
// tab's check (the status read) offers it for the version Publish read;
// when that check did not decide for that version, they never name it.
func TestPublishRHCLNoUpgrade(t *testing.T) {
	// Installed, with a Subscription this tool may change (automatic
	// approval, the cluster's catalog namespace).
	automatic := envkit.OperatorState{CSV: "rhcl-operator.v1.4.3", CSVNS: "kuadrant-system", Version: "1.4.3", Sub: &envkit.OLMSubscription{}}
	automatic.Sub.Metadata.Namespace, automatic.Sub.Metadata.Name = "kuadrant-system", "kuadrant-operator"
	const unchecked = "This tool could not check now whether the MaaS tab offers the upgrade; open the MaaS tab to see."
	for _, tc := range []struct {
		name  string
		offer rhclUpgradeOffered
		want  string
	}{
		{"offered", rhclUpgradeOffered{checked: true, version: "1.4.3"}, ""},
		{"not offered", rhclUpgradeOffered{checked: true, version: "1.4.3", noUpgrade: "no 1.5 channel"}, "no 1.5 channel"},
		{"not checked", rhclUpgradeOffered{}, unchecked},
		{"another version", rhclUpgradeOffered{checked: true, version: "1.4.0"}, unchecked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := publishRHCLNoUpgrade(tc.offer, automatic); got != tc.want {
				t.Fatalf("publishRHCLNoUpgrade = %q, want %q", got, tc.want)
			}
		})
	}
	// Without a status decision, the pure part of the check still says why.
	manual := automatic
	manual.Sub = &envkit.OLMSubscription{}
	*manual.Sub = *automatic.Sub
	manual.Sub.Spec.InstallPlanApproval = "Manual"
	if got := publishRHCLNoUpgrade(rhclUpgradeOffered{}, manual); got != rhclUpgradeRefusal(manual) || got == "" {
		t.Fatalf("publishRHCLNoUpgrade = %q", got)
	}
}
