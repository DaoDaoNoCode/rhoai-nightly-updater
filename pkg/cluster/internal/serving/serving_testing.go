package serving

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/record"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// Test hooks for models, the inference gateway and MaaS. Each sets what a
// test needs and returns the function that puts the previous value back;
// each panics outside a test binary.

// SetRecordPruneActivityForTest makes record receive the activity entries
// of the background MaaS prune.
func SetRecordPruneActivityForTest(record func(*kube.Client, types.ActivityEntry)) (restore func()) {
	mustBeTest("SetRecordPruneActivityForTest")
	prev := recordPruneActivity
	recordPruneActivity = record
	return func() { recordPruneActivity = prev }
}

// SetModelReadyTimeoutForTest sets how long a model setup waits for Ready.
func SetModelReadyTimeoutForTest(d time.Duration) (restore func()) {
	mustBeTest("SetModelReadyTimeoutForTest")
	prev := modelReadyTimeout
	modelReadyTimeout = d
	return func() { modelReadyTimeout = prev }
}

// SetModelCallHTTPClientForTest makes client send the model test calls.
func SetModelCallHTTPClientForTest(client *http.Client) (restore func()) {
	mustBeTest("SetModelCallHTTPClientForTest")
	prev := modelCallHTTPClient
	modelCallHTTPClient = client
	return func() { modelCallHTTPClient = prev }
}

// SetKeycloakHTTPClientForTest makes client send the test sign-in's calls
// outside the API server (Keycloak's token endpoint, the MaaS gateway, and
// the issuer's public-trust check).
func SetKeycloakHTTPClientForTest(client *http.Client) (restore func()) {
	mustBeTest("SetKeycloakHTTPClientForTest")
	prev, prevPublic := keycloakHTTPClient, keycloakPublicTrustClient
	keycloakHTTPClient, keycloakPublicTrustClient = client, client
	return func() { keycloakHTTPClient, keycloakPublicTrustClient = prev, prevPublic }
}

// WriteKeycloakRecordForTest writes the test sign-in's record as raw JSON,
// as an earlier build may have written it.
func WriteKeycloakRecordForTest(c *kube.Client, raw string) error {
	mustBeTest("WriteKeycloakRecordForTest")
	return record.WriteSnapshotKey(c, KeycloakRecordKey, keycloakRecordManager, raw)
}

// KeycloakModelsCallForTest is Check's models call with token.
func KeycloakModelsCallForTest(host, token string) (int, string) {
	mustBeTest("KeycloakModelsCallForTest")
	return keycloakModelsCall(context.Background(), host, token)
}

// SetLookupReleasedImageForTest makes lookup find the newest released
// image of a repository.
func SetLookupReleasedImageForTest(lookup func(ctx context.Context, repo string) (ReleasedImage, error)) (restore func()) {
	mustBeTest("SetLookupReleasedImageForTest")
	prev := lookupReleasedImage
	lookupReleasedImage = lookup
	return func() { lookupReleasedImage = prev }
}

// SetRedHatCatalogURLForTest sets the Red Hat container catalog's API URL.
func SetRedHatCatalogURLForTest(url string) (restore func()) {
	mustBeTest("SetRedHatCatalogURLForTest")
	prev := redHatCatalogURL
	redHatCatalogURL = url
	return func() { redHatCatalogURL = prev }
}

// mustBeTest panics unless the program is a test binary.
func mustBeTest(what string) {
	if !testing.Testing() {
		panic(what + " is only for tests")
	}
}

// LastCallCheckForTest is the call check remembered for the model, of
// any UID; nil when none was.
func LastCallCheckForTest(c *kube.Client, project, name string) *types.ModelCallCheck {
	mustBeTest("LastCallCheckForTest")
	callChecks.Lock()
	defer callChecks.Unlock()
	r, ok := callChecks.m[callCheckKey(c, project, name)]
	if !ok {
		return nil
	}
	check := r.check
	return &check
}

// ChildNameForTest is childName (kmeta.ChildName for a suffix shorter
// than 31 characters).
func ChildNameForTest(parent, suffix string) string {
	mustBeTest("ChildNameForTest")
	return childName(parent, suffix)
}

// ChildOfForTest is childOf.
func ChildOfForTest(child, parent string) bool {
	mustBeTest("ChildOfForTest")
	return childOf(child, parent)
}

// InternalAddressForTest is internalAddress, the address a model's check
// falls back on when KServe reports none.
func InternalAddressForTest(project, model string) string {
	mustBeTest("InternalAddressForTest")
	return internalAddress(project, model)
}
