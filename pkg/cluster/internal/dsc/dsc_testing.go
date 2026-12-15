package dsc

import (
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
)

// Test hooks for the DataScienceCluster's writes and their guards. Each
// panics outside a test binary.

// NamespaceOwnerBlockerForTest runs the hard reset's namespace guard
// (namespaceOwnerBlocker) on its own. The guard keeps its unexported name:
// "dsc_hard_reset_teardown.go:namespaceOwnerBlocker" names its user-token
// reads in the RBAC scan (rbac_coverage_test.go).
func NamespaceOwnerBlockerForTest(c *kube.Client) string {
	mustBeTest("NamespaceOwnerBlockerForTest")
	return namespaceOwnerBlocker(c)
}

// mustBeTest panics unless the program is a test binary.
func mustBeTest(what string) {
	if !testing.Testing() {
		panic(what + " is only for tests")
	}
}

// SetRevertDashboardDevForTest replaces the hard reset's end of a Dashboard
// Dev session and returns the function that puts it back.
func SetRevertDashboardDevForTest(f func(*kube.Client) (string, error)) (restore func()) {
	mustBeTest("SetRevertDashboardDevForTest")
	prev := revertDashboardDev
	revertDashboardDev = f
	return func() { revertDashboardDev = prev }
}

// SetHardResetOperatorsForTest replaces the hard reset's read of the module
// operators and returns the function that puts it back.
func SetHardResetOperatorsForTest(f func(*kube.Client, string) ([]HardResetOperator, string, error)) (restore func()) {
	mustBeTest("SetHardResetOperatorsForTest")
	prev := hardResetOperators
	hardResetOperators = f
	return func() { hardResetOperators = prev }
}
