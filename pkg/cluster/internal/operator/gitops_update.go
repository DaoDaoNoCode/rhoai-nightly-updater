package operator

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/argo"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/catalog"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// PlanGitOpsUpdate reads whether Argo CD manages the nightly CatalogSource or
// the operator Subscription, or an ACM policy the catalog, and how Update
// must work with it. Git (or the policy, for the catalog) is then the source
// of truth for the catalog image and the Subscription:
//   - image must be the one the catalog has (Git's choice); Update installs
//     the build the catalog serves and never changes the catalog, which
//     Argo CD or ACM would put back (problem otherwise);
//   - a managed Subscription keeps its channel (channelOverride), because
//     Argo CD would put Git's channel back, and must already install from the
//     nightly catalog (problem otherwise);
//   - while nothing is installed yet and OLM is still working on the
//     Subscription's InstallPlan (the first install Argo CD started), Update
//     waits its turn (problem): deleting that Subscription would orphan the
//     half-created CSV.
//
// sub is RHOAI's Subscription as the caller read it: found by its package
// in the full profile (rhoai.FindSubscription), by its name in the gitops
// profile.
func PlanGitOpsUpdate(c *kube.Client, sub rhoai.SubscriptionDetails, image string, currentCSV types.CSVInfo, logs *[]string) (g argo.OperatorGitOps, channelOverride, problem string, err error) {
	g, err = argo.ReadOperatorGitOps(c, sub)
	if err != nil || !g.Active() {
		return g, "", "", err
	}
	manager := kube.NonEmpty(g.CatalogManager(), fmt.Sprintf("Argo CD application %q", g.SubscriptionApp))
	cs, err := rhoai.GetCatalogSource(c)
	if err != nil {
		return g, "", "", err
	}
	switch {
	case !cs.Exists:
		return g, "", fmt.Sprintf("%s manages the operator, but CatalogSource %s does not exist, so there is no build to install. Create the catalog in Git first. Nothing was changed.", kube.SentenceStart(manager), rhoai.CatalogName), nil
	case cs.Image != image && g.CatalogApp != "":
		return g, "", fmt.Sprintf("Argo CD application %q sets the image of CatalogSource %s in Git, and it is %s now. Update installs the build that catalog serves; to run %s, change the image in Git, then run Update once the catalog serves it. Nothing was changed.",
			g.CatalogApp, rhoai.CatalogName, cs.Image, image), nil
	case cs.Image != image && g.CatalogACM:
		return g, "", fmt.Sprintf("%s sets the image of CatalogSource %s, and it is %s now. Update installs the build that catalog serves; to run %s, change the image in the policy, then run Update once the catalog serves it. Nothing was changed.",
			kube.SentenceStart(argo.ACMCatalogManager), rhoai.CatalogName, cs.Image, image), nil
	case cs.Image != image:
		return g, "", fmt.Sprintf("Argo CD application %q manages the Subscription, so Update only installs the build CatalogSource %s serves, and its image is %s now. To run %s, change the catalog image first. Nothing was changed.",
			g.SubscriptionApp, rhoai.CatalogName, cs.Image, image), nil
	}
	switch {
	case g.CatalogApp != "":
		*logs = append(*logs, fmt.Sprintf("Argo CD application %q sets the catalog image in Git: Update installs the build the catalog serves and leaves the catalog as it is", g.CatalogApp))
	case g.CatalogACM:
		*logs = append(*logs, kube.SentenceStart(argo.ACMCatalogManager)+" sets the catalog image: Update installs the build the catalog serves and leaves the catalog as it is")
	default:
		*logs = append(*logs, fmt.Sprintf("Argo CD application %q manages the Subscription: Update installs the build the catalog serves and leaves the catalog as it is", g.SubscriptionApp))
	}
	if g.SubscriptionApp != "" {
		switch {
		case sub.Info.Source != rhoai.CatalogName:
			return g, "", fmt.Sprintf("Argo CD application %q sets the Subscription's source to %s in Git. Update installs from %s, and Argo CD would switch the source back. Set the source to %s in Git first. Nothing was changed.",
				g.SubscriptionApp, kube.NonEmpty(sub.Info.Source, "nothing"), rhoai.CatalogName, rhoai.CatalogName), nil
		case sub.Info.Channel == "":
			return g, "", fmt.Sprintf("The Subscription managed by Argo CD application %q has no channel, so Update cannot keep it. Set the channel in Git first. Nothing was changed.", g.SubscriptionApp), nil
		}
		channelOverride = sub.Info.Channel
		*logs = append(*logs, fmt.Sprintf("Argo CD application %q manages the Subscription: Update keeps its channel %s and recreates the Subscription only once the old CSV is gone", g.SubscriptionApp, channelOverride))
	}
	if currentCSV.Name == "" || currentCSV.Phase == "Not Found" {
		if ip, phase, err := PendingInstallPlan(c, sub); err != nil {
			return g, "", "", err
		} else if ip != "" {
			return g, "", fmt.Sprintf("OLM is still installing the build Git set (InstallPlan %s is %s), and Update would delete the Subscription it works on. Wait for it to finish, or check Diagnostics if it is stuck. Nothing was changed.", ip, kube.NonEmpty(phase, "pending")), nil
		}
	}
	return g, channelOverride, "", nil
}

// PendingInstallPlan returns the current InstallPlan of sub (RHOAI's
// Subscription as read) and its phase while OLM is still working on it (""
// once it is Complete or Failed, or when there is none). An answer it
// cannot parse is an error, so Update refuses rather than delete a
// Subscription OLM may still be working on.
func PendingInstallPlan(c *kube.Client, sub rhoai.SubscriptionDetails) (name, phase string, err error) {
	if !sub.Found || sub.InstallPlan == "" {
		return "", "", nil
	}
	name = sub.InstallPlan
	body, found, err := c.GetOptional(rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "installplans", rhoai.SubNS, name))
	if err != nil {
		return "", "", err
	}
	if !found {
		return "", "", nil
	}
	var ip struct {
		Status struct {
			Phase string `json:"phase"`
		} `json:"status"`
	}
	if err := json.Unmarshal(body, &ip); err != nil {
		return "", "", fmt.Errorf("parse InstallPlan %s: %w", name, err)
	}
	switch ip.Status.Phase {
	case "Complete", "Failed":
		return "", "", nil
	}
	return name, ip.Status.Phase, nil
}

// UpdateUnderGitOps runs the changing steps of Update when Argo CD manages
// the catalog or the Subscription, or an ACM policy the catalog. The catalog
// already has the image Git chose (PlanGitOpsUpdate), so it is left alone;
// Argo CD recreates a managed
// object as soon as it is deleted (automated sync with self-heal), so
// nothing it manages is deleted for longer than one request:
//  1. wait until the catalog serves the verified build (OLM may still be
//     replacing the registry pod after Argo CD changed the image);
//  2. check once more that the catalog image and the Subscription are what
//     was verified, then delete the old InstallPlan and CSV;
//  3. only then is the Subscription deleted and at once created again from
//     its live spec (Git's, as Argo CD last synced it), with the verified
//     channel and Argo CD's annotations and labels. If Argo CD recreates it
//     first, it has the same spec, and the apply below leaves it as it is.
//
// A Subscription is recreated because OLM does not install a deleted CSV
// again for the existing one: it stays UpgradePending while it references an
// InstallPlan (nothingToUpdate in OLM's catalog operator). This is also why a
// nightly build of the same version as the installed one never installs by
// itself: the resolver only follows replaces/skipRange of the installed CSV.
//
// policy, when set (the gitops profile), checks the Subscription Update would
// create and the one the restore would re-apply against the profile's
// admission policy, and that policy against the cluster's
// (gitOpsWriteProblem): before the first deletion,
// and again on the live Subscription before it is deleted.
//
// pull words a catalog image pull failure for the profile: a fresh
// catalog.PullFailureWatch (catalog.NodePullWatch in the full profile).
func UpdateUnderGitOps(c *kube.Client, image string, target catalog.Target, currentCSV types.CSVInfo, g argo.OperatorGitOps,
	recovery *Recovery, logs *[]string, emit func(types.UpdateStepEvent), fail func(msg, code string) (*types.OperationResponse, error),
	policy func(newSub, restoreSub map[string]any) string, pull catalog.PullFailureWatch,
) (*types.OperationResponse, error) {
	stopped := func(msg string) (*types.OperationResponse, error) {
		return &types.OperationResponse{Success: false, Message: msg, Logs: *logs}, c.Context().Err()
	}
	changedBy := g.CatalogChanger()

	// --- Step 3: apply_catalog_source (nothing to write) ---
	leftAs := "CatalogSource left as " + g.CatalogSpecFrom() + " sets it"
	*logs = append(*logs, "OK: "+leftAs)
	emit(types.UpdateStepEvent{Step: "apply_catalog_source", Status: "success", Message: leftAs, Detail: image})

	// --- Steps 4 and 5: wait_catalog_ready, detect_channel ---
	emit(types.UpdateStepEvent{Step: "wait_catalog_ready", Status: "running", Message: "Waiting for the catalog to serve the build"})
	*logs = append(*logs, "Waiting for the catalog to serve the build")
	serving, err := waitForCatalogServing(c, image, target, changedBy, emit, logs, pull)
	var changed *CatalogImageChangedError
	switch {
	case errors.As(err, &changed):
		return fail("Update stopped: "+changed.Error()+". The operator was not changed.", kube.ErrorCodeGitOpsManaged)
	case err != nil && catalog.IsImagePullError(err):
		return fail(catalog.WithPullFailureLead(err, err.Error()), "catalog_image_pull")
	case err != nil:
		return stopped("Operation stopped while waiting for the CatalogSource")
	case !serving:
		return fail(fmt.Sprintf("The catalog did not serve %s on channel %s within %s. The operator was not changed.", target.HeadCSV, target.Channel, catalog.ReadyTimeout+catalog.PackageManifestPropagationWait), "timeout")
	}
	*logs = append(*logs, fmt.Sprintf("OK: The catalog serves %s on channel %s", target.HeadCSV, target.Channel))
	emit(types.UpdateStepEvent{Step: "wait_catalog_ready", Status: "success", Message: "CatalogSource serves the build"})
	emit(types.UpdateStepEvent{Step: "detect_channel", Status: "success", Message: fmt.Sprintf("Channel: %s", target.Channel), Detail: target.Channel})

	// Last checks before anything is deleted: Git may have moved on while
	// the catalog was verified.
	if cs, err := rhoai.GetCatalogSource(c); err != nil {
		return fail("Cannot re-read the CatalogSource: "+err.Error(), kube.ErrorCodeFromK8sErr(err))
	} else if cs.Image != image {
		return fail("Update stopped: "+(&CatalogImageChangedError{By: changedBy, Image: cs.Image}).Error()+". The operator was not changed.", kube.ErrorCodeGitOpsManaged)
	}
	// A managed Subscription's startingCSV pin from Git must be the verified
	// head; the new Subscription pins that head in any case (below).
	if g.SubscriptionApp != "" {
		prevSpec, _ := recovery.SubscriptionBase()["spec"].(map[string]any)
		startingCSV, _ := prevSpec["startingCSV"].(string)
		if startingCSV != "" && startingCSV != target.HeadCSV {
			return fail(fmt.Sprintf("The Subscription pins startingCSV %s in Git, but the catalog serves %s on channel %s. Change the pin in Git, or the catalog image, so they agree. Nothing was changed.", startingCSV, target.HeadCSV, target.Channel), kube.ErrorCodeGitOpsManaged)
		}
	}

	// The policy holds for the Subscription as Git sets it now: nothing is
	// deleted that could not be written back.
	if policy != nil {
		live, found, err := ReadSubscriptionObject(c, subscriptionName(recovery))
		if err != nil {
			return fail("Cannot re-read the Subscription: "+err.Error()+". Nothing was changed.", kube.ErrorCodeFromK8sErr(err))
		}
		base := recovery.SubscriptionBase()
		if found {
			base = live
		}
		preview := BuildSubscription(subscriptionName(recovery), base, rhoai.CatalogName, target.Channel)
		if msg := policy(preview, recovery.Subscription); msg != "" {
			return fail(msg+" Nothing was changed.", kube.ErrorCodeProfileGitOps)
		}
		if found {
			if msg := policy(preview, live); msg != "" {
				return fail(msg+" Nothing was changed.", kube.ErrorCodeProfileGitOps)
			}
		}
	}

	// The last refusal is above: the Subscription is recorded, pending,
	// before the first deletion (the old InstallPlan and CSV), so every
	// later delete of the Subscription, the restore's included, leaves it
	// recorded under its name.
	if err := recordBeforeDelete(c, recovery.Subscription); err != nil {
		return fail(sentence(err)+" "+recovery.notChanged("The operator was not changed."), kube.ErrorCodeOr(err, "prerequisites"))
	}

	// --- Step 6: delete_csv ---
	emit(types.UpdateStepEvent{Step: "delete_csv", Status: "running", Message: "Deleting old CSV and InstallPlan"})
	if line, err := recovery.deleteReviewedInstallPlan(c); err != nil {
		return fail("Cannot delete old InstallPlan: "+err.Error(), kube.ErrorCodeFromK8sErr(err))
	} else if line != "" {
		*logs = append(*logs, line)
	}
	if uid := recovery.preCSVs[currentCSV.Name]; currentCSV.Name != "" && uid != "" {
		recovery.NoteCSVRemoved(currentCSV.Name)
		// The catalog may serve another version than the PackageManifest
		// said (see startingCSV below): the restore pins the removed CSV, so
		// it reinstalls that one or nothing, never an older build.
		recovery.restoreStartingCSV = currentCSV.Name
		gone, err := deleteCSVByUIDAndWait(c, rhoaiCSV{Name: currentCSV.Name, UID: uid})
		switch {
		case errors.Is(err, errReplacedMeanwhile):
			// OLM installed it again for the existing Subscription; the
			// new Subscription adopts that CSV.
			*logs = append(*logs, fmt.Sprintf("Note: OLM already installed %s again from the catalog", currentCSV.Name))
		case err != nil && c.Context().Err() != nil:
			return stopped("Operation stopped while waiting for the current CSV to be deleted")
		case err != nil:
			return fail("Cannot delete current CSV: "+err.Error(), kube.ErrorCodeFromK8sErr(err))
		case gone:
			*logs = append(*logs, "OK: CSV "+currentCSV.Name+" deleted")
		default:
			*logs = append(*logs, fmt.Sprintf("Warning: CSV %s is still being deleted after %s; continuing", currentCSV.Name, csvDeletionTimeout))
		}
	}
	emit(types.UpdateStepEvent{Step: "delete_csv", Status: "success", Message: "Old CSV and InstallPlan deleted"})

	// --- Step 7: apply_subscription ---
	emit(types.UpdateStepEvent{Step: "apply_subscription", Status: "running", Message: "Recreating the Subscription"})
	// The live Subscription is Git's spec as Argo CD last synced it, which
	// may be newer than the one read at the start; the recreated one must
	// still install what was verified. When Git moved it elsewhere
	// meanwhile, the restore recreates it with Git's current settings (the
	// old CSV is gone, and OLM installs nothing for the existing one).
	base := recovery.SubscriptionBase()
	live, found, err := ReadSubscriptionObject(c, subscriptionName(recovery))
	if err != nil {
		return fail("Cannot re-read the Subscription: "+err.Error(), kube.ErrorCodeFromK8sErr(err))
	}
	if found && policy != nil {
		// Git changed the Subscription after the check above to settings the
		// profile may not write, or the policy changed: deleting it now
		// could not be undone, and the restore would delete it too, so both
		// are skipped.
		if msg := policy(BuildSubscription(subscriptionName(recovery), live, rhoai.CatalogName, target.Channel), live); msg != "" {
			recovery.keepNewInstall = true
			return fail("Update stopped before it recreated the Subscription. "+msg+" The old CSV was already deleted and the Subscription was left as Git sets it, so OLM does not install the operator again until the Subscription is fixed in Git (Argo CD then syncs it) or recreated.", kube.ErrorCodeProfileGitOps)
		}
	}
	if found {
		liveSpec, _ := live["spec"].(map[string]any)
		if g.SubscriptionApp != "" {
			liveStartingCSV, _ := liveSpec["startingCSV"].(string)
			switch {
			case liveSpec["source"] != rhoai.CatalogName || liveSpec["channel"] != target.Channel:
				recovery.Subscription = live
				return fail(fmt.Sprintf("The Subscription changed while Update ran (source %v, channel %v; Argo CD may have synced a change from Git). It is recreated with Git's current settings, so OLM installs that channel's build; check the Status page, then run Update if needed.", liveSpec["source"], liveSpec["channel"]), "conflict")
			case liveStartingCSV != "" && liveStartingCSV != target.HeadCSV:
				recovery.Subscription = live
				return fail(fmt.Sprintf("The Subscription now pins startingCSV %s in Git, but the catalog serves %s on channel %s. It is recreated with Git's current settings; make the pin and the catalog image agree in Git, then run Update again.", liveStartingCSV, target.HeadCSV, target.Channel), "conflict")
			}
			// A pin Git sets now is the head (checked above): newSub pins it.
		}
		base = live
	}
	newSub := BuildSubscription(subscriptionName(recovery), base, rhoai.CatalogName, target.Channel)
	// The new Subscription pins startingCSV to the verified head, also when
	// Git sets no pin (a pin Git sets is that head: checked above). The head
	// comes from the catalog's PackageManifest, which OLM's packageserver
	// serves from a cache it refreshes when the CatalogSource or its gRPC
	// connection changes (operator-lifecycle-manager
	// pkg/package-server/provider/registry.go, syncCatalogSource and
	// syncSourceState), so right after the catalog image changed it can
	// still list the previous catalog's head, and the downgrade check would
	// have passed on it. With startingCSV set and nothing installed (the old
	// CSV is deleted), OLM's resolver considers only the bundle of that name
	// in the Subscription's catalog and channel, and marks the Subscription
	// unresolvable when the catalog has none (pkg/controller/registry/
	// resolver/resolver.go, getSubscriptionVariables: "if no operator is
	// installed and we have a startingCSV, filter for it", and "no operators
	// found with name"). So OLM installs exactly the CSV that was checked, or
	// nothing: Update then fails with resolution_failed and restores. Once
	// installed the pin no longer matters (the resolver follows the
	// installed CSV's replaces and skipRange), so Argo CD dropping it on a
	// later sync changes nothing. The gitops admission policy does not
	// restrict startingCSV (deploy/rbac-gitops.yaml).
	newSub["spec"].(map[string]any)["startingCSV"] = target.HeadCSV
	*logs = append(*logs, fmt.Sprintf("The new Subscription pins startingCSV %s: OLM installs exactly that CSV, or reports that the catalog does not have it", target.HeadCSV))
	argo.KeepTracking(base, newSub)
	recovery.SubscriptionChanged = true
	if found {
		// Delete exactly the object just validated: a replacement with
		// another UID is left alone.
		liveMeta, _ := live["metadata"].(map[string]any)
		liveUID, _ := liveMeta["uid"].(string)
		if err := deleteSubscriptionWithUID(c, recovery, liveUID); errors.Is(err, errReplacedMeanwhile) {
			recovery.subscriptionReplaced = true
			return fail("The Subscription was replaced by someone else while Update ran, so it was left unchanged. Check it before running Update again.", "conflict")
		} else if err != nil {
			return fail("Cannot remove the current Subscription: "+err.Error(), kube.ErrorCodeFromK8sErr(err))
		}
	}
	if r, err := applyUpdateSubscription(c, newSub, target.Channel, false, recovery, logs, emit, fail); r != nil || err != nil {
		return r, err
	}
	return verifyUpdateInstall(c, target, recovery, logs, emit)
}

// ReadSubscriptionObject reads RHOAI's Subscription name as a decoded
// object: the one an operation works on (subscriptionName), or
// rhoai.InstallSubName in the gitops profile.
func ReadSubscriptionObject(c *kube.Client, name string) (obj map[string]any, found bool, err error) {
	body, exists, err := c.GetOptional(rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "subscriptions", rhoai.SubNS, name))
	if err != nil {
		return nil, false, err
	}
	if !exists {
		return nil, false, nil
	}
	if err := json.Unmarshal(body, &obj); err != nil {
		return nil, false, fmt.Errorf("parse Subscription: %w", err)
	}
	return obj, true, nil
}
