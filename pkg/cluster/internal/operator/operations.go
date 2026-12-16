package operator

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/argo"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/catalog"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/components"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/dashdev"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/node"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/record"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/registry"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// DetectNightlyChannel queries the nightly catalog's packagemanifest and picks
// the best channel for the given FBC image. It filters channels to the target
// major.minor (extracted from the image tag), preferring the tag's EA number
// when some channel heads have it (registry.ReleaseMatches), excludes lifecycle
// channels (eus-*, support-required-upgrade-*), and picks the highest version with a
// deterministic tiebreaker: stable-M.x > stable-M.N > beta > fast > other.
func DetectNightlyChannel(c *kube.Client, imageRef string) (string, error) {
	channels, err := catalog.Channels(c, rhoai.CatalogName)
	if err != nil {
		return "", err
	}
	return catalog.BestChannel(channels, imageRef)
}

// ChannelExistsInCatalog checks whether the given channel name exists in the
// nightly catalog's packagemanifest. It returns (true, nil) if the channel is
// found, (false, nil) if the catalog has no such channel, and (false, err) on
// transient API / parse failures.
func ChannelExistsInCatalog(c *kube.Client, channel string) (bool, error) {
	channels, err := catalog.Channels(c, rhoai.CatalogName)
	if err != nil {
		return false, err
	}
	for _, entry := range channels {
		ch, _ := entry.(map[string]any)
		if ch["name"] == channel {
			return true, nil
		}
	}
	return false, nil
}

// Timing constants used by multi-step operations. Package-level vars so tests
// can override them with shorter durations to avoid real-time waits.
var (
	InstallPlanPollInterval = 5 * time.Second
	propagationWait         = 10 * time.Second
	refreshCleanupWait      = 5 * time.Second
	SubRetryBackoffs        = []time.Duration{2 * time.Second, 4 * time.Second}
)

// WaitForNightlyCatalogReady polls the nightly CatalogSource until it reports
// READY, logging and emitting each observed state. The PackageManifest will not
// reflect new catalog content until the catalog pod serves it, so callers wait
// for READY before detecting channels. It returns false on timeout. The error
// is the context error if the operation is canceled, or a
// *catalogImagePullError when the catalog pod cannot pull image.
func WaitForNightlyCatalogReady(c *kube.Client, image string, emit func(types.UpdateStepEvent), logs *[]string) (bool, error) {
	deadline := kube.Clock().Now().Add(catalog.ReadyTimeout)
	pull := catalog.NodePullWatch()
	for kube.Clock().Now().Before(deadline) {
		if err := kube.Clock().Sleep(c.Context(), catalog.PollInterval); err != nil {
			return false, err
		}

		cs, err := rhoai.GetCatalogSource(c)
		if err != nil {
			slog.Warn("error polling CatalogSource state", "error", err)
			continue
		}
		*logs = append(*logs, fmt.Sprintf("  CatalogSource state: %s", cs.State))
		emit(types.UpdateStepEvent{Step: "wait_catalog_ready", Status: "running", Message: fmt.Sprintf("CatalogSource: %s", cs.State), Detail: cs.State})
		if cs.State == "READY" {
			return true, nil
		}
		if err := pull.Check(c, rhoai.CatalogName, image); err != nil {
			return false, err
		}
	}
	return false, nil
}

// waitForNightlyPackageManifest waits until the nightly catalog's
// PackageManifest lists a channel for image, because a CatalogSource reports
// READY before OLM refreshes its PackageManifest. A timeout is logged and the
// caller proceeds; the context error is returned if the operation is canceled.
func waitForNightlyPackageManifest(c *kube.Client, image string, logs *[]string) error {
	start := kube.Clock().Now()
	for kube.Clock().Since(start) < catalog.PackageManifestPropagationWait {
		if err := c.Context().Err(); err != nil {
			return err
		}
		if ch, _ := DetectNightlyChannel(c, image); ch != "" {
			*logs = append(*logs, fmt.Sprintf("OK: PackageManifest ready in %s (channel: %s)", kube.Clock().Since(start).Round(time.Second), ch))
			return nil
		}
		if err := kube.Clock().Sleep(c.Context(), 3*time.Second); err != nil {
			return err
		}
	}
	*logs = append(*logs, fmt.Sprintf("Warning: PackageManifest not ready after %s, proceeding with detection", catalog.PackageManifestPropagationWait))
	return nil
}

// ApplySubscriptionWithRetry server-side applies sub up to three times,
// waiting SubRetryBackoffs between attempts. onFailure is called after every
// failed attempt, with willRetry false for the last one. It returns the last
// apply error, or the context error if canceled while waiting to retry.
//
// recovery, when set, records the UID of the Subscription the apply left
// (noteAttemptSubscription), so the restore deletes only that one.
func ApplySubscriptionWithRetry(c *kube.Client, path string, sub map[string]any, recovery *Recovery, onFailure func(attempt int, err error, willRetry bool, backoff time.Duration)) (applyErr, cancelErr error) {
	return writeSubscriptionWithRetry(c, func() ([]byte, error) {
		body, _, err := c.Apply(path, sub)
		return body, err
	}, recovery, onFailure)
}

// createSubscriptionWithRetry is ApplySubscriptionWithRetry with a
// create-only POST (createOnly): a Subscription that exists already is
// errReplacedMeanwhile, returned at once and never written over. A retry
// after a failed POST that still reached the API server finds the
// Subscription that POST created and reports it the same way: it is left
// in place, which errs on the side of not touching it.
func createSubscriptionWithRetry(c *kube.Client, sub map[string]any, recovery *Recovery, onFailure func(attempt int, err error, willRetry bool, backoff time.Duration)) (createErr, cancelErr error) {
	collection := rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "subscriptions", rhoai.SubNS, "")
	return writeSubscriptionWithRetry(c, func() ([]byte, error) { return createOnly(c, collection, sub) }, recovery, onFailure)
}

// writeSubscriptionWithRetry runs write up to three times (see
// ApplySubscriptionWithRetry); errReplacedMeanwhile is not retried.
func writeSubscriptionWithRetry(c *kube.Client, write func() ([]byte, error), recovery *Recovery, onFailure func(attempt int, err error, willRetry bool, backoff time.Duration)) (applyErr, cancelErr error) {
	const attempts = 3
	for attempt := 1; attempt <= attempts; attempt++ {
		var body []byte
		body, applyErr = write()
		if applyErr == nil {
			recovery.noteAttemptSubscription(c, body)
			return nil, nil
		}
		if errors.Is(applyErr, errReplacedMeanwhile) {
			return applyErr, nil
		}
		willRetry := attempt < attempts
		var backoff time.Duration
		if willRetry {
			backoff = SubRetryBackoffs[attempt-1]
		}
		onFailure(attempt, applyErr, willRetry, backoff)
		if !willRetry {
			break
		}
		if err := kube.Clock().Sleep(c.Context(), backoff); err != nil {
			return applyErr, err
		}
	}
	return applyErr, nil
}

// VerifyNodeReadiness checks that the pull secret credentials can authenticate
// to quay.io/rhoai and that a known nightly image is accessible.
// This is a server-side registry API check, not a pod-level test.
func VerifyNodeReadiness(c *kube.Client) (*types.OperationResponse, error) {
	logs := []string{}

	// Step 1: Check pull secret exists and is valid
	ps, err := registry.PullSecret(c)
	if err != nil {
		// A read that failed (403, 5xx, network) says nothing about whether
		// the Secret exists.
		return &types.OperationResponse{
			Success:   false,
			Message:   "Could not read the pull secret kube-system/additional-pull-secret: " + err.Error(),
			Logs:      []string{fmt.Sprintf("Reading kube-system/additional-pull-secret failed: %v", err)},
			ErrorCode: kube.ErrorCodeFromK8sErr(err),
		}, nil
	}
	if !ps.Exists {
		return &types.OperationResponse{
			Success:   false,
			Message:   "Pull secret is missing.",
			Logs:      []string{"additional-pull-secret not found in kube-system"},
			ErrorCode: "prerequisites",
		}, nil
	}
	if !ps.Valid {
		return &types.OperationResponse{
			Success:   false,
			Message:   fmt.Sprintf("Pull secret exists but is invalid: %s", ps.Detail),
			Logs:      []string{ps.Detail},
			ErrorCode: "validation",
		}, nil
	}
	logs = append(logs, "OK: Pull secret exists and contains quay.io/rhoai credentials")

	// Step 2: Check IDMS exists
	idms, err := node.ImageMirror(c)
	if err != nil {
		return &types.OperationResponse{
			Success:   false,
			Message:   "Could not read the image mirror (IDMS) configuration: " + err.Error(),
			Logs:      append(logs, fmt.Sprintf("Listing ImageDigestMirrorSets failed: %v", err)),
			ErrorCode: kube.ErrorCodeFromK8sErr(err),
		}, nil
	}
	if !idms.Exists {
		return &types.OperationResponse{
			Success:   false,
			Message:   "Image mirror (IDMS) is not configured.",
			Logs:      logs,
			ErrorCode: "prerequisites",
		}, nil
	}
	logs = append(logs, fmt.Sprintf("OK: IDMS exists (%s -> quay.io/rhoai)", idms.Source))

	// Step 3: Test registry access by fetching a manifest from quay.io/rhoai
	logs = append(logs, "Testing registry access to quay.io/rhoai")
	quayAuth := registry.QuayAuth(c)
	if quayAuth == "" {
		return &types.OperationResponse{
			Success:   false,
			Message:   "Could not extract quay.io/rhoai credentials from pull secret.",
			Logs:      logs,
			ErrorCode: "validation",
		}, nil
	}

	httpClient := &http.Client{Timeout: 15 * time.Second}
	bearerToken, err := registry.QuayBearerToken(c.Context(), httpClient, quayAuth)
	if err != nil {
		return &types.OperationResponse{
			Success:   false,
			Message:   "Failed to authenticate with quay.io/rhoai. Credentials may be expired.",
			Logs:      append(logs, fmt.Sprintf("Auth error: %v", err)),
			ErrorCode: "unauthorized",
		}, nil
	}
	logs = append(logs, "OK: Authenticated with quay.io/rhoai")

	// Step 4: Try listing tags to confirm full access
	req, _ := http.NewRequestWithContext(c.Context(), "GET", "https://quay.io/v2/rhoai/rhoai-fbc-fragment/tags/list?n=1", nil)
	req.Header.Set("Authorization", "Bearer "+bearerToken)
	resp, err := httpClient.Do(req)
	if err != nil {
		return &types.OperationResponse{
			Success:   false,
			Message:   "Cannot reach quay.io registry.",
			Logs:      append(logs, fmt.Sprintf("Network error: %v", err)),
			ErrorCode: "network",
		}, nil
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return &types.OperationResponse{
			Success:   false,
			Message:   fmt.Sprintf("Registry access check failed (HTTP %d). Credentials may not have pull access.", resp.StatusCode),
			Logs:      logs,
			ErrorCode: "unauthorized",
		}, nil
	}
	logs = append(logs, "OK: Registry access confirmed — can pull from quay.io/rhoai")
	logs = append(logs, "Note: After initial setup, allow 2-3 minutes for credentials to propagate to all cluster nodes.")

	return &types.OperationResponse{
		Success: true,
		Message: "Cluster readiness verified. Pull credentials and image mirror are configured correctly.",
		Logs:    logs,
	}, nil
}

// UpdateStream executes the update pipeline, emitting progress events via the
// emit callback so callers can stream status to SSE clients. It returns the
// final OperationResponse with all collected logs; it reports success only
// once OLM has installed the new CSV.
//
// Order of changes, each recoverable by re-running Update:
//  1. Verify the image in a temporary catalog and refuse downgrades.
//  2. Delete the Subscription. The operator keeps running (deleting a
//     Subscription never removes its CSV), and OLM cannot start an in-place
//     upgrade while the catalog is swapped underneath it.
//  3. Replace the nightly catalog and wait until it serves the target.
//  4. Delete the old CSV and InstallPlan, then create the new Subscription,
//     which carries over the previous spec.config and approval mode.
//  5. Wait for OLM's verdict; on failure the previous state is restored.
func UpdateStream(c *kube.Client, image string, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
	return UpdateStreamWithOptions(c, image, OperationOptions{}, emit)
}

// UpdateStreamWithOptions is UpdateStream with caller confirmations; see
// OperationOptions.
func UpdateStreamWithOptions(c *kube.Client, image string, opts OperationOptions, emit func(types.UpdateStepEvent)) (result *types.OperationResponse, opErr error) {
	logs := []string{}
	tracker := &StepTracker{Emit: emit}
	emit = tracker.Send
	var recovery *Recovery
	defer func() {
		tracker.Finish(c, &result, &opErr, logs, recovery, func(ok bool, reason string) { RecordUpdateActivity(c, image, ok, reason) })
	}()
	fail := func(msg, code string) (*types.OperationResponse, error) {
		logs = append(logs, msg)
		return &types.OperationResponse{Success: false, Message: msg, Logs: logs, ErrorCode: code}, nil
	}

	logs = append(logs, fmt.Sprintf("Target image: %s", image))

	// --- Step 1: validate_prerequisites ---
	chk := &updateChecks{}
	if r, err := updateCheckCluster(c, image, opts, chk, &logs, emit, fail); r != nil || err != nil {
		return r, err
	}
	if r, err := updateVerifyTarget(c, image, chk, &logs, emit, fail); r != nil || err != nil {
		return r, err
	}
	currentCSV, gitOps, target, captured := chk.currentCSV, chk.gitOps, chk.target, chk.captured

	// --- Step 2: save_snapshot ---
	saveSnapshotStep(c, &logs, emit)

	recovery = captured
	if note := captured.RecordedNote(); note != "" {
		logs = append(logs, note)
	}

	if gitOps.Active() {
		return withRegistryPullCopy(c)(UpdateUnderGitOps(c, image, target, currentCSV, gitOps, recovery, &logs, emit, fail, nil, catalog.NodePullWatch()))
	}

	// --- Step 3: apply_catalog_source ---
	if r, err := updateApplyCatalog(c, image, recovery, &logs, emit, fail); r != nil || err != nil {
		return r, err
	}

	// --- Steps 4 and 5: wait_catalog_ready, detect_channel (the verified one) ---
	if r, err := updateWaitServing(c, image, target, &logs, emit, fail); r != nil || err != nil {
		return r, err
	}
	nightlyChannel := target.Channel

	// --- Step 6: delete_csv ---
	if r, err := updateDeleteCSV(c, currentCSV, recovery, &logs, emit, fail); r != nil || err != nil {
		return r, err
	}

	// --- Step 7: apply_subscription ---
	emit(types.UpdateStepEvent{Step: "apply_subscription", Status: "running", Message: "Creating Subscription"})
	newSub := BuildSubscription(subscriptionName(recovery), recovery.SubscriptionBase(), rhoai.CatalogName, nightlyChannel)
	// As on the GitOps path (UpdateUnderGitOps): the new Subscription pins
	// startingCSV to the head the verification catalog listed. With the old
	// CSV deleted, OLM's resolver then installs exactly that CSV from the
	// catalog and channel, or marks the Subscription unresolvable
	// (operator-lifecycle-manager pkg/controller/registry/resolver/resolver.go
	// getSubscriptionVariables), so a catalog that changed after it was
	// verified cannot put another build in its place. Once installed the pin
	// no longer matters (the resolver follows the installed CSV).
	newSub["spec"].(map[string]any)["startingCSV"] = target.HeadCSV
	logs = append(logs, fmt.Sprintf("The new Subscription pins startingCSV %s: OLM installs exactly that CSV, or reports that the catalog does not have it", target.HeadCSV))
	recovery.SubscriptionChanged = true
	if r, err := applyUpdateSubscription(c, newSub, nightlyChannel, true, recovery, &logs, emit, fail); r != nil || err != nil {
		return r, err
	}
	return withRegistryPullCopy(c)(verifyUpdateInstall(c, target, recovery, &logs, emit))
}

// withRegistryPullCopy appends the internal registry's copy of the
// quay.io/rhoai token (registry.EnsureRegistryPullCopyFromPullSecret, ROSA
// HCP only) to a successful install's logs: once RHOAI runs, its
// applications namespace exists and its workbench images can be pulled. A
// problem with the copy is a warning, never the install's failure.
func withRegistryPullCopy(c *kube.Client) func(*types.OperationResponse, error) (*types.OperationResponse, error) {
	return func(res *types.OperationResponse, err error) (*types.OperationResponse, error) {
		if err == nil && res != nil && res.Success {
			res.Logs = append(res.Logs, registry.EnsureRegistryPullCopyFromPullSecret(c)...)
		}
		return res, err
	}
}

// updateChecks is what Update's prerequisite checks found, for the steps
// after them.
type updateChecks struct {
	revertDashboard bool
	// sub is RHOAI's Subscription, found by its package: Update deletes it
	// and creates it again under its name.
	sub             rhoai.SubscriptionDetails
	currentCSV      types.CSVInfo
	gitOps          argo.OperatorGitOps
	channelOverride string
	target          catalog.Target
	captured        *Recovery
}

// updateCheckCluster is the first half of Update's validate_prerequisites
// step: Dashboard Dev, the pull secret, the IDMS, the operator's namespace
// and group, the installed CSV and Argo CD. It returns a nil response to go
// on.
func updateCheckCluster(c *kube.Client, image string, opts OperationOptions, chk *updateChecks, logs *[]string, emit func(types.UpdateStepEvent), fail func(msg, code string) (*types.OperationResponse, error)) (*types.OperationResponse, error) {
	emit(types.UpdateStepEvent{Step: "validate_prerequisites", Status: "running", Message: "Checking prerequisites"})
	refusal, revertDashboard, guardErr := dashboardDevGuard(c, opts, "Update")
	if guardErr != nil {
		return fail(guardErr.Error(), kube.ErrorCodeFromK8sErr(guardErr))
	}
	if refusal != "" {
		return fail(refusal, ErrorCodeDashboardDevActive)
	}
	if !revertDashboard {
		if note := dashboardPRNote(c); note != "" {
			*logs = append(*logs, note)
		}
	}

	ps, err := registry.PullSecret(c)
	if err != nil {
		return fail(fmt.Sprintf("Failed to check pull secret: %v", err), kube.ErrorCodeFromK8sErr(err))
	}
	if !ps.Exists {
		return fail("additional-pull-secret not found in kube-system. Run the one-time setup first.", "prerequisites")
	}
	if !ps.Valid {
		if !strings.HasPrefix(ps.Detail, "Could not verify credentials with Quay") {
			return fail(fmt.Sprintf("The pull secret cannot pull from quay.io/rhoai: %s. Fix it in the one-time setup first. Nothing was changed.", ps.Detail), "prerequisites")
		}
		// Quay could not be reached; the catalog preflight below shows
		// whether the cluster itself can pull the image.
		*logs = append(*logs, "Warning: "+ps.Detail)
	} else {
		*logs = append(*logs, "OK: additional-pull-secret exists and Quay accepts its credentials")
	}

	idms, err := node.ImageMirror(c)
	if err != nil {
		return fail(fmt.Sprintf("Failed to check IDMS: %v", err), kube.ErrorCodeFromK8sErr(err))
	}
	if !idms.Exists {
		return fail(fmt.Sprintf("No IDMS found mirroring %s. Run the one-time setup first.", rhoai.IDMSSource), "prerequisites")
	}
	*logs = append(*logs, fmt.Sprintf("OK: IDMS exists (%s)", idms.Name))

	// Before the first write (the namespace and its OperatorGroup).
	sub, problem, subErr := subscriptionToChange(c)
	if problem != "" {
		return fail(problem, kube.ErrorCodeOr(subErr, "prerequisites"))
	}

	ogLogs, ogProblem, ogCode := EnsureNamespaceAndGroup(c, false)
	*logs = append(*logs, ogLogs...)
	if ogProblem != "" {
		return fail(ogProblem, ogCode)
	}

	currentCSV, csvCheckErr := rhoai.CSVForInstalledName(c, sub.InstalledCSV)
	if csvCheckErr != nil {
		return fail("Cannot identify installed CSV: "+csvCheckErr.Error(), kube.ErrorCodeOr(csvCheckErr, "prerequisites"))
	}

	gitOps, channelOverride, gitOpsProblem, gitOpsErr := PlanGitOpsUpdate(c, sub, image, currentCSV, logs)
	if gitOpsErr != nil {
		return fail("Cannot check whether Argo CD manages the operator: "+gitOpsErr.Error()+". Nothing was changed.", kube.ErrorCodeFromK8sErr(gitOpsErr))
	}
	if gitOpsProblem != "" {
		return fail(gitOpsProblem, kube.ErrorCodeGitOpsManaged)
	}
	chk.revertDashboard, chk.sub, chk.currentCSV, chk.gitOps, chk.channelOverride = revertDashboard, sub, currentCSV, gitOps, channelOverride
	return nil, nil
}

// updateVerifyTarget is the second half of Update's validate_prerequisites
// step: the image in a temporary catalog, the downgrade check, the recovery
// record, then ending the Dashboard Dev session, the last thing before the
// first change. It returns a nil response to go on.
func updateVerifyTarget(c *kube.Client, image string, chk *updateChecks, logs *[]string, emit func(types.UpdateStepEvent), fail func(msg, code string) (*types.OperationResponse, error)) (*types.OperationResponse, error) {
	revertDashboard, currentCSV, gitOps, channelOverride := chk.revertDashboard, chk.currentCSV, chk.gitOps, chk.channelOverride
	// Verify the exact image in a fresh catalog before switching the active
	// catalog or removing any installed resources. The channel head it
	// reports is the bundle OLM will install, so the downgrade check uses it.
	emit(types.UpdateStepEvent{Step: "validate_prerequisites", Status: "running", Message: "Verifying the selected catalog image"})
	target, preflightErr := catalog.PreflightReinstall(c, image, channelOverride)
	if preflightErr != nil {
		if c.Context().Err() != nil {
			return &types.OperationResponse{Success: false, Message: "Operation stopped while verifying the catalog image", Logs: *logs}, c.Context().Err()
		}
		hint := ""
		if channelOverride != "" {
			hint = fmt.Sprintf(" Argo CD application %q sets the Subscription's channel %s in Git, so Update keeps it: pick a build that has that channel, or change it in Git.", gitOps.SubscriptionApp, channelOverride)
		}
		if catalog.IsImagePullError(preflightErr) {
			return fail(catalog.WithPullFailureLead(preflightErr, "Replacement catalog validation failed: "+preflightErr.Error()+". Nothing was changed."), "catalog_image_pull")
		}
		return fail("Replacement catalog validation failed: "+preflightErr.Error()+". Nothing was changed."+hint, "validation")
	}
	*logs = append(*logs, fmt.Sprintf("OK: Catalog image verified (channel %s, head %s)", target.Channel, target.HeadCSV))
	blocked, note := DowngradeCheck(currentCSV, registry.TagFromRef(image), target.HeadCSV)
	if note != "" {
		*logs = append(*logs, note)
	}
	if blocked != "" {
		return fail(blocked, "validation")
	}
	// Every refusal runs before the first change, including ending the
	// Dashboard Dev session, so "Nothing was changed" stays true.
	captured, recoveryErr := CaptureRecovery(c, chk.sub.NameToChange())
	if recoveryErr != nil {
		return fail(recoveryErr.Error()+". Nothing was changed.", kube.ErrorCodeOr(recoveryErr, "prerequisites"))
	}
	if revertDashboard {
		emit(types.UpdateStepEvent{Step: "validate_prerequisites", Status: "running", Message: "Ending the Dashboard Dev session"})
		note, err := dashdev.RevertForOperationNote(c)
		if err != nil {
			return fail("Could not end the Dashboard Dev session, so the update was not started: "+err.Error(), ErrorCodeDashboardDevActive)
		}
		*logs = append(*logs, "OK: "+kube.NonEmpty(note, "No Dashboard Dev override was left to end"))
		captured.dashboardDevEnded = true
	}
	emit(types.UpdateStepEvent{Step: "validate_prerequisites", Status: "success", Message: "Prerequisites validated"})
	chk.target, chk.captured = target, captured
	return nil, nil
}

// saveSnapshotStep is Update's and Install a different build's
// save_snapshot step; a snapshot that cannot be saved does not stop them.
func saveSnapshotStep(c *kube.Client, logs *[]string, emit func(types.UpdateStepEvent)) {
	emit(types.UpdateStepEvent{Step: "save_snapshot", Status: "running", Message: "Saving deployment snapshot"})
	if snapErr := components.SaveDeploymentSnapshot(c); snapErr != nil {
		slog.Warn("failed to save deployment snapshot", "error", snapErr)
		*logs = append(*logs, fmt.Sprintf("Warning: failed to save deployment snapshot: %v", snapErr))
		emit(types.UpdateStepEvent{Step: "save_snapshot", Status: "success", Message: "Snapshot save failed (non-fatal)", Detail: snapErr.Error()})
	} else {
		*logs = append(*logs, "OK: Deployment snapshot saved")
		emit(types.UpdateStepEvent{Step: "save_snapshot", Status: "success", Message: "Snapshot saved"})
	}
}

// updateApplyCatalog is Update's apply_catalog_source step: it removes the
// Subscription, then recreates the nightly CatalogSource with image. It
// returns a nil response to go on.
func updateApplyCatalog(c *kube.Client, image string, recovery *Recovery, logs *[]string, emit func(types.UpdateStepEvent), fail func(msg, code string) (*types.OperationResponse, error)) (*types.OperationResponse, error) {
	emit(types.UpdateStepEvent{Step: "apply_catalog_source", Status: "running", Message: "Applying CatalogSource"})
	if recovery.Subscription != nil {
		// Delete exactly the Subscription recorded before the first change:
		// a replacement with another UID is left alone.
		uid := objectUID(recovery.Subscription)
		if uid == "" {
			return fail("Cannot remove the current Subscription: it has no UID to guard its deletion", "conflict")
		}
		if err := recordBeforeDelete(c, recovery.Subscription); err != nil {
			return fail(sentence(err)+" "+recovery.notChanged("The operator and the catalog were not changed."), kube.ErrorCodeOr(err, "prerequisites"))
		}
		recovery.SubscriptionChanged = true
		if _, err := kube.DeleteWithUID(c, subscriptionPath(recovery), uid); kube.IsK8sConflict(err) {
			recovery.subscriptionReplaced = true
			return fail("The Subscription was replaced by someone else while Update ran, so it was left unchanged. Check it before running Update again.", "conflict")
		} else if err != nil && !kube.IsK8sNotFound(err) {
			return fail("Cannot remove the current Subscription: "+err.Error(), kube.ErrorCodeFromK8sErr(err))
		}
		*logs = append(*logs, "OK: Subscription removed while the catalog is replaced (the operator keeps running)")
	}

	*logs = append(*logs, fmt.Sprintf("Applying CatalogSource %s", rhoai.CatalogName))
	csPath := rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "catalogsources", rhoai.CatalogNS, rhoai.CatalogName)
	// Recreate this source so READY and PackageManifest cannot describe its
	// previous image. The verified temporary catalog remains separate. The
	// delete is bound to the UID recorded before the first change: a
	// catalog someone else put in its place meanwhile is a conflict (409),
	// left as it is and not noted as changed, so the restore leaves it too.
	// The new catalog is then created with a create-only POST, as the
	// restore does (createOnly), whether or not one was recorded: a catalog
	// someone else created meanwhile (after the delete, or when there was
	// none to delete) fails it with 409 instead of being taken over by an
	// apply, and is not noted as changed either.
	deleted := false
	if recovery.catalog != nil {
		uid := objectUID(recovery.catalog)
		if uid == "" {
			return fail("Cannot replace nightly catalog: the CatalogSource has no UID to guard its deletion", "conflict")
		}
		_, deleteErr := kube.DeleteWithUID(c, csPath, uid)
		switch {
		case kube.IsK8sConflict(deleteErr):
			return fail(fmt.Sprintf("CatalogSource %s/%s was replaced by someone else after Update checked it, so it was left unchanged. Check it (oc get catalogsource %s -n %s -o yaml) before running Update again.", rhoai.CatalogNS, rhoai.CatalogName, rhoai.CatalogName, rhoai.CatalogNS), "conflict")
		case deleteErr != nil && !kube.IsK8sNotFound(deleteErr):
			// A failed delete may still have removed it: the restore
			// checks what is there before it writes.
			recovery.NoteCatalogChanged()
			return fail("Cannot replace nightly catalog: "+deleteErr.Error(), kube.ErrorCodeFromK8sErr(deleteErr))
		}
		deleted = true
	}
	body, err := createOnly(c, rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "catalogsources", rhoai.CatalogNS, ""), catalog.SourceSpec(image))
	switch {
	case errors.Is(err, errReplacedMeanwhile):
		return fail(fmt.Sprintf("CatalogSource %s/%s was created by someone else while Update ran, so it was left unchanged. Check it (oc get catalogsource %s -n %s -o yaml) before running Update again.", rhoai.CatalogNS, rhoai.CatalogName, rhoai.CatalogName, rhoai.CatalogNS), "conflict")
	case err != nil:
		if deleted {
			// The previous catalog is gone: the restore creates it again.
			recovery.NoteCatalogChanged()
		}
		return fail(fmt.Sprintf("Failed to create CatalogSource: %v", err), kube.ErrorCodeFromK8sErr(err))
	}
	recovery.NoteCatalogChanged()
	recovery.NoteCatalogWritten(body)
	*logs = append(*logs, "OK: CatalogSource applied")
	emit(types.UpdateStepEvent{Step: "apply_catalog_source", Status: "success", Message: "CatalogSource applied", Detail: image})
	return nil, nil
}

// updateWaitServing is Update's wait_catalog_ready and detect_channel
// steps: it waits, as the GitOps path does (waitForCatalogServing), until
// the recreated catalog's registry pod runs image, the catalog is READY and
// its PackageManifest lists target's head with the verified fingerprint on
// target's channel, the channel the verification catalog found. READY
// alone comes before OLM refreshes the PackageManifest, and the channel
// is already verified, so it is not detected again. A catalog that does not
// serve the verified head in time stops Update before the old CSV is
// deleted (fails closed). It returns a nil response to go on.
func updateWaitServing(c *kube.Client, image string, target catalog.Target, logs *[]string, emit func(types.UpdateStepEvent), fail func(msg, code string) (*types.OperationResponse, error)) (*types.OperationResponse, error) {
	emit(types.UpdateStepEvent{Step: "wait_catalog_ready", Status: "running", Message: "Waiting for the catalog to serve the build"})
	*logs = append(*logs, "Waiting for the catalog to serve the build")
	serving, err := waitForCatalogServing(c, image, target, "someone else (another Update, or Argo CD)", emit, logs, catalog.NodePullWatch())
	var changed *CatalogImageChangedError
	switch {
	case errors.As(err, &changed):
		return fail("Update stopped: "+changed.Error()+". The operator was not changed.", "conflict")
	case err != nil && catalog.IsImagePullError(err):
		return fail(catalog.WithPullFailureLead(err, err.Error()), "catalog_image_pull")
	case err != nil:
		return &types.OperationResponse{Success: false, Message: "Operation stopped while waiting for the CatalogSource", Logs: *logs}, err
	case !serving:
		return fail(fmt.Sprintf("The catalog did not serve %s on channel %s within %s. The operator was not changed.", target.HeadCSV, target.Channel, catalog.ReadyTimeout+catalog.PackageManifestPropagationWait), "timeout")
	}
	*logs = append(*logs, fmt.Sprintf("OK: The catalog serves %s on channel %s", target.HeadCSV, target.Channel))
	emit(types.UpdateStepEvent{Step: "wait_catalog_ready", Status: "success", Message: "CatalogSource serves the build"})
	emit(types.UpdateStepEvent{Step: "detect_channel", Status: "success", Message: fmt.Sprintf("Channel: %s", target.Channel), Detail: target.Channel})
	return nil, nil
}

// updateDeleteCSV is Update's delete_csv step. It returns a nil response
// to go on.
func updateDeleteCSV(c *kube.Client, currentCSV types.CSVInfo, recovery *Recovery, logs *[]string, emit func(types.UpdateStepEvent), fail func(msg, code string) (*types.OperationResponse, error)) (*types.OperationResponse, error) {
	// Delete the CSV and its InstallPlan so OLM installs the target as a
	// fresh CSV; a same-version build is not an upgrade OLM would perform.
	emit(types.UpdateStepEvent{Step: "delete_csv", Status: "running", Message: "Deleting old CSV and InstallPlan"})
	if line, err := recovery.deleteReviewedInstallPlan(c); err != nil {
		return fail("Cannot delete old InstallPlan: "+err.Error(), kube.ErrorCodeFromK8sErr(err))
	} else if line != "" {
		*logs = append(*logs, line)
	}
	if currentCSV.Name != "" {
		csv, gone, err := recovery.deleteReviewedCSV(c, currentCSV.Name)
		switch {
		case errors.Is(err, errReplacedMeanwhile):
			return fail(reviewedCSVChanged(currentCSV.Name), "conflict")
		case err != nil:
			return fail("Cannot delete current CSV: "+err.Error(), kube.ErrorCodeFromK8sErr(err))
		case !gone:
			gone, err = recovery.waitForReviewedCSVGone(c, csv)
			switch {
			case errors.Is(err, errReplacedMeanwhile):
				return fail(csvReplacedAfterDelete(currentCSV.Name), "conflict")
			case err != nil:
				return &types.OperationResponse{Success: false, Message: "Operation stopped while waiting for the current CSV to be deleted", Logs: *logs}, err
			}
		}
		if gone {
			*logs = append(*logs, "OK: CSV "+currentCSV.Name+" deleted")
		} else {
			*logs = append(*logs, fmt.Sprintf("Warning: CSV %s is still being deleted after %s; continuing", currentCSV.Name, csvDeletionTimeout))
		}
	}
	emit(types.UpdateStepEvent{Step: "delete_csv", Status: "success", Message: "Old CSV and InstallPlan deleted"})
	return nil, nil
}

// applyUpdateSubscription is Update's apply_subscription step: it writes sub
// with retries. create (the managed path, which deleted the Subscription it
// checked when it replaced the catalog) creates it with a POST, as the
// catalog is created: a Subscription someone else created after that
// delete, while the catalog was verified or the old CSV deleted, fails it
// with 409 and is left as it is, by Update and by its restore
// (subscriptionReplaced); an apply would take it over. Otherwise (the
// GitOps path, which writes right after it re-read the Subscription and
// deleted the one it validated) sub is applied.
// It returns a nil response when the Subscription was written.
func applyUpdateSubscription(c *kube.Client, sub map[string]any, channel string, create bool, recovery *Recovery, logs *[]string, emit func(types.UpdateStepEvent), fail func(msg, code string) (*types.OperationResponse, error)) (*types.OperationResponse, error) {
	onFailure := func(attempt int, err error, willRetry bool, _ time.Duration) {
		if willRetry {
			slog.Warn("failed to apply Subscription, retrying", "attempt", attempt, "error", err)
			*logs = append(*logs, fmt.Sprintf("  Warning: Subscription apply attempt %d failed: %v — retrying", attempt, err))
		}
	}
	var subApplyErr, cancelErr error
	if create {
		subApplyErr, cancelErr = createSubscriptionWithRetry(c, sub, recovery, onFailure)
	} else {
		subApplyErr, cancelErr = ApplySubscriptionWithRetry(c, subscriptionPath(recovery), sub, recovery, onFailure)
	}
	if cancelErr != nil {
		return &types.OperationResponse{Success: false, Message: "Operation stopped during Subscription apply retry", Logs: *logs}, cancelErr
	}
	if errors.Is(subApplyErr, errReplacedMeanwhile) {
		recovery.subscriptionReplaced = true
		name := subscriptionName(recovery)
		return fail(fmt.Sprintf("A Subscription %s/%s was created by someone else while Update ran (after Update removed the previous one), so it was left unchanged and Update did not create its own. Check it (oc get subscription %s -n %s -o yaml) and the installed operator before running Update again.", rhoai.SubNS, name, name, rhoai.SubNS), "conflict")
	}
	if subApplyErr != nil {
		return fail(fmt.Sprintf("Failed to apply Subscription after 3 attempts: %v", subApplyErr), kube.ErrorCodeFromK8sErr(subApplyErr))
	}
	*logs = append(*logs, fmt.Sprintf("OK: Subscription applied (channel=%s, installPlanApproval=%v)", channel, sub["spec"].(map[string]any)["installPlanApproval"]))
	emit(types.UpdateStepEvent{Step: "apply_subscription", Status: "success", Message: "Subscription applied", Detail: channel})
	return nil, nil
}

// readCSVMetaRetrying reads the metadata of an installed CSV, retrying a
// transient API error a few times: the read decides whether the install
// is reported as the verified build.
func readCSVMetaRetrying(c *kube.Client, csv string) (meta kube.ObjectMeta, found bool, err error) {
	for attempt := 0; ; attempt++ {
		meta, found, err = kube.ReadObjectMeta(c, CSVPath(csv))
		if err == nil || attempt == 2 || c.Context().Err() != nil {
			return meta, found, err
		}
		if kube.Clock().Sleep(c.Context(), time.Second) != nil {
			return meta, found, err
		}
	}
}

// verifyUpdateInstall is Update's last step: it waits for OLM to install
// target's head CSV and builds the result.
func verifyUpdateInstall(c *kube.Client, target catalog.Target, recovery *Recovery, logs *[]string, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
	// --- Step 8: verify_installplan (wait for OLM's result) ---
	emit(types.UpdateStepEvent{Step: "verify_installplan", Status: "running", Message: "Waiting for OLM to install the operator"})
	*logs = append(*logs, "Waiting for OLM to install the operator")
	outcome := WaitForInstall(c, emit, logs, recovery, target.HeadCSV)
	if !outcome.Succeeded {
		recovery.keepNewInstall = outcome.keepNewInstall
		return &types.OperationResponse{Success: false, Message: outcome.Message, Logs: *logs, ErrorCode: outcome.ErrorCode}, nil
	}
	// Nightly builds of one version share the CSV name: the installed CSV
	// must be the build the verification catalog listed, not another one
	// the catalog may have switched to meanwhile.
	if target.Fingerprint != "" {
		meta, found, err := readCSVMetaRetrying(c, outcome.csv)
		switch {
		case err != nil || !found:
			// Not a failure of the install: OLM reported Succeeded. The
			// Status page compares the same annotations on every load.
			reason := "it was not found"
			if err != nil {
				reason = err.Error()
			}
			note := fmt.Sprintf("The build of %s could not be confirmed (%s); the Status page shows whether the operator runs the build the catalog serves.", outcome.csv, reason)
			*logs = append(*logs, "Warning: "+note)
			outcome.note = strings.TrimSpace(outcome.note + " " + note)
		default:
			if got := catalog.BuildFingerprint(meta.Annotations["containerImage"], meta.Annotations["createdAt"]); got != target.Fingerprint {
				recovery.keepNewInstall = true // a Succeeded operator is not torn down
				what := fmt.Sprintf("operator image %s, built %s", kube.NonEmpty(meta.Annotations["containerImage"], "unknown"), kube.NonEmpty(meta.Annotations["createdAt"], "unknown"))
				if got == "" {
					what = "it carries no build annotations"
				}
				msg := fmt.Sprintf("OLM installed %s, but it is not the build that was verified (%s; expected %s). The catalog may have changed meanwhile; run Update again to install the build it serves now.",
					outcome.csv, what, target.Fingerprint)
				*logs = append(*logs, msg)
				emit(types.UpdateStepEvent{Step: "verify_installplan", Status: "failed", Message: "Another build was installed", Detail: msg})
				return &types.OperationResponse{Success: false, Message: msg, Logs: *logs, ErrorCode: "install_mismatch"}, nil
			}
		}
	}
	emit(types.UpdateStepEvent{Step: "verify_installplan", Status: "success", Message: fmt.Sprintf("Operator installed: %s", outcome.csv), Detail: outcome.csv})
	*logs = append(*logs, "Update complete. The operator now reconciles the DataScienceCluster; component rollouts can take a few more minutes.")
	return &types.OperationResponse{
		Success: true,
		Message: strings.TrimSpace(fmt.Sprintf("RHOAI nightly update complete: %s is installed. %s", outcome.csv, outcome.note)),
		Logs:    *logs,
	}, nil
}

// catalogWaitFailure describes why WaitForNightlyCatalogReady did not reach
// READY. msg is empty when the catalog is ready; stopErr is set when the
// operation's context ended.
func catalogWaitFailure(ready bool, err error) (msg, code string, stopErr error) {
	switch {
	case err != nil && catalog.IsImagePullError(err):
		return catalog.WithPullFailureLead(err, err.Error()), "catalog_image_pull", nil
	case err != nil:
		return "Operation stopped while waiting for the CatalogSource", "", err
	case !ready:
		return fmt.Sprintf("CatalogSource did not reach READY state within %s", catalog.ReadyTimeout), "timeout", nil
	}
	return "", "", nil
}

// Update applies a nightly CatalogSource image and patches the Subscription accordingly.
// For non-dry-run calls it delegates to UpdateStream with a no-op emitter that collects logs.
func Update(c *kube.Client, image string, dryRun bool) (*types.OperationResponse, error) {
	if !dryRun {
		// Delegate to UpdateStream with a silent emitter — all progress is
		// captured in the returned OperationResponse.Logs.
		return UpdateStream(c, image, func(types.UpdateStepEvent) {})
	}

	// --- Dry-run path: read-only checks plus server-side dry-run applies ---
	logs := []string{}

	if active, err := dashdev.Active(c); err == nil && active {
		logs = append(logs, "[DRY-RUN] WARNING: A Dashboard Dev session is active. Update refuses to run unless it is asked to end the session first (revertDashboardDev).")
	} else if note := dashboardPRNote(c); note != "" {
		logs = append(logs, "[DRY-RUN] "+note)
	}

	logs = append(logs, fmt.Sprintf("Target image: %s", image))
	logs = append(logs, "[DRY-RUN] Checking prerequisites")

	sub, subProblem, subErr := subscriptionToChange(c)
	if subProblem != "" {
		logs = append(logs, "[DRY-RUN] FAILED: "+subProblem)
		return &types.OperationResponse{Success: false, Message: subProblem, Logs: logs, ErrorCode: kube.ErrorCodeOr(subErr, "prerequisites")}, nil
	}

	ps, err := registry.PullSecret(c)
	if err != nil {
		return &types.OperationResponse{
			Success:   false,
			Message:   fmt.Sprintf("Failed to check pull secret: %v", err),
			Logs:      logs,
			ErrorCode: kube.ErrorCodeFromK8sErr(err),
		}, nil
	}
	if !ps.Exists {
		return &types.OperationResponse{
			Success:   false,
			Message:   "additional-pull-secret not found in kube-system. Run the one-time setup first.",
			Logs:      logs,
			ErrorCode: "prerequisites",
		}, nil
	}
	logs = append(logs, "OK: additional-pull-secret exists")

	idms, err := node.ImageMirror(c)
	if err != nil {
		return &types.OperationResponse{
			Success:   false,
			Message:   fmt.Sprintf("Failed to check IDMS: %v", err),
			Logs:      logs,
			ErrorCode: kube.ErrorCodeFromK8sErr(err),
		}, nil
	}
	if !idms.Exists {
		return &types.OperationResponse{
			Success:   false,
			Message:   fmt.Sprintf("No IDMS found mirroring %s. Run the one-time setup first.", rhoai.IDMSSource),
			Logs:      logs,
			ErrorCode: "prerequisites",
		}, nil
	}
	logs = append(logs, fmt.Sprintf("OK: IDMS exists (%s)", idms.Name))

	// Validate pull secret has quay.io/rhoai auth
	if !ps.Valid {
		logs = append(logs, fmt.Sprintf("[DRY-RUN] WARNING: Pull secret is not usable: %s", ps.Detail))
	} else {
		logs = append(logs, "OK: Pull secret is valid")
	}

	// Validate image exists on Quay
	quayAuth := registry.QuayAuth(c)
	bearerToken, tokenErr := registry.QuayBearerToken(c.Context(), registry.HTTPClient(), quayAuth)
	if tokenErr != nil {
		logs = append(logs, fmt.Sprintf("[DRY-RUN] WARNING: Could not authenticate with Quay: %v", tokenErr))
	} else {
		tag := registry.TagFromRef(image)
		_, digestErr := registry.TagDigest(c.Context(), registry.HTTPClient(), bearerToken, tag)
		if digestErr != nil {
			logs = append(logs, fmt.Sprintf("[DRY-RUN] WARNING: Image tag %q not found on Quay — the image may not exist", tag))
		} else {
			logs = append(logs, fmt.Sprintf("OK: Image tag %q exists on Quay", tag))
		}
	}

	ogLogs, ogProblem, ogCode := EnsureNamespaceAndGroup(c, true)
	logs = append(logs, ogLogs...)
	if ogProblem != "" {
		return &types.OperationResponse{Success: false, Message: ogProblem, Logs: logs, ErrorCode: ogCode}, nil
	}

	// Downgrade check: the same rule as the real update. The bundle comes
	// from the FBC image itself because a dry run creates no catalog.
	dryRunCSV, dryRunCSVErr := rhoai.CSVForInstalledName(c, sub.InstalledCSV)
	if dryRunCSVErr != nil {
		return &types.OperationResponse{Success: false, Message: "Cannot identify installed CSV: " + dryRunCSVErr.Error(), Logs: logs, ErrorCode: kube.NonEmpty(kube.ErrorCodeFromK8sErr(dryRunCSVErr), "prerequisites")}, nil
	}
	// Under Argo CD only the catalog's own image can be installed: refuse
	// before reading any catalog content.
	gitOps, channelOverride, gitOpsProblem, gitOpsErr := PlanGitOpsUpdate(c, sub, image, dryRunCSV, &logs)
	if gitOpsErr != nil {
		return &types.OperationResponse{Success: false, Message: "Cannot check whether Argo CD manages the operator: " + gitOpsErr.Error(), Logs: logs, ErrorCode: kube.ErrorCodeFromK8sErr(gitOpsErr)}, nil
	}
	if gitOpsProblem != "" {
		logs = append(logs, "[DRY-RUN] FAILED: "+gitOpsProblem)
		return &types.OperationResponse{Success: false, Message: gitOpsProblem, Logs: logs, ErrorCode: kube.ErrorCodeGitOpsManaged}, nil
	}

	bundle, bundleErr := lookupTargetBundle(c, image)
	if bundleErr != nil {
		logs = append(logs, fmt.Sprintf("[DRY-RUN] WARNING: Could not read the operator bundle from the catalog image: %v", bundleErr))
	}
	blocked, note := DowngradeCheck(dryRunCSV, registry.TagFromRef(image), bundle)
	if note != "" {
		logs = append(logs, note)
	}
	if blocked != "" {
		logs = append(logs, "[DRY-RUN] FAILED: "+blocked)
		return &types.OperationResponse{Success: false, Message: blocked, Logs: logs, ErrorCode: "validation"}, nil
	}

	cs, err := rhoai.GetCatalogSource(c)
	if err != nil {
		return &types.OperationResponse{
			Success:   false,
			Message:   fmt.Sprintf("Failed to check CatalogSource: %v", err),
			Logs:      logs,
			ErrorCode: kube.ErrorCodeFromK8sErr(err),
		}, nil
	}
	// Server-side dry run: attempt CatalogSource apply with ?dryRun=All
	// (not under Argo CD: the catalog is never written then).
	catalogSpec := catalog.SourceSpec(image)
	csPath := rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "catalogsources", rhoai.CatalogNS, rhoai.CatalogName)
	var csDryErr error
	if !gitOps.Active() {
		_, _, csDryErr = c.DryRunApply(csPath, catalogSpec)
	}
	if csDryErr != nil {
		logs = append(logs, fmt.Sprintf("[DRY-RUN] FAILED: CatalogSource apply rejected by API server: %v", csDryErr))
		return &types.OperationResponse{
			Success:   false,
			Message:   fmt.Sprintf("Dry run failed: CatalogSource would be rejected: %v", csDryErr),
			Logs:      logs,
			ErrorCode: kube.ErrorCodeOr(csDryErr, "validation"),
		}, nil
	}
	if gitOps.Active() {
		logs = append(logs, "OK: CatalogSource left as "+gitOps.CatalogSpecFrom()+" sets it (not validated: it is not written)")
	} else if cs.Exists && cs.Image == image {
		logs = append(logs, "OK: CatalogSource already points to this image — no change needed (validated)")
	} else if cs.Exists {
		logs = append(logs, "OK: CatalogSource apply validated (would update image)")
	} else {
		logs = append(logs, fmt.Sprintf("OK: CatalogSource apply validated (would create %s)", rhoai.CatalogName))
	}

	switch info := sub.Info; {
	case gitOps.Active():
		channel := kube.NonEmpty(channelOverride, "the one the build publishes")
		if channelOverride != "" {
			channel += " (kept from Git)"
		}
		logs = append(logs, fmt.Sprintf("[DRY-RUN] Would leave the CatalogSource as %s sets it and wait until the catalog serves the build. Then, after the old CSV is gone, would delete and at once recreate Subscription %s with channel %s, keeping its config, approval mode and Argo CD tracking", gitOps.CatalogSpecFrom(), sub.NameToChange(), channel))
	case info.State == "Not Installed" || info.Source == "":
		logs = append(logs, fmt.Sprintf("[DRY-RUN] Would create Subscription %s pointing to %s", sub.NameToChange(), rhoai.CatalogName))
	default:
		logs = append(logs, fmt.Sprintf("[DRY-RUN] Would delete and recreate Subscription %s (%s/%s -> %s), keeping its name, config and approval mode", sub.NameToChange(), info.Source, info.Channel, rhoai.CatalogName))
	}
	if dryRunCSV.Name != "" {
		logs = append(logs, fmt.Sprintf("[DRY-RUN] Would delete CSV %s so OLM installs the selected build", dryRunCSV.Name))
	}

	return &types.OperationResponse{
		Success: true,
		Message: "Dry run complete. No changes were made.",
		Logs:    logs,
	}, nil
}

// lookupTargetBundle returns the operator bundle (CSV name) an FBC image
// ships for its release, read from the image's catalog content. Tests replace
// it to avoid registry calls.
var lookupTargetBundle = func(c *kube.Client, image string) (string, error) {
	content, err := registry.ExtractFBCContent(c.Context(), c, image)
	if err != nil {
		return "", err
	}
	return content.BundleName, nil
}

func RecordUpdateActivity(c *kube.Client, image string, success bool, reason string) {
	record.Activity(c, types.ActivityEntry{
		Timestamp: kube.NowRFC3339(),
		User:      kube.GetUser(c),
		Action:    "update",
		Detail:    image,
		Success:   success,
		Reason:    reason,
	})
}

// ReinstallStreamWithOptions is ReinstallStream with caller confirmations; a
// target older than the installed operator needs opts.AllowDowngrade.
func ReinstallStreamWithOptions(c *kube.Client, targetType, image, channelOverride string, opts OperationOptions, emit func(types.UpdateStepEvent)) (result *types.OperationResponse, opErr error) {
	logs := []string{}
	tracker := &StepTracker{Emit: emit}
	emit = tracker.Send
	var recovery *Recovery
	rs := &reinstallChecks{
		recordActivity:  true,
		stableSource:    catalog.StableSource(),
		activityTarget:  image,
		isNightly:       targetType == "nightly" || targetType == "custom",
		channelOverride: channelOverride,
	}
	defer func() {
		tracker.Finish(c, &result, &opErr, logs, recovery, func(ok bool, reason string) {
			if rs.recordActivity {
				recordReinstallActivity(c, targetType, rs.activityTarget, ok, reason)
			}
		})
	}()
	fail := func(msg, code string) (*types.OperationResponse, error) {
		logs = append(logs, msg)
		return &types.OperationResponse{Success: false, Message: msg, Logs: logs, ErrorCode: code}, nil
	}

	// --- Step 1: validate_target ---
	if r, err := reinstallCheckRequest(c, targetType, image, opts, rs, &logs, emit, fail); r != nil || err != nil {
		return r, err
	}
	if r, err := reinstallResolveTarget(c, targetType, image, rs, &logs, emit, fail); r != nil || err != nil {
		return r, err
	}
	if r, err := reinstallCheckDowngrade(c, opts, rs, &logs, fail); r != nil || err != nil {
		return r, err
	}
	if r, err := reinstallCaptureRecovery(c, rs, &logs, emit, fail); r != nil || err != nil {
		return r, err
	}
	isNightly, csv, captured := rs.isNightly, rs.csv, rs.captured

	// --- Step 2: save_snapshot ---
	saveSnapshotStep(c, &logs, emit)

	recovery = captured
	if note := captured.RecordedNote(); note != "" {
		logs = append(logs, note)
	}

	// --- Steps 3-5: delete_catalog_source, delete_subscription, delete_csv ---
	if r, err := reinstallRemoveOperator(c, csv, recovery, &logs, emit, fail); r != nil || err != nil {
		return r, err
	}

	// --- Steps 6-8: cleanup_webhooks, patch_crds, wait_propagation ---
	if r, err := reinstallCleanUp(c, &logs, emit); r != nil || err != nil {
		return r, err
	}

	// --- Steps 9+ diverge for stable vs nightly ---
	if isNightly {
		result, opErr = reinstallNightlySteps(c, image, rs.channelOverride, rs.approveCSV, recovery, logs, emit)
	} else {
		result, opErr = reinstallStableSteps(c, rs.stableSource, rs.stableChannel, rs.approveCSV, recovery, logs, emit)
	}
	if rs.downgraded && result != nil && result.Success {
		result.Message = strings.TrimSpace(result.Message + " " + downgradeNote)
		result.Logs = append(result.Logs, "Note: "+downgradeNote)
	}
	return result, opErr
}

// reinstallChecks is Install a different build's request and what its
// validate_target checks found, for the steps after them. The deferred
// activity record reads recordActivity and activityTarget.
type reinstallChecks struct {
	isNightly      bool
	recordActivity bool
	activityTarget string
	// channelOverride: the channel asked for, then the nightly catalog's.
	channelOverride             string
	stableSource, stableChannel string
	revertDashboard             bool
	// targetCSV is the CSV to install; approveCSV the exact CSV a
	// Manual-approval InstallPlan may install.
	targetCSV, approveCSV string
	targetCRDs            map[string][]string
	// sub is RHOAI's Subscription, found by its package: the install
	// deletes it and creates it again under its name.
	sub rhoai.SubscriptionDetails
	csv types.CSVInfo
	// validated is validate_target's success message, crdWarning the CRD
	// warning shown with it; downgraded: a confirmed downgrade.
	validated, crdWarning string
	downgraded            bool
	captured              *Recovery
}

// reinstallCheckRequest checks the build asked for, Argo CD and Dashboard
// Dev. It returns a nil response to go on.
func reinstallCheckRequest(c *kube.Client, targetType, image string, opts OperationOptions, rs *reinstallChecks, logs *[]string, emit func(types.UpdateStepEvent), fail func(msg, code string) (*types.OperationResponse, error)) (*types.OperationResponse, error) {
	isNightly := rs.isNightly
	emit(types.UpdateStepEvent{Step: "validate_target", Status: "running", Message: "Validating the build to install"})
	if targetType != "stable" && targetType != "nightly" && targetType != "custom" {
		rs.recordActivity = false
		return fail("Invalid build to install", "validation")
	}
	if isNightly && image == "" {
		rs.recordActivity = false
		return fail("An FBC image is required", "validation")
	}
	sub, problem, subErr := subscriptionToChange(c)
	if problem != "" {
		// A refusal (several Subscriptions) records no activity, as the
		// other refusals before the first change; a failed read does.
		rs.recordActivity = subErr != nil
		return fail(problem, kube.ErrorCodeOr(subErr, "prerequisites"))
	}
	rs.sub = sub
	if g, err := argo.ReadOperatorGitOps(c, sub); err != nil {
		return fail("Cannot check whether Argo CD manages the operator: "+err.Error()+". Nothing was changed.", kube.ErrorCodeFromK8sErr(err))
	} else if msg := g.Refusal("Install a different build", "the Subscription and the catalog for several minutes"); msg != "" {
		rs.recordActivity = false
		return fail(msg+" Update works with Argo CD: it installs the build the catalog serves and keeps the channel Git sets.", kube.ErrorCodeGitOpsManaged)
	}
	refusal, revertDashboard, guardErr := dashboardDevGuard(c, opts, "Install a different build")
	if guardErr != nil {
		return fail(guardErr.Error(), kube.ErrorCodeFromK8sErr(guardErr))
	}
	if refusal != "" {
		rs.recordActivity = false
		return fail(refusal, ErrorCodeDashboardDevActive)
	}
	if !revertDashboard {
		if note := dashboardPRNote(c); note != "" {
			*logs = append(*logs, note)
		}
	}
	rs.revertDashboard = revertDashboard
	return nil, nil
}

// reinstallResolveTarget finds the CSV to install (the nightly catalog's
// head, verified in a temporary catalog, or the GA release's) and reads the
// installed one; it ends the run when the healthy GA release is installed
// already. It returns a nil response to go on.
func reinstallResolveTarget(c *kube.Client, targetType, image string, rs *reinstallChecks, logs *[]string, emit func(types.UpdateStepEvent), fail func(msg, code string) (*types.OperationResponse, error)) (*types.OperationResponse, error) {
	isNightly, channelOverride, stableSource, stableChannel := rs.isNightly, rs.channelOverride, rs.stableSource, rs.stableChannel
	if targetType == "custom" {
		*logs = append(*logs, "Using the supplied FBC image exactly; a digest pins the selected build even if its tag has moved")
	}
	targetCSV := ""
	// approveCSV is the exact CSV a Manual-approval InstallPlan may install.
	approveCSV := ""
	var targetCRDs map[string][]string
	if isNightly {
		emit(types.UpdateStepEvent{Step: "validate_target", Status: "running", Message: "Verifying the selected catalog image"})
		target, err := catalog.PreflightReinstall(c, image, channelOverride)
		if err != nil {
			if c.Context().Err() != nil {
				return &types.OperationResponse{Success: false, Message: "Operation stopped while verifying the catalog image; the current operator was not removed", Logs: *logs}, c.Context().Err()
			}
			code := "validation"
			if catalog.IsImagePullError(err) {
				code = "catalog_image_pull"
			}
			return fail(catalog.WithPullFailureLead(err, "Replacement catalog validation failed; current operator was not removed: "+err.Error()), code)
		}
		channelOverride = target.Channel
		targetCSV = target.HeadCSV
		approveCSV = target.HeadCSV
		targetCRDs = target.OwnedCRDs
		*logs = append(*logs, fmt.Sprintf("Replacement catalog verified before cleanup (channel: %s, head: %s)", target.Channel, target.HeadCSV))
	}

	sub := rs.sub.Info

	if !isNightly {
		// No Subscription is fine: a fresh cluster, or one where an
		// interrupted operation removed it. The stable target comes from the
		// stable catalog, and the Subscription settings recorded before the
		// last operation (if any) are carried over.
		if sub.State == "Not Installed" {
			*logs = append(*logs, "No operator Subscription exists; installing creates one for the stable channel")
		}
		target, discoveryErr := catalog.ResolveStableTarget(c)
		if discoveryErr != nil {
			return fail(fmt.Sprintf("Cannot determine the GA release to install: %v", discoveryErr), "validation")
		}
		stableSource, stableChannel = target.Source, target.Channel
		rs.activityTarget = stableSource + "/" + stableChannel
		targetCSV = rhoai.Package + "." + target.Version
		approveCSV = kube.NonEmpty(target.HeadCSV, targetCSV)
		targetCRDs = target.OwnedCRDs
		*logs = append(*logs, fmt.Sprintf("Catalog target: %s / %s (GA %s)", stableSource, stableChannel, target.Version))
	}

	csv, csvErr := rhoai.CSVForInstalledName(c, rs.sub.InstalledCSV)
	if csvErr != nil {
		return fail("Cannot identify installed CSV: "+csvErr.Error(), kube.ErrorCodeOr(csvErr, "prerequisites"))
	}

	// Already on the stable target: nothing to do when that install is
	// healthy and current. A Failed, Pending or outdated install on the same
	// channel is reinstalled; Refresh is not offered on stable.
	if !isNightly && sub.Source == stableSource && sub.Channel == stableChannel {
		if csv.Phase == "Succeeded" && (csv.Version == "" || csv.Version == strings.TrimPrefix(targetCSV, rhoai.Package+".")) {
			rs.recordActivity = false
			msg := "Already on the GA release. Nothing to install."
			*logs = append(*logs, fmt.Sprintf("Subscription is already %s / %s and %s is Succeeded", stableSource, stableChannel, csv.Name))
			emit(types.UpdateStepEvent{Step: "validate_target", Status: "skipped", Message: msg})
			return &types.OperationResponse{Success: true, Message: msg, Logs: *logs}, nil
		}
		*logs = append(*logs, fmt.Sprintf("Already subscribed to %s / %s, but the operator is not a healthy %s (CSV %q, phase %s); installing it again",
			stableSource, stableChannel, strings.TrimPrefix(targetCSV, rhoai.Package+"."), csv.Name, csv.Phase))
	}

	ogLogs, ogProblem, ogCode := EnsureNamespaceAndGroup(c, false)
	*logs = append(*logs, ogLogs...)
	if ogProblem != "" {
		return fail(ogProblem, ogCode)
	}

	if isNightly {
		*logs = append(*logs, fmt.Sprintf("Installing the nightly build: %s", image))
	} else {
		*logs = append(*logs, fmt.Sprintf("Installing the GA release: %s/%s -> %s/%s", sub.Source, sub.Channel, stableSource, stableChannel))
	}
	rs.channelOverride, rs.stableSource, rs.stableChannel = channelOverride, stableSource, stableChannel
	rs.targetCSV, rs.approveCSV, rs.targetCRDs, rs.csv = targetCSV, approveCSV, targetCRDs, csv
	return nil, nil
}

// reinstallCheckDowngrade compares the target with the installed CSV and,
// for a possible downgrade, the live CRDs' stored versions; a downgrade
// needs opts.AllowDowngrade. It returns a nil response to go on.
func reinstallCheckDowngrade(c *kube.Client, opts OperationOptions, rs *reinstallChecks, logs *[]string, fail func(msg, code string) (*types.OperationResponse, error)) (*types.OperationResponse, error) {
	csv, targetCSV, targetCRDs := rs.csv, rs.targetCSV, rs.targetCRDs
	validated := "Build to install validated"
	verdict, reason := CompareWithInstalled(csv, targetCSV)
	// crdWarning is shown in the downgrade confirmation and the result.
	crdWarning := ""
	// downgraded: a confirmed install of an older operator over newer
	// resources; the result then carries downgradeNote.
	downgraded := false
	if verdict == VerdictOlder || verdict == VerdictUnknown {
		// A possible downgrade: OLM fails it in the CRD step when the older
		// bundle drops a version the live CRDs still store, after the
		// current operator is already gone (the restore then brings the
		// previous operator back). The catalog only gives the CSV's
		// customresourcedefinitions.owned[].version, which names the
		// version the CSV describes, not every version of the bundled CRD's
		// spec.versions (Operator SDK CSV markers), so a missing version is
		// a warning, never a refusal.
		if targetCRDs == nil {
			*logs = append(*logs, "Warning: the catalog does not list the CRD versions of "+displayCSV(targetCSV)+", so the stored versions of the live CRDs were not checked. If the older bundle drops a stored version, OLM fails the install and the previous operator is restored.")
			validated += " (CRD stored versions not checked)"
		} else if conflicts, err := storedVersionConflicts(c, targetCRDs); err != nil {
			crdWarning = fmt.Sprintf("The stored versions of the live CRDs could not be compared with %s: %v.", displayCSV(targetCSV), err)
		} else if len(conflicts) > 0 {
			crdWarning = fmt.Sprintf("%s may not serve every version the live CRDs store: %s. Its CSV describes only those versions, and its bundled CRDs may still serve more; if they do not, OLM fails the InstallPlan (risk of data loss) and the previous operator is restored.", displayCSV(targetCSV), strings.Join(conflicts, "; "))
		} else {
			*logs = append(*logs, "OK: the target CSV describes every stored version of the live CRDs")
		}
		if crdWarning != "" {
			*logs = append(*logs, "Warning: "+crdWarning)
			validated += " (CRD stored versions: see warning)"
		}
	}
	switch verdict {
	case VerdictOlder:
		if !opts.AllowDowngrade {
			rs.recordActivity = false
			return fail(fmt.Sprintf("The target %s is older than the installed %s. OLM cannot downgrade an operator: Install a different build would remove the operator and install the older version. %s Nothing was changed. Confirm the downgrade to continue.%s", targetCSV, csv.Name, downgradeCRDEffects, spaced(crdWarning)), ErrorCodeDowngrade)
		}
		downgraded = true
		*logs = append(*logs, fmt.Sprintf("Warning: downgrade confirmed: %s -> %s. %s", csv.Name, targetCSV, downgradeCRDEffects))
		validated += fmt.Sprintf(" (downgrade: %s -> %s)", csv.Name, targetCSV)
	case VerdictUnknown:
		// Fail closed: an unreadable version must not let a downgrade through.
		if !opts.AllowDowngrade {
			rs.recordActivity = false
			return fail(fmt.Sprintf("Cannot tell whether the target %s is older than the installed %s: %s. OLM cannot downgrade an operator; if it is older: %s Nothing was changed. Confirm to continue anyway.%s", displayCSV(targetCSV), csv.Name, reason, downgradeCRDEffects, spaced(crdWarning)), ErrorCodeDowngrade)
		}
		*logs = append(*logs, fmt.Sprintf("Warning: version comparison not possible (%s); continuing as confirmed: %s -> %s", reason, csv.Name, displayCSV(targetCSV)))
		validated += fmt.Sprintf(" (confirmed: %s -> %s, version unknown)", csv.Name, displayCSV(targetCSV))
	}
	rs.validated, rs.crdWarning, rs.downgraded = validated, crdWarning, downgraded
	return nil, nil
}

// reinstallCaptureRecovery records what a failed install restores, then
// ends the Dashboard Dev session, the last thing before the first change,
// and ends validate_target. It returns a nil response to go on.
func reinstallCaptureRecovery(c *kube.Client, rs *reinstallChecks, logs *[]string, emit func(types.UpdateStepEvent), fail func(msg, code string) (*types.OperationResponse, error)) (*types.OperationResponse, error) {
	revertDashboard, validated, crdWarning := rs.revertDashboard, rs.validated, rs.crdWarning
	// Every refusal runs before the first change, including ending the
	// Dashboard Dev session, so "Nothing was changed" stays true.
	captured, recoveryErr := CaptureRecovery(c, rs.sub.NameToChange())
	if recoveryErr != nil {
		return fail(recoveryErr.Error()+". Nothing was changed.", kube.ErrorCodeOr(recoveryErr, "prerequisites"))
	}
	if revertDashboard {
		emit(types.UpdateStepEvent{Step: "validate_target", Status: "running", Message: "Ending the Dashboard Dev session"})
		note, err := dashdev.RevertForOperationNote(c)
		if err != nil {
			return fail("Could not end the Dashboard Dev session, so the install was not started: "+err.Error(), ErrorCodeDashboardDevActive)
		}
		*logs = append(*logs, "OK: "+kube.NonEmpty(note, "No Dashboard Dev override was left to end"))
		captured.dashboardDevEnded = true
	}
	emit(types.UpdateStepEvent{Step: "validate_target", Status: "success", Message: validated, Detail: crdWarning})
	rs.captured = captured
	return nil, nil
}

// reinstallRemoveOperator is Install a different build's
// delete_catalog_source, delete_subscription and delete_csv steps. It
// returns a nil response to go on.
func reinstallRemoveOperator(c *kube.Client, csv types.CSVInfo, recovery *Recovery, logs *[]string, emit func(types.UpdateStepEvent), fail func(msg, code string) (*types.OperationResponse, error)) (*types.OperationResponse, error) {
	// The first change of the removal: the Subscription is recorded, pending,
	// before anything is deleted.
	if err := recordBeforeDelete(c, recovery.Subscription); err != nil {
		return fail(sentence(err)+" "+recovery.notChanged("The operator and the catalog were not changed."), kube.ErrorCodeOr(err, "prerequisites"))
	}

	// --- Step 3: delete_catalog_source ---
	emit(types.UpdateStepEvent{Step: "delete_catalog_source", Status: "running", Message: "Removing nightly CatalogSource"})
	csPath := rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "catalogsources", rhoai.CatalogNS, rhoai.CatalogName)
	switch existed, delErr := c.DeleteIfExists(csPath); {
	case delErr != nil:
		return fail("Cannot remove nightly CatalogSource: "+delErr.Error(), kube.ErrorCodeFromK8sErr(delErr))
	case !existed:
		*logs = append(*logs, "OK: nightly CatalogSource already absent")
		emit(types.UpdateStepEvent{Step: "delete_catalog_source", Status: "skipped", Message: "Nightly CatalogSource already absent"})
	default:
		recovery.NoteCatalogChanged()
		*logs = append(*logs, "OK: nightly CatalogSource deleted")
		emit(types.UpdateStepEvent{Step: "delete_catalog_source", Status: "success", Message: "Nightly CatalogSource deleted"})
	}

	// --- Step 4: delete_subscription ---
	emit(types.UpdateStepEvent{Step: "delete_subscription", Status: "running", Message: "Removing operator Subscription"})
	switch existed, delErr := c.DeleteIfExists(subscriptionPath(recovery)); {
	case delErr != nil:
		return fail(fmt.Sprintf("Failed to delete Subscription: %v", delErr), kube.ErrorCodeFromK8sErr(delErr))
	case !existed:
		*logs = append(*logs, "OK: Subscription already absent")
		emit(types.UpdateStepEvent{Step: "delete_subscription", Status: "skipped", Message: "Subscription already absent"})
	default:
		recovery.SubscriptionChanged = true
		*logs = append(*logs, "OK: Subscription deleted")
		emit(types.UpdateStepEvent{Step: "delete_subscription", Status: "success", Message: "Subscription deleted"})
	}

	// --- Step 5: delete_csv ---
	emit(types.UpdateStepEvent{Step: "delete_csv", Status: "running", Message: "Removing current CSV"})
	if csv.Name != "" {
		deleted, gone, err := recovery.deleteReviewedCSV(c, csv.Name)
		switch {
		case errors.Is(err, errReplacedMeanwhile):
			return fail(reviewedCSVChanged(csv.Name), "conflict")
		case err != nil:
			return fail("Cannot delete current CSV: "+err.Error(), kube.ErrorCodeFromK8sErr(err))
		case !gone:
			gone, err = recovery.waitForReviewedCSVGone(c, deleted)
			switch {
			case errors.Is(err, errReplacedMeanwhile):
				return fail(csvReplacedAfterDelete(csv.Name), "conflict")
			case err != nil:
				return &types.OperationResponse{Success: false, Message: "Operation stopped while waiting for the current CSV to be deleted", Logs: *logs}, err
			}
		}
		if gone {
			*logs = append(*logs, "OK: CSV "+csv.Name+" deleted")
		} else {
			*logs = append(*logs, fmt.Sprintf("Warning: CSV %s is still being deleted after %s; continuing", csv.Name, csvDeletionTimeout))
		}
		emit(types.UpdateStepEvent{Step: "delete_csv", Status: "success", Message: "CSV removed: " + csv.Name})
	} else {
		emit(types.UpdateStepEvent{Step: "delete_csv", Status: "skipped", Message: "No current CSV"})
	}
	return nil, nil
}

// reinstallCleanUp is Install a different build's cleanup_webhooks,
// patch_crds and wait_propagation steps; only a cancelled wait stops it. It
// returns a nil response to go on.
func reinstallCleanUp(c *kube.Client, logs *[]string, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
	// --- Step 6: cleanup_webhooks ---
	// Only configurations that can no longer be served are removed; operand
	// webhooks such as KServe's keep serving while the operator is reinstalled.
	emit(types.UpdateStepEvent{Step: "cleanup_webhooks", Status: "running", Message: "Cleaning up stale webhooks"})
	removedWebhooks := CleanupStaleWebhooksForReinstall(c, logs)
	emit(types.UpdateStepEvent{Step: "cleanup_webhooks", Status: "success", Message: fmt.Sprintf("Removed %d stale webhooks", removedWebhooks)})

	// --- Step 6b: cleanup_stale_component_crs ---
	// After EA↔GA transitions, component CRs can get stuck with finalizers
	// during deletion. Remove finalizers to unblock (K8s finalizer docs pattern).
	unstuckCount, componentWarnings := components.CleanupStuckCRs(c)
	if unstuckCount > 0 {
		*logs = append(*logs, fmt.Sprintf("Unblocked %s by removing finalizers", kube.CountNoun(unstuckCount, "stuck component CR", "stuck component CRs")))
	}
	for _, w := range componentWarnings {
		slog.Warn("stuck component CR cleanup issue", "detail", w)
		*logs = append(*logs, "Warning: "+w)
	}

	// --- Step 7: patch_crds ---
	emit(types.UpdateStepEvent{Step: "patch_crds", Status: "running", Message: "Checking CRD conversion webhooks"})
	patchedCRDs, crdWarnings := patchCRDConversionWebhooks(c)
	*logs = append(*logs, fmt.Sprintf("CRD conversion: %d CRD(s) with a missing conversion Service switched to strategy None (OLM normally does this when the CSV is deleted)", patchedCRDs))
	for _, w := range crdWarnings {
		slog.Warn("CRD conversion patch issue", "detail", w)
		*logs = append(*logs, "Warning: "+w)
	}
	emit(types.UpdateStepEvent{Step: "patch_crds", Status: "success", Message: fmt.Sprintf("Patched %d CRDs", patchedCRDs)})

	// --- Step 8: wait_propagation ---
	emit(types.UpdateStepEvent{Step: "wait_propagation", Status: "running", Message: "Waiting for cleanup to propagate"})
	if err := kube.Clock().Sleep(c.Context(), propagationWait); err != nil {
		return &types.OperationResponse{Success: false, Message: "Operation cancelled during cleanup wait.", Logs: *logs}, err
	}
	*logs = append(*logs, fmt.Sprintf("OK: waited %s for cleanup propagation", propagationWait))
	emit(types.UpdateStepEvent{Step: "wait_propagation", Status: "success", Message: "Cleanup propagated"})
	return nil, nil
}

// downgradeCRDEffects is what a downgrade does to the CRDs. OLM applies
// every CRD of the bundle it installs, so the older bundle's CRDs replace
// the newer ones of the same name.
const downgradeCRDEffects = "OLM replaces the CRDs that ship in the older bundle with their older versions: fields that only the newer version knows can be pruned " +
	"from objects such as the DataScienceCluster, and a CRD that the newer version no longer ships stays at the older schema after you go back (Diagnostics flags it)."

// downgradeNote follows a confirmed downgrade that installed.
const downgradeNote = "An older operator now runs over resources that a newer version created: it may refuse to manage some of them, or stop at upgrade gates. " +
	"Check the Components page and Diagnostics. To go back to the newer version, use Update."

// displayCSV names a target bundle in messages, including an unknown one.
func displayCSV(name string) string {
	if name == "" {
		return "(unknown version)"
	}
	return name
}

// reinstallNightlySteps handles the nightly-specific portion of ReinstallStream:
// create CatalogSource, wait for READY, verify the channel, create the
// Subscription and wait for OLM to install it.
func reinstallNightlySteps(c *kube.Client, image, channel, approveCSV string, recovery *Recovery, logs []string, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
	fail := func(msg, code string) (*types.OperationResponse, error) {
		logs = append(logs, msg)
		return &types.OperationResponse{Success: false, Message: msg, Logs: logs, ErrorCode: code}, nil
	}

	// --- Step 9: create_catalog_source ---
	emit(types.UpdateStepEvent{Step: "create_catalog_source", Status: "running", Message: "Creating CatalogSource with nightly image"})
	csApplyPath := rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "catalogsources", rhoai.CatalogNS, rhoai.CatalogName)
	recovery.NoteCatalogChanged()
	csBody, _, err := c.Apply(csApplyPath, catalog.SourceSpec(image))
	if err != nil {
		return fail(fmt.Sprintf("Failed to create nightly CatalogSource: %v", err), kube.ErrorCodeFromK8sErr(err))
	}
	recovery.NoteCatalogWritten(csBody)
	logs = append(logs, "OK: CatalogSource created with nightly image")
	emit(types.UpdateStepEvent{Step: "create_catalog_source", Status: "success", Message: "CatalogSource created", Detail: image})

	// --- Step 10: wait_catalog_ready ---
	emit(types.UpdateStepEvent{Step: "wait_catalog_ready", Status: "running", Message: "Waiting for CatalogSource to become READY"})
	logs = append(logs, "Waiting for CatalogSource to become READY")
	catalogReady, catalogErr := WaitForNightlyCatalogReady(c, image, emit, &logs)
	if msg, code, stopErr := catalogWaitFailure(catalogReady, catalogErr); msg != "" {
		r, _ := fail(msg, code)
		return r, stopErr
	}
	logs = append(logs, "OK: CatalogSource is READY")
	emit(types.UpdateStepEvent{Step: "wait_catalog_ready", Status: "success", Message: "CatalogSource is READY"})

	// Poll PackageManifest until the nightly catalog's channels appear (same as UpdateStream)
	emit(types.UpdateStepEvent{Step: "detect_channel", Status: "running", Message: "Waiting for catalog channels to refresh"})
	if err := waitForNightlyPackageManifest(c, image, &logs); err != nil {
		return &types.OperationResponse{Success: false, Message: "Operation stopped while waiting for the catalog channels", Logs: logs}, err
	}

	// --- Step 11: detect_channel ---
	emit(types.UpdateStepEvent{Step: "detect_channel", Status: "running", Message: "Detecting target channel"})
	exists, channelErr := ChannelExistsInCatalog(c, channel)
	if channelErr != nil || !exists || channel == "" {
		msg := fmt.Sprintf("Selected channel %q is unavailable in the replacement catalog", channel)
		if channelErr != nil {
			msg = fmt.Sprintf("Cannot verify channel %q in the replacement catalog: %v", channel, channelErr)
		}
		return fail(msg, "channel_detection")
	}
	logs = append(logs, "Verified replacement channel: "+channel)
	emit(types.UpdateStepEvent{Step: "detect_channel", Status: "success", Message: "Verified replacement channel: " + channel, Detail: channel})

	// --- Step 12: create_subscription ---
	emit(types.UpdateStepEvent{Step: "create_subscription", Status: "running", Message: "Creating Subscription to nightly catalog"})
	return withRegistryPullCopy(c)(createSubscriptionAndWait(c, rhoai.CatalogName, channel, "nightly", approveCSV, recovery, logs, emit))
}

// reinstallStableSteps handles the stable-specific portion of ReinstallStream:
// create the Subscription to the stable catalog and wait for OLM to install it.
func reinstallStableSteps(c *kube.Client, stableSource, stableChannel, approveCSV string, recovery *Recovery, logs []string, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
	// --- Step 9: create_subscription ---
	emit(types.UpdateStepEvent{Step: "create_subscription", Status: "running", Message: "Creating fresh Subscription to stable catalog"})
	return withRegistryPullCopy(c)(createSubscriptionAndWait(c, stableSource, stableChannel, "stable", approveCSV, recovery, logs, emit))
}

// createSubscriptionAndWait creates the Reinstall Subscription (keeping the
// previous spec.config and approval mode) and waits for OLM's verdict.
// approveCSV is the only CSV a Manual-approval InstallPlan may install.
func createSubscriptionAndWait(c *kube.Client, source, channel, kind, approveCSV string, recovery *Recovery, logs []string, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
	newSub := BuildSubscription(subscriptionName(recovery), recovery.SubscriptionBase(), source, channel)
	recovery.SubscriptionChanged = true
	applyErr, cancelErr := ApplySubscriptionWithRetry(c, subscriptionPath(recovery), newSub, recovery, func(attempt int, err error, willRetry bool, backoff time.Duration) {
		if willRetry {
			slog.Warn("failed to create Subscription, retrying", "target", kind, "attempt", attempt, "error", err, "backoff", backoff)
			logs = append(logs, fmt.Sprintf("Warning: Subscription creation attempt %d failed: %v -- retrying in %s", attempt, err, backoff))
			emit(types.UpdateStepEvent{Step: "create_subscription", Status: "running", Message: fmt.Sprintf("Attempt %d failed, retrying", attempt)})
		}
	})
	if cancelErr != nil {
		return &types.OperationResponse{Success: false, Message: "Operation cancelled during Subscription creation retry.", Logs: logs}, cancelErr
	}
	if applyErr != nil {
		msg := fmt.Sprintf("Failed to create %s Subscription after 3 attempts: %v", kind, applyErr)
		slog.Error("all attempts to create Subscription failed", "target", kind, "error", applyErr)
		logs = append(logs, msg)
		return &types.OperationResponse{Success: false, Message: msg, Logs: logs, ErrorCode: kube.ErrorCodeFromK8sErr(applyErr)}, nil
	}
	logs = append(logs, fmt.Sprintf("OK: Subscription created (%s / %s, installPlanApproval=%v)", source, channel, newSub["spec"].(map[string]any)["installPlanApproval"]))
	emit(types.UpdateStepEvent{Step: "create_subscription", Status: "success", Message: "Subscription created", Detail: channel})

	// --- verify_installplan: wait for OLM's result ---
	emit(types.UpdateStepEvent{Step: "verify_installplan", Status: "running", Message: "Waiting for OLM to install the operator"})
	logs = append(logs, "Waiting for OLM to install the operator")
	outcome := WaitForInstall(c, emit, &logs, recovery, approveCSV)
	if !outcome.Succeeded {
		recovery.keepNewInstall = outcome.keepNewInstall
		return &types.OperationResponse{Success: false, Message: outcome.Message, Logs: logs, ErrorCode: outcome.ErrorCode}, nil
	}
	emit(types.UpdateStepEvent{Step: "verify_installplan", Status: "success", Message: fmt.Sprintf("Operator installed: %s", outcome.csv), Detail: outcome.csv})
	logs = append(logs, "Install complete. The operator now reconciles the DataScienceCluster; component rollouts can take a few more minutes.")
	return &types.OperationResponse{
		Success: true,
		Message: strings.TrimSpace(fmt.Sprintf("Install of the %s build complete: %s is installed. %s", kind, outcome.csv, outcome.note)),
		Logs:    logs,
	}, nil
}

// CleanupStaleWebhooksForReinstall removes leftover webhook configurations
// with the same rules as the diagnostics fix (stale_webhooks.go), after the
// Subscription and CSV are gone. It never fails the reinstall: a
// configuration that cannot be checked or deleted is kept and logged.
func CleanupStaleWebhooksForReinstall(c *kube.Client, logs *[]string) int {
	scan := components.ScanStaleWebhooks(c)
	if scan.Upgrading != "" {
		*logs = append(*logs, "Webhook cleanup skipped: an operator install is in progress ("+scan.Upgrading+")")
		return 0
	}
	d := components.DeleteStaleWebhookConfigs(c, scan.Verdicts)
	*logs = append(*logs, fmt.Sprintf("Removed %d stale webhook configurations", len(d.Deleted)))
	for _, l := range d.Logs {
		*logs = append(*logs, "  "+l)
	}
	for _, w := range scan.Errors {
		slog.Warn("stale webhook cleanup issue", "detail", w)
		*logs = append(*logs, "Warning: "+w)
	}
	return len(d.Deleted)
}

// patchCRDConversionWebhooks is a safety net for the DSC and DSCI CRDs after
// the CSV was deleted. OLM itself switches a deleted CSV's conversion CRDs to
// strategy None (operator-lifecycle-manager handleClusterServiceVersionDeletion)
// and the next CSV restores the webhook. A CRD is only patched when OLM did
// not do that: no RHOAI CSV exists, the CRD still uses Webhook conversion,
// and the conversion Service is NotFound (requests needing conversion would
// fail). While a CSV exists, OLM's install check would treat a patched CRD as
// unhealthy and reinstall the operator, so nothing is changed then. The
// webhook settings are cleared in the same patch because the API server
// rejects strategy None while webhook is still set (server-side dry run on
// OpenShift 4.22). A CRD that does not exist is skipped.
func patchCRDConversionWebhooks(c *kube.Client) (int, []string) {
	crds := []string{
		"datascienceclusters.datasciencecluster.opendatahub.io",
		"dscinitializations.dscinitialization.opendatahub.io",
	}
	if exists, err := rhoaiCSVExists(c); err != nil || exists {
		if err != nil {
			return 0, []string{"cannot check for an RHOAI CSV, CRD conversion left unchanged: " + err.Error()}
		}
		return 0, nil
	}
	patchData := []byte(`{"spec":{"conversion":{"strategy":"None","webhook":null}}}`)
	count := 0
	var warnings []string
	for _, crd := range crds {
		path := rhoai.ClusterPath("apiextensions.k8s.io/v1", "customresourcedefinitions", crd)
		var obj struct {
			Spec struct {
				Conversion struct {
					Strategy string `json:"strategy"`
					Webhook  struct {
						ClientConfig struct {
							Service struct {
								Name      string `json:"name"`
								Namespace string `json:"namespace"`
							} `json:"service"`
						} `json:"clientConfig"`
					} `json:"webhook"`
				} `json:"conversion"`
			} `json:"spec"`
		}
		found, err := c.GetIntoOptional(path, &obj)
		if err != nil {
			if kube.IsDecodeError(err) {
				warnings = append(warnings, fmt.Sprintf("parse CRD %s: %v", crd, err))
				continue
			}
			warnings = append(warnings, fmt.Sprintf("read CRD %s: %v", crd, err))
			continue
		}
		if !found {
			continue
		}
		conv := obj.Spec.Conversion
		svc := conv.Webhook.ClientConfig.Service
		if conv.Strategy != "Webhook" || svc.Name == "" || svc.Namespace == "" {
			continue
		}
		if _, _, err := c.Get(rhoai.NamespacedPath("v1", "services", svc.Namespace, svc.Name)); !kube.IsK8sNotFound(err) {
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("check conversion Service of CRD %s: %v", crd, err))
			}
			continue
		}
		if _, _, err := c.Patch(path, patchData); err != nil {
			warnings = append(warnings, fmt.Sprintf("patch conversion of CRD %s: %v", crd, err))
			continue
		}
		count++
	}
	return count, warnings
}

// rhoaiCSVExists reports whether any (non-copied) RHOAI CSV is in the
// operator namespace.
func rhoaiCSVExists(c *kube.Client) (bool, error) {
	var list struct {
		Items []struct {
			Metadata struct {
				Name   string            `json:"name"`
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
		} `json:"items"`
	}
	found, err := c.GetIntoOptional(rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "clusterserviceversions", rhoai.SubNS, ""), &list)
	if err != nil {
		return false, err
	}
	if !found {
		return false, nil
	}
	for _, item := range list.Items {
		if strings.HasPrefix(item.Metadata.Name, rhoai.Package+".") && item.Metadata.Labels["olm.copiedFrom"] == "" {
			return true, nil
		}
	}
	return false, nil
}

func recordRefreshActivity(c *kube.Client, csvName string, success bool, reason string) {
	record.Activity(c, types.ActivityEntry{
		Timestamp: kube.NowRFC3339(),
		User:      kube.GetUser(c),
		Action:    "refresh",
		Detail:    csvName,
		Success:   success,
		Reason:    reason,
	})
}

func recordReinstallActivity(c *kube.Client, targetType, image string, success bool, reason string) {
	detail := fmt.Sprintf("to latest GA from %s", catalog.StableSource())
	if targetType == "stable" && image != "" {
		detail = "to " + image
	} else if targetType == "nightly" || targetType == "custom" {
		detail = fmt.Sprintf("to %s %s", targetType, image)
	}
	record.Activity(c, types.ActivityEntry{
		Timestamp: kube.NowRFC3339(),
		User:      kube.GetUser(c),
		Action:    "reinstall",
		Detail:    detail,
		Success:   success,
		Reason:    reason,
	})
}

// RefreshStreamWithOptions is RefreshOperatorStream with caller
// confirmations; see OperationOptions.
func RefreshStreamWithOptions(c *kube.Client, opts OperationOptions, emit func(types.UpdateStepEvent)) (result *types.OperationResponse, opErr error) {
	logs := []string{}
	tracker := &StepTracker{Emit: emit}
	emit = tracker.Send
	var recovery *Recovery
	csvName := ""
	recordActivity := true
	defer func() {
		tracker.Finish(c, &result, &opErr, logs, recovery, func(ok bool, reason string) {
			if recordActivity {
				recordRefreshActivity(c, csvName, ok, reason)
			}
		})
	}()
	fail := func(msg, code string) (*types.OperationResponse, error) {
		logs = append(logs, msg)
		return &types.OperationResponse{Success: false, Message: msg, Logs: logs, ErrorCode: code}, nil
	}

	// --- Step 1: verify_csv ---
	emit(types.UpdateStepEvent{Step: "verify_csv", Status: "running", Message: "Verifying operator is installed"})

	found, problem, err := subscriptionToChange(c)
	if problem != "" {
		// As in Install a different build: a refusal records no activity,
		// a failed read does.
		recordActivity = err != nil
		return fail(problem, kube.ErrorCodeOr(err, "prerequisites"))
	}
	if g, err := argo.ReadOperatorGitOps(c, found); err != nil {
		return fail("Cannot check whether Argo CD manages the operator: "+err.Error()+". Nothing was changed.", kube.ErrorCodeFromK8sErr(err))
	} else if msg := g.Refusal("Re-deploy", "the Subscription until the old CSV is gone"); msg != "" {
		recordActivity = false
		return fail(msg+" To re-deploy the installed build, run Update: it installs the build the catalog serves again.", kube.ErrorCodeGitOpsManaged)
	}

	csv, err := rhoai.CSVForInstalledName(c, found.InstalledCSV)
	if err != nil {
		return fail(fmt.Sprintf("Failed to look up CSV: %v", err), kube.ErrorCodeOr(err, "prerequisites"))
	}
	sub := found.Info
	subMissing := sub.State == "Not Installed"
	// target is the CSV Refresh re-deploys: the installed one or, when an
	// interrupted operation removed the Subscription and CSV, the one
	// recorded before that operation.
	target := csv.Name
	var recorded *record.SubscriptionSnapshot
	if subMissing {
		recorded, err = record.LoadSubscriptionSnapshot(c)
		if err != nil {
			return fail(fmt.Sprintf("Failed to read the recorded Subscription: %v", err), kube.ErrorCodeOr(err, "prerequisites"))
		}
	}
	if csv.Name == "" {
		switch {
		case !subMissing:
			recordActivity = false
			msg := "No RHOAI operator CSV found. The operator may still be installing -- check the status and try again once the CSV appears."
			logs = append(logs, "No CSV with displayName 'Red Hat OpenShift AI' found in the "+rhoai.SubNS+" namespace.")
			emit(types.UpdateStepEvent{Step: "verify_csv", Status: "success", Message: msg})
			return &types.OperationResponse{Success: true, Message: msg, Logs: logs}, nil
		case recorded == nil || recorded.InstalledCSV == "":
			recordActivity = false
			return fail("No RHOAI operator is installed and no previous Subscription is recorded, so there is nothing to refresh. Nothing was changed. Use Update or Install a different build to install the operator.", "prerequisites")
		}
		target = recorded.InstalledCSV
		logs = append(logs, fmt.Sprintf("No Subscription and no CSV exist (an earlier operation was interrupted). Re-installing %s with the Subscription recorded at %s.", target, recorded.RecordedAt))
	}
	csvName = target
	if csv.Name != "" {
		logs = append(logs, fmt.Sprintf("Current CSV: %s (%s)", csv.Name, csv.Phase))
	}
	refusal, revertDashboard, guardErr := dashboardDevGuard(c, opts, "Refresh")
	if guardErr != nil {
		return fail(guardErr.Error(), kube.ErrorCodeFromK8sErr(guardErr))
	}
	if refusal != "" {
		recordActivity = false
		return fail(refusal, ErrorCodeDashboardDevActive)
	}
	emit(types.UpdateStepEvent{Step: "verify_csv", Status: "success", Message: fmt.Sprintf("CSV to re-deploy: %s", target), Detail: target})

	// --- Step 2: save_snapshot ---
	emit(types.UpdateStepEvent{Step: "save_snapshot", Status: "running", Message: "Saving deployment snapshot"})
	if snapErr := components.SaveDeploymentSnapshot(c); snapErr != nil {
		slog.Warn("failed to save deployment snapshot", "error", snapErr)
		logs = append(logs, fmt.Sprintf("Warning: failed to save deployment snapshot: %v", snapErr))
		emit(types.UpdateStepEvent{Step: "save_snapshot", Status: "success", Message: "Snapshot save failed (non-fatal)", Detail: snapErr.Error()})
	} else {
		logs = append(logs, "OK: Deployment snapshot saved")
		emit(types.UpdateStepEvent{Step: "save_snapshot", Status: "success", Message: "Snapshot saved"})
	}

	// --- Step 3: get_subscription ---
	emit(types.UpdateStepEvent{Step: "get_subscription", Status: "running", Message: "Reading current Subscription"})
	if subMissing && recorded != nil {
		// A crash between deleting and recreating the Subscription leaves
		// none; the spec recorded before that operation is used instead.
		spec := recorded.Spec
		sub.Source, _ = spec["source"].(string)
		sub.Channel, _ = spec["channel"].(string)
		logs = append(logs, fmt.Sprintf("No Subscription exists; using the one recorded at %s", recorded.RecordedAt))
	}
	if sub.Source == "" || sub.Channel == "" {
		// Refresh recreates the Subscription from its own source and channel;
		// without them it would leave the operator uninstalled.
		return fail("The operator Subscription is missing or has no source/channel, and none was recorded, so it cannot be recreated. Nothing was changed; use Install a different build instead.", "prerequisites")
	}
	logs = append(logs, fmt.Sprintf("Subscription: source=%s, channel=%s", sub.Source, sub.Channel))

	// If anything below fails, restore the previous Subscription so OLM
	// reinstalls the operator, as Update and Reinstall do.
	captured, recoveryErr := CaptureRecovery(c, found.NameToChange())
	if recoveryErr != nil {
		return fail(recoveryErr.Error()+". Nothing was changed.", kube.ErrorCodeOr(recoveryErr, "prerequisites"))
	}

	// Refresh re-deploys the installed version, so it must not become an
	// upgrade. A new Subscription without startingCSV installs the channel
	// head (OLM). With Manual approval the recreated Subscription pins
	// startingCSV to the installed CSV and only that InstallPlan is
	// approved; Manual approval then keeps OLM from upgrading past it (the
	// OpenShift procedure for installing a specific Operator version). With
	// Automatic approval OLM would upgrade right after any pin, so Refresh
	// only runs when the channel head is the installed CSV.
	manual := false
	if spec, ok := captured.SubscriptionBase()["spec"].(map[string]any); ok {
		manual = spec["installPlanApproval"] == "Manual"
	}
	if !manual {
		head, headErr := channelHeadCSV(c, sub.Source, sub.Channel)
		switch {
		case headErr != nil:
			return fail(fmt.Sprintf("Cannot check which version channel %s of %s would install, so Refresh cannot confirm it re-deploys %s: %v. Nothing was changed.", sub.Channel, sub.Source, target, headErr), "prerequisites")
		case head != target:
			recordActivity = false
			return fail(fmt.Sprintf("Refresh re-deploys %s, but channel %s of %s now installs %s, so recreating the Subscription would change the version. Nothing was changed. Use Update or Install a different build to move to %s.", target, sub.Channel, sub.Source, kube.NonEmpty(head, "nothing"), kube.NonEmpty(head, "another version")), "validation")
		}
		logs = append(logs, fmt.Sprintf("OK: channel %s still installs %s", sub.Channel, target))
	}
	if revertDashboard {
		note, err := dashdev.RevertForOperationNote(c)
		if err != nil {
			return fail("Could not end the Dashboard Dev session, so the refresh was not started: "+err.Error(), ErrorCodeDashboardDevActive)
		}
		logs = append(logs, "OK: "+kube.NonEmpty(note, "No Dashboard Dev override was left to end"))
		captured.dashboardDevEnded = true
	}
	recovery = captured
	emit(types.UpdateStepEvent{Step: "get_subscription", Status: "success", Message: fmt.Sprintf("Subscription: %s/%s", sub.Source, sub.Channel), Detail: sub.Channel})

	// --- Step 4: delete_subscription ---
	// The Subscription goes first: with it still in place, OLM would start a
	// new InstallPlan as soon as the CSV disappears, and deleting the
	// Subscription afterwards would garbage-collect that plan mid-install.
	emit(types.UpdateStepEvent{Step: "delete_subscription", Status: "running", Message: "Deleting Subscription"})
	if err := recordBeforeDelete(c, recovery.Subscription); err != nil {
		return fail(sentence(err)+" "+recovery.notChanged("The operator was not changed."), kube.ErrorCodeOr(err, "prerequisites"))
	}
	if _, subDelErr := c.DeleteIfExists(subscriptionPath(recovery)); subDelErr != nil {
		return fail(fmt.Sprintf("Failed to delete Subscription: %v", subDelErr), kube.ErrorCodeFromK8sErr(subDelErr))
	}
	recovery.SubscriptionChanged = true
	logs = append(logs, "OK: Subscription deleted")
	emit(types.UpdateStepEvent{Step: "delete_subscription", Status: "success", Message: "Subscription deleted"})

	// --- Step 5: delete_csv ---
	var deletedCSV rhoaiCSV
	var deletedGone bool
	if csv.Name == "" {
		emit(types.UpdateStepEvent{Step: "delete_csv", Status: "skipped", Message: "No current CSV"})
	} else {
		emit(types.UpdateStepEvent{Step: "delete_csv", Status: "running", Message: "Deleting CSV to trigger a fresh install"})
		logs = append(logs, fmt.Sprintf("Deleting CSV %s", csv.Name))
		deleted, gone, csvDelErr := recovery.deleteReviewedCSV(c, csv.Name)
		switch {
		case errors.Is(csvDelErr, errReplacedMeanwhile):
			return fail(reviewedCSVChanged(csv.Name), "conflict")
		case csvDelErr != nil:
			return fail(fmt.Sprintf("Failed to delete CSV %s: %v", csv.Name, csvDelErr), kube.ErrorCodeFromK8sErr(csvDelErr))
		}
		deletedCSV, deletedGone = deleted, gone
		emit(types.UpdateStepEvent{Step: "delete_csv", Status: "success", Message: fmt.Sprintf("CSV %s deleted", csv.Name)})
	}

	// --- Step 6: wait_cleanup ---
	emit(types.UpdateStepEvent{Step: "wait_cleanup", Status: "running", Message: "Waiting for the CSV to be removed"})
	if csv.Name != "" {
		gone := deletedGone
		var err error
		if !gone {
			gone, err = recovery.waitForReviewedCSVGone(c, deletedCSV)
		}
		if errors.Is(err, errReplacedMeanwhile) {
			return fail(csvReplacedAfterDelete(csv.Name), "conflict")
		}
		if err != nil {
			return &types.OperationResponse{Success: false, Message: "Operation cancelled while waiting for the CSV to be removed.", Logs: logs}, err
		}
		if gone {
			logs = append(logs, "OK: CSV deleted")
		} else {
			logs = append(logs, fmt.Sprintf("Warning: CSV %s is still being deleted after %s; continuing", csv.Name, csvDeletionTimeout))
		}
	}
	if err := kube.Clock().Sleep(c.Context(), refreshCleanupWait); err != nil {
		return &types.OperationResponse{Success: false, Message: "Operation cancelled during cleanup wait.", Logs: logs}, err
	}
	emit(types.UpdateStepEvent{Step: "wait_cleanup", Status: "success", Message: "Cleanup propagated"})

	// --- Step 7: recreate_subscription ---
	emit(types.UpdateStepEvent{Step: "recreate_subscription", Status: "running", Message: "Recreating Subscription"})
	logs = append(logs, "Recreating Subscription")
	newSub := BuildSubscription(subscriptionName(recovery), recovery.SubscriptionBase(), sub.Source, sub.Channel)
	if manual {
		newSub["spec"].(map[string]any)["startingCSV"] = target
		logs = append(logs, fmt.Sprintf("The Subscription uses Manual approval: startingCSV is pinned to %s and only its InstallPlan is approved", target))
	}
	applyErr, cancelErr := ApplySubscriptionWithRetry(c, subscriptionPath(recovery), newSub, recovery, func(attempt int, err error, _ bool, _ time.Duration) {
		slog.Warn("Subscription recreation failed", "attempt", attempt, "error", err)
		logs = append(logs, fmt.Sprintf("  Attempt %d/3 failed: %v", attempt, err))
	})
	if cancelErr != nil {
		return &types.OperationResponse{Success: false, Message: "Operation cancelled during Subscription recreation retry.", Logs: logs}, cancelErr
	}
	if applyErr != nil {
		return fail(fmt.Sprintf("Failed to recreate Subscription after 3 attempts: %v", applyErr), kube.ErrorCodeFromK8sErr(applyErr))
	}
	logs = append(logs, "OK: Subscription recreated")
	emit(types.UpdateStepEvent{Step: "recreate_subscription", Status: "success", Message: "Subscription recreated", Detail: sub.Channel})

	// --- Step 8: verify_installplan (wait for OLM's result) ---
	emit(types.UpdateStepEvent{Step: "verify_installplan", Status: "running", Message: "Waiting for OLM to reinstall the operator"})
	logs = append(logs, "Waiting for OLM to reinstall the operator")
	outcome := WaitForInstall(c, emit, &logs, recovery, target)
	if !outcome.Succeeded {
		recovery.keepNewInstall = outcome.keepNewInstall
		return &types.OperationResponse{Success: false, Message: outcome.Message, Logs: logs, ErrorCode: outcome.ErrorCode}, nil
	}
	emit(types.UpdateStepEvent{Step: "verify_installplan", Status: "success", Message: fmt.Sprintf("Operator re-deployed: %s", outcome.csv), Detail: outcome.csv})
	if outcome.csv != target {
		// Checked, not assumed: the catalog changed between the check and
		// the install.
		msg := fmt.Sprintf("Operator re-deployed, but OLM installed %s instead of the previous %s (the catalog changed during the refresh).", outcome.csv, target)
		logs = append(logs, "Warning: "+msg)
		return withRegistryPullCopy(c)(&types.OperationResponse{Success: true, Message: strings.TrimSpace(msg + " " + outcome.note), Logs: logs}, nil)
	}
	logs = append(logs, "The same operator version was re-deployed from the current catalog. To get a newer nightly build, use Update.")
	return withRegistryPullCopy(c)(&types.OperationResponse{
		Success: true,
		Message: strings.TrimSpace(fmt.Sprintf("Operator re-deployed: %s is installed again (same version; use Update for a newer build). %s", outcome.csv, outcome.note)),
		Logs:    logs,
	}, nil)
}

// channelHeadCSV returns the head (currentCSV) of a channel of the
// rhods-operator package in a catalog: the CSV a new Subscription without
// startingCSV installs.
func channelHeadCSV(c *kube.Client, source, channel string) (string, error) {
	channels, err := catalog.Channels(c, source)
	if err != nil {
		return "", err
	}
	for _, ch := range channels {
		m, _ := ch.(map[string]any)
		if name, _ := m["name"].(string); name == channel {
			head, _ := m["currentCSV"].(string)
			if head == "" {
				return "", fmt.Errorf("channel %s of %s lists no head CSV", channel, source)
			}
			return head, nil
		}
	}
	return "", fmt.Errorf("channel %s is not in catalog %s", channel, source)
}

// CreatePullSecret creates or updates the quay.io/rhoai pull secret in kube-system.
func CreatePullSecret(c *kube.Client, auth string) (*types.OperationResponse, error) {
	logs := []string{}

	// Validate auth value
	if auth == "" {
		return &types.OperationResponse{
			Success:   false,
			Message:   "Auth value is required",
			Logs:      logs,
			ErrorCode: "validation",
		}, nil
	}

	// Check for newlines or control characters
	for _, r := range auth {
		if unicode.IsControl(r) {
			return &types.OperationResponse{
				Success:   false,
				Message:   "Auth value contains invalid characters",
				Logs:      logs,
				ErrorCode: "validation",
			}, nil
		}
	}

	// Validate base64 encoding. CRI-O reads the secret through
	// containers/image, which decodes "auth" with base64.StdEncoding only
	// (pkg/docker/config/config.go decodeDockerAuth) and rejects unpadded
	// input. Accept an unpadded value but store its padded form.
	decoded, err := base64.StdEncoding.DecodeString(auth)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(auth)
		if err != nil {
			return &types.OperationResponse{
				Success:   false,
				Message:   "Auth value is not valid base64",
				Logs:      logs,
				ErrorCode: "validation",
			}, nil
		}
		auth = base64.StdEncoding.EncodeToString(decoded)
		logs = append(logs, "Auth value was missing base64 padding; stored the padded form that CRI-O can decode")
	}

	// Validate it looks like username:password with both parts present
	if user, pass, ok := strings.Cut(string(decoded), ":"); !ok || user == "" || pass == "" {
		return &types.OperationResponse{
			Success:   false,
			Message:   "Auth value must decode to username:password format",
			Logs:      logs,
			ErrorCode: "validation",
		}, nil
	}

	logs = append(logs, "Auth value validated")
	// Every error from the API server is redacted before it is returned
	// (the operation's message is kept and shown): an admission webhook or
	// a validation error may quote the object it was sent.
	_, pass, _ := strings.Cut(string(decoded), ":")
	credentials := []string{auth, base64.StdEncoding.EncodeToString([]byte(auth)), string(decoded), pass}
	redact := func(err error) string { return kube.RedactSecrets(err.Error(), credentials...) }

	// Check if secret already exists. Its other registry credentials must be
	// preserved: only the quay.io/rhoai entry is replaced.
	secretPath := rhoai.NamespacedPath("v1", "secrets", "kube-system", "additional-pull-secret")
	existingBody, secretExists, getErr := c.GetOptional(secretPath)
	if getErr != nil {
		return &types.OperationResponse{
			Success:   false,
			Message:   "Failed to check existing secret: " + redact(getErr),
			Logs:      logs,
			ErrorCode: kube.ErrorCodeFromK8sErr(getErr),
		}, nil
	}
	// The update below is bound to the Secret just read. Its uid: an apply
	// that carries one never creates, so a Secret deleted meanwhile is not
	// made again from this copy. Its resourceVersion: a change made
	// meanwhile (another registry's login) fails the write with 409 instead
	// of being written over by the config merged from this read.
	var existingMeta kube.ObjectMeta
	if secretExists {
		meta, metaErr := kube.ParseObjectMeta(existingBody)
		if metaErr != nil || meta.UID == "" || meta.ResourceVersion == "" {
			return &types.OperationResponse{
				Success:   false,
				Message:   "Could not read the uid and resourceVersion of the existing pull secret kube-system/additional-pull-secret, so it was not changed",
				Logs:      logs,
				ErrorCode: "validation",
			}, nil
		}
		existingMeta = meta
	}

	dockerConfig := map[string]any{}
	if secretExists {
		existing, problem := registry.DecodeDockerConfigSecret(existingBody)
		switch problem {
		case "":
			dockerConfig = existing
		case "Secret has no data", "Secret is missing .dockerconfigjson key":
			// Nothing to preserve.
		default:
			// The kubelet cannot use an unreadable config either, so nothing
			// usable is lost by replacing it.
			logs = append(logs, fmt.Sprintf("Warning: existing .dockerconfigjson was unreadable (%s) and will be replaced", problem))
		}
	}
	auths, ok := dockerConfig["auths"].(map[string]any)
	if !ok {
		auths = map[string]any{}
	}
	preserved := 0
	for key := range auths {
		if registry.NormalizeKey(key) == registry.QuayRHOAI {
			// Remove equivalent spellings so the new credential is the one used.
			delete(auths, key)
			continue
		}
		preserved++
	}
	auths[registry.QuayRHOAI] = map[string]any{"auth": auth}
	dockerConfig["auths"] = auths
	if preserved > 0 {
		logs = append(logs, fmt.Sprintf("Preserving %d other registry credential(s) in the pull secret", preserved))
	}

	dockerConfigBytes, err := json.Marshal(dockerConfig)
	if err != nil {
		return &types.OperationResponse{
			Success:   false,
			Message:   "Failed to construct docker config",
			Logs:      logs,
			ErrorCode: "validation",
		}, nil
	}
	dockerConfigB64 := base64.StdEncoding.EncodeToString(dockerConfigBytes)
	// The whole config (as JSON and base64), and the other registries'
	// credentials it keeps, are redacted too.
	credentials = append(credentials, dockerConfigB64, string(dockerConfigBytes))
	for _, entry := range auths {
		if e, ok := entry.(map[string]any); ok {
			for _, field := range []string{"auth", "password", "identitytoken", "registrytoken"} {
				if v, ok := e[field].(string); ok {
					credentials = append(credentials, v)
				}
			}
		}
	}

	secret := map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]any{
			"name":      "additional-pull-secret",
			"namespace": "kube-system",
		},
		"type": "kubernetes.io/dockerconfigjson",
		"data": map[string]any{
			".dockerconfigjson": dockerConfigB64,
		},
	}

	if secretExists {
		logs = append(logs, "Secret already exists, updating")
		meta := secret["metadata"].(map[string]any)
		meta["uid"], meta["resourceVersion"] = existingMeta.UID, existingMeta.ResourceVersion
		_, _, err = c.Apply(secretPath, secret)
		if kube.IsK8sConflict(err) {
			return &types.OperationResponse{
				Success: false,
				Message: "The pull secret kube-system/additional-pull-secret was changed or deleted after it was read, so it was not written: nothing was changed. " +
					"Try again to add the credential to its current contents (" + redact(err) + ")",
				Logs:      logs,
				ErrorCode: "conflict",
			}, nil
		}
		if err != nil {
			return &types.OperationResponse{
				Success:   false,
				Message:   "Failed to update pull secret: " + redact(err),
				Logs:      logs,
				ErrorCode: kube.ErrorCodeFromK8sErr(err),
			}, nil
		}
		logs = append(logs, "OK: Pull secret updated")
	} else {
		logs = append(logs, "Creating new pull secret")
		secretsPath := rhoai.NamespacedPath("v1", "secrets", "kube-system", "")
		data, marshalErr := json.Marshal(secret)
		if marshalErr != nil {
			return nil, fmt.Errorf("marshal secret: %w", marshalErr)
		}
		_, _, err = c.Post(secretsPath, data)
		if err != nil {
			return &types.OperationResponse{
				Success:   false,
				Message:   "Failed to create pull secret: " + redact(err),
				Logs:      logs,
				ErrorCode: kube.ErrorCodeFromK8sErr(err),
			}, nil
		}
		logs = append(logs, "OK: Pull secret created")
	}

	// Validate by reading it back
	ps, err := registry.PullSecret(c)
	if err != nil {
		logs = append(logs, "Warning: failed to verify secret after creation: "+redact(err))
		return &types.OperationResponse{
			Success: true,
			Message: "Pull secret was created but verification failed. Try refreshing the status.",
			Logs:    logs,
		}, nil
	}

	if !ps.Exists {
		return &types.OperationResponse{
			Success:   false,
			Message:   "Pull secret was not found after creation",
			Logs:      logs,
			ErrorCode: "validation",
		}, nil
	}

	if !ps.Valid {
		logs = append(logs, fmt.Sprintf("Warning: secret exists but validation issue: %s", ps.Detail))
	} else {
		logs = append(logs, "OK: Pull secret verified — contains quay.io/rhoai credentials")
	}

	// ROSA HCP: the internal registry, which serves RHOAI's workbench
	// images, does not see additional-pull-secret; it gets its own copy
	// (registry.EnsureRegistryPullCopy). A problem there does not undo
	// the saved pull secret: the message says what is missing.
	copyLogs, copyWarning, _ := registry.EnsureRegistryPullCopy(c, auth)
	logs = append(logs, copyLogs...)
	message := "Pull secret configured successfully."
	if copyWarning != "" {
		logs = append(logs, "Warning: "+copyWarning)
		message += " " + copyWarning
	}

	record.Activity(c, types.ActivityEntry{
		Timestamp: kube.NowRFC3339(),
		User:      kube.GetUser(c),
		Action:    "create-pull-secret",
		Detail:    "",
		Success:   true,
	})

	return &types.OperationResponse{
		Success: true,
		Message: message,
		Logs:    logs,
	}, nil
}

// CopyPullSecretForRegistry (re)makes only the internal registry's copy of
// the pull secret's quay.io/rhoai entry (ROSA HCP), with the signed-in
// user's token: registry.CopyFromPullSecret.
func CopyPullSecretForRegistry(c *kube.Client) (*types.OperationResponse, error) {
	if cp := rhoai.CachedControlPlane(c); cp != rhoai.ControlPlaneHosted {
		msg := "This cluster does not have a hosted control plane: its internal registry pulls with openshift-config/pull-secret, so no copy is made."
		if cp == "" {
			msg = "The updater could not read whether this cluster has a hosted control plane, so it did not copy the token for the internal registry."
		}
		return &types.OperationResponse{Success: false, Message: msg, ErrorCode: "prerequisites"}, nil
	}
	logs, warning, code := registry.CopyFromPullSecret(c)
	ok := false
	for _, l := range logs {
		ok = ok || strings.HasPrefix(l, "OK: ")
	}
	record.Action(c, "copy-registry-pull-secret", registry.RegistryPullCopyName, ok && warning == "")
	switch {
	case warning != "":
		return &types.OperationResponse{Success: false, Message: warning, Logs: logs, ErrorCode: kube.NonEmpty(code, "internal")}, nil
	case !ok && len(logs) > 0:
		return &types.OperationResponse{Success: false, Message: logs[len(logs)-1], Logs: logs, ErrorCode: "prerequisites"}, nil
	case !ok:
		return &types.OperationResponse{Success: false, Message: "The pull secret kube-system/additional-pull-secret is missing. Save the token under Pull secret first.", ErrorCode: "prerequisites"}, nil
	}
	return &types.OperationResponse{Success: true, Message: strings.TrimPrefix(logs[len(logs)-1], "OK: "), Logs: logs}, nil
}

// RemovePullSecretRegistryCopy deletes only the tool's copy of the pull
// secret for the internal registry, with the signed-in user's token
// (registry.RemoveRegistryPullCopy).
func RemovePullSecretRegistryCopy(c *kube.Client) (*types.OperationResponse, error) {
	logs, problem, code := registry.RemoveRegistryPullCopy(c)
	record.Action(c, "remove-registry-pull-secret", registry.RegistryPullCopyName, problem == "")
	if problem != "" {
		return &types.OperationResponse{Success: false, Message: problem, Logs: logs, ErrorCode: code}, nil
	}
	return &types.OperationResponse{Success: true, Message: strings.TrimPrefix(logs[len(logs)-1], "OK: "), Logs: logs}, nil
}

// TestPullSecret validates that the pull secret exists and contains quay.io/rhoai credentials.
func TestPullSecret(c *kube.Client) (*types.OperationResponse, error) {
	logs := []string{}

	ps, err := registry.PullSecret(c)
	if err != nil {
		return &types.OperationResponse{
			Success:   false,
			Message:   fmt.Sprintf("Failed to check pull secret: %v", err),
			Logs:      logs,
			ErrorCode: kube.ErrorCodeFromK8sErr(err),
		}, nil
	}

	if !ps.Exists {
		return &types.OperationResponse{
			Success:   false,
			Message:   "additional-pull-secret does not exist in kube-system.",
			Logs:      []string{"Secret not found. Create it using the setup instructions."},
			ErrorCode: "prerequisites",
		}, nil
	}

	logs = append(logs, "OK: additional-pull-secret exists")

	if !ps.Valid {
		return &types.OperationResponse{
			Success:   false,
			Message:   fmt.Sprintf("Pull secret exists but is invalid: %s", ps.Detail),
			Logs:      logs,
			ErrorCode: "validation",
		}, nil
	}

	logs = append(logs, "OK: credentials accepted by quay.io/rhoai")
	logs = append(logs, "Pull secret is correctly configured.")

	return &types.OperationResponse{
		Success: true,
		Message: "Pull secret is valid — credentials verified against Quay.",
		Logs:    logs,
	}, nil
}

// subscriptionToChange finds RHOAI's Subscription by its package
// (rhoai.FindSubscription) for an operation that deletes it and creates it
// again. Two or more of the package: problem (the operation refuses before
// its first write). When there is none and the record of RHOAI's
// Subscription (record.SubscriptionSnapshot) is pending, an operation
// stopped between the delete and the create: the Subscription comes back
// under the recorded name (RecordedName), if the record is of RHOAI's
// package, the name is a valid object name and no object of another
// package holds it (an object of RHOAI's package there would have been
// found). A record that cannot be read refuses (fail closed); no record, or
// one that is not pending, is a fresh install (rhods-operator). err is a
// read that failed, for the error code.
func subscriptionToChange(c *kube.Client) (sub rhoai.SubscriptionDetails, problem string, err error) {
	sub, err = rhoai.FindSubscription(c)
	if err != nil {
		return sub, fmt.Sprintf("Cannot read the operator Subscriptions in %s: %v. Nothing was changed.", rhoai.SubNS, err), err
	}
	if problem := sub.Problem(); problem != "" || sub.Found {
		return sub, problem, nil
	}
	rec, err := record.LoadSubscriptionSnapshot(c)
	switch {
	case err != nil:
		return sub, RecordedSubscriptionProblem(err) + ". Nothing was changed.", err
	case rec == nil || !rec.Pending || rec.Name == "" || rec.Spec["name"] != rhoai.Package:
		return sub, "", nil
	case !rhoai.ValidObjectName(rec.Name):
		return sub, fmt.Sprintf("The recorded operator Subscription has the name %q, which is not a valid Kubernetes object name. Nothing was changed. Remove the record (key %s of ConfigMap %s in %s) and try again.",
			rec.Name, record.SubscriptionSnapshotKey, record.SnapshotConfigMapName, record.GetActivityNamespace()), nil
	}
	var other struct {
		Spec struct {
			Name string `json:"name"`
		} `json:"spec"`
	}
	found, err := c.GetIntoOptional(rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "subscriptions", rhoai.SubNS, rec.Name), &other)
	switch {
	case err != nil:
		return sub, fmt.Sprintf("Cannot read Subscription %s in %s, the recorded name of RHOAI's Subscription: %v. Nothing was changed.", rec.Name, rhoai.SubNS, err), err
	case found:
		return sub, fmt.Sprintf("Subscription %s in %s, the recorded name of RHOAI's Subscription, now has spec.name %q, not %s, so the tool leaves it alone. Nothing was changed. Delete it or the record (key %s of ConfigMap %s in %s) first.",
			rec.Name, rhoai.SubNS, other.Spec.Name, rhoai.Package, record.SubscriptionSnapshotKey, record.SnapshotConfigMapName, record.GetActivityNamespace()), nil
	}
	sub.RecordedName = rec.Name
	return sub, "", nil
}

// sentence is err's text as the start of a message: its first letter upper
// case.
func sentence(err error) string {
	msg := err.Error()
	if msg == "" {
		return msg
	}
	return strings.ToUpper(msg[:1]) + msg[1:] + "."
}
