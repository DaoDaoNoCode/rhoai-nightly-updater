package dashdev

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/components"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/record"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// RevertOperatorTo returns the dashboard module's operator to the Platform
// from any state (see dashboard_optout.go): with or without a session, with
// a corrupt one, after RHOAI was updated, after a partial deploy, and from
// the pause of earlier versions of this tool (up to 5.0.0-alpha.3): an
// operator at 0 replicas is first scaled back up, then returned to the
// Platform if it is opted out or detached too. Whatever it changed, it
// reports success only once it has observed the result (restoredCheck: the
// operator owned by its Platform, Ready, none of the session's values left,
// and every Dashboard-owned workload Ready on the image the operator's env
// names), bounded by observeTimeout and the client's context. This is the
// user's Revert to default; before an RHOAI operation RevertForOperationNote
// observes the specs only (revertOperatorTo with needReady false).
// Repeating it is safe. target names the operator (DiscoverTarget).
func RevertOperatorTo(c *kube.Client, target Target) *types.OperationResponse {
	return revertOperatorTo(c, target, true)
}

// revertOperatorTo is RevertOperatorTo; needReady false (before an RHOAI
// operation) observes the specs only (restoredCheck), and its message names
// the Deployments that are not Ready yet.
func revertOperatorTo(c *kube.Client, target Target, needReady bool) *types.OperationResponse {
	dashboardDevMu.Lock()
	defer dashboardDevMu.Unlock()
	var logs []string
	fail := func(message, code string) *types.OperationResponse {
		record.Activity(c, types.ActivityEntry{Timestamp: kube.NowRFC3339(), User: kube.GetUser(c), Action: "revert-dashboard", Detail: message, Success: false})
		return &types.OperationResponse{Success: false, Message: message, ErrorCode: code, Logs: logs}
	}
	ns, name := target.Operator.Namespace, target.Operator.Name
	var seen restoreSeen // what the last done restoredCheck saw
	// back says what is seen once a check is done.
	back := func(what string) string {
		if needReady {
			return what + " run the release images and are ready."
		}
		return what + " name the release images in their specs."
	}
	read := func() (*Deployment, *types.OperationResponse) {
		operator, err := readDashboardOperatorAt(c, ns, name)
		if err != nil {
			return nil, fail("Cannot read "+name+": "+err.Error()+". Retry Revert to default.", kube.NonEmpty(kube.ErrorCodeFromK8sErr(err), "prerequisites"))
		}
		if operator == nil {
			return nil, fail("Deployment "+ns+"/"+name+" not found. The RHOAI platform recreates it; retry Revert to default once it exists.", "prerequisites")
		}
		return operator, nil
	}
	operator, failed := read()
	if failed != nil {
		return failed
	}
	// The legacy PR flow set managed=false on rhods-dashboard and recorded
	// the value it replaced; an opt-out without that record is not the
	// tool's, and stays. The record stays until the release is seen on that
	// workload (below): a retry after a restore that was not seen in time
	// still knows the workload is not back.
	restored, kept, pending, failures := restoreWorkloadManagedAnnotations(c, ns, operator, true)
	logs = append(logs, restored...)
	user := kube.GetUser(c)
	action := func(detail string) string {
		raw, _ := json.Marshal(types.DashboardDevAction{Action: "revert", By: user, At: kube.NowRFC3339(), Detail: detail})
		return string(raw)
	}
	session, sessionErr := SessionOf(operator)
	if session != nil {
		if reasons := dashboardStaleReasons(session, sessionReleaseNow(c, operator)); len(reasons) > 0 {
			logs = append(logs, "RHOAI changed during the session ("+strings.Join(reasons, "; ")+"); the Platform applies the new release.")
		}
	}

	// 1. The pause of an older version: scale the operator back up. Its
	// session stays until step 3, after the release was observed: a retry
	// after a failed or interrupted observation (the updater restarted) finds
	// the operator scaled up but the session still there, and observes again.
	scaledUp := false
	observed := false // a check below saw the release
	if dashboardOperatorReplicas(operator) == 0 {
		replicas := OperatorDefaultReplicas
		if session != nil && session.legacyPause() {
			replicas = session.Replicas
		} else {
			reason := "no paused Dashboard Dev session is recorded"
			if sessionErr != nil {
				reason = sessionErr.Error()
			}
			logs = append(logs, fmt.Sprintf("Original replica count unknown (%s); scaling up to the chart default of %d.", reason, replicas))
		}
		var keep any // a corrupt annotation goes; a session stays for step 2 or 3
		if session != nil {
			keep = operator.Metadata.Annotations[SessionAnnotation]
		}
		var err error
		for attempt := 0; ; attempt++ {
			err = c.PatchJSON(rhoai.NamespacedPath("apps/v1", "deployments", ns, name), map[string]any{
				"metadata": map[string]any{"uid": operator.Metadata.UID, "resourceVersion": operator.Metadata.ResourceVersion,
					"annotations": map[string]any{SessionAnnotation: keep, dashboardDevLastActionAnnotation: action(fmt.Sprintf("Scaled %s back up (%d replicas)", name, replicas))}},
				"spec": map[string]any{"replicas": replicas},
			})
			if err == nil || !kube.IsK8sConflict(err) || attempt >= 2 {
				break
			}
			if operator, failed = read(); failed != nil {
				return failed
			}
		}
		if err != nil {
			return fail("Failed to scale "+name+" back up: "+err.Error()+". Retry Revert to default.", kube.ErrorCodeFromK8sErr(err))
		}
		logs = append(logs, fmt.Sprintf("%s: scaled back up to %d replicas.", name, replicas))
		if operator, failed = read(); failed != nil {
			return failed
		}
		session, _ = SessionOf(operator)
		scaledUp = true
	}
	if scaledUp || (session != nil && session.legacyPause()) {
		pause := session != nil && session.legacyPause()
		// Only owned by its Platform or PlatformModule here (otherwise step
		// 2 runs): the resumed operator puts the release images back by
		// itself, and that is observed before reporting it, as below.
		if owner := controllerOwner(operator); owner != nil && (owner.isPlatform() || owner.isPlatformModule()) && !optedOut(operator) && (session == nil || pause) {
			if err := observe(c, name+" restoring the release images", func(c *kube.Client) (bool, string, error) {
				return restoredCheck(c, ns, name, owner, nil, needReady, &seen)
			}); err != nil {
				return fail("Scaled "+name+" back up, but "+err.Error()+". Revert to default again waits once more.", "not_ready")
			}
			logs = append(logs, back(name+" and the dashboard"))
			observed = true
		}
		if pause {
			// Step 2 runs for an opted-out or detached operator and
			// observes the release itself; step 3 removes the session.
			session = nil
		}
	}

	// 2. Return it to the Platform when it is opted out, detached, or a
	// session says Dashboard Dev changed it. On RHOAI 3.7 and later its
	// PlatformModule deploys it (platformModuleOwner): after the opt-out
	// Revert waits for the release when the PlatformModule has already
	// taken the operator back, and asks it to reconcile otherwise, as it
	// asks the Platform.
	note := ""
	if optedOut(operator) || controllerOwner(operator) == nil || session != nil {
		// What steps 0 and 1 changed, for a stop below.
		before := kube.NonEmpty(changedBefore(name, restored, scaledUp), "Nothing was changed.")
		owner, pmErr := platformModuleOwner(operator, target)
		if pmErr != nil {
			return fail(kube.SentenceStart(pmErr.Error())+", so it does not know whether to ask the Platform or a PlatformModule to take "+name+" back. "+before+" Retry Revert to default once API discovery answers.", "prerequisites")
		}
		if owner == nil {
			var why string
			var err error
			owner, why, err = revertOwner(c, operator, session)
			if err != nil {
				return fail("Cannot read the Platforms: "+err.Error()+". "+before+" Retry Revert to default.", kube.NonEmpty(kube.ErrorCodeFromK8sErr(err), "prerequisites"))
			}
			if owner == nil {
				return fail(why+", so the tool cannot ask a Platform to restore "+name+". "+before+" By hand: "+optOutCommand(operator)+", then annotate the Platform that owns it as RUNBOOK.md (Dashboard Dev) shows.", "prerequisites")
			}
		}
		if done, _, err := restoredCheck(c, ns, name, owner, session, needReady, &seen); err == nil && done {
			logs = append(logs, owner.String()+" already owns "+name+" with the release images.")
			observed = true
		} else {
			if owner.Kind == components.PlatformModuleKind {
				// The live PlatformModule (its UID binds the request),
				// read before the first change here.
				live, deleting, why, err := livePlatformModule(c, operator)
				switch {
				case err != nil && forbidden(err):
					byHand := reconcileCommands(owner, kube.NowRFC3339())
					if optedOut(operator) {
						byHand = optOutCommand(operator) + ", then " + byHand
					}
					return fail(platformModuleForbidden+" "+before+" A cluster-admin can return "+name+" by hand: "+byHand+".", kube.ErrorCodeFromK8sErr(err))
				case err != nil:
					return fail("Cannot read "+owner.String()+": "+err.Error()+". "+before+" Retry Revert to default.", kube.NonEmpty(kube.ErrorCodeFromK8sErr(err), "prerequisites"))
				case live == nil:
					return fail(why+", so the tool cannot ask it to take "+name+" back. "+before+" Retry Revert to default once it exists.", "prerequisites")
				case deleting:
					return fail(live.String()+" is being deleted (the dashboard module removed, or RHOAI uninstalled), so it would not take "+name+" back. "+before+" Revert to default again checks once it is gone or recreated.", "prerequisites")
				}
				owner = live
			}
			if optedOut(operator) {
				if err := annotateOperatorRetrying(c, operator, map[string]any{ManagedAnnotation: nil, dashboardDevLastActionAnnotation: action("Returning " + name + " to " + owner.String())}, nil); err != nil {
					if mayHaveApplied(err) {
						before = sentences("The opt-out may or may not be removed.", changedBefore(name, restored, scaledUp))
					}
					return fail("Failed to remove the opt-out from "+name+": "+err.Error()+". "+before+" Retry Revert to default: it checks again and continues.", kube.ErrorCodeFromK8sErr(err))
				}
				logs = append(logs, name+": removed "+ManagedAnnotation+".")
				before = sentences("Removed "+ManagedAnnotation+" from "+name+".", changedBefore(name, restored, scaledUp))
			}
			at := kube.NowRFC3339()
			readopted := false
			if owner.Kind == components.PlatformModuleKind {
				// The PlatformModule also reconciles on changes of the
				// module's CR and its other watches (see the top of
				// dashboard_optout.go), so it may already control the
				// operator again: then the release is waited for without a
				// request.
				current, readFailed := read()
				if readFailed != nil {
					return readFailed
				}
				readopted = !optedOut(current) && ownedBy(current, owner)
			}
			if readopted {
				if err := observe(c, owner.String()+" restoring "+name, func(c *kube.Client) (bool, string, error) {
					return restoredCheck(c, ns, name, owner, session, needReady, &seen)
				}); err != nil {
					// Waiting longer may not help where the PlatformModule
					// has not reconciled yet: name the commands that ask it.
					nudge := ""
					if !errors.Is(err, errObserveFailed) {
						nudge = " To ask " + owner.String() + " to reconcile now: " + reconcileCommands(owner, at) + "."
					}
					return fail(kube.SentenceStart(strings.TrimPrefix(err.Error(), errObserveFailed.Error()+": "))+". "+before+nudge+" The session stays; Revert to default again checks once more.", "not_ready")
				}
				logs = append(logs, owner.String()+" owns "+name+" again; "+back("it and the dashboard"))
				observed = true
			} else {
				who := "the Platform"
				if owner.Kind == components.PlatformModuleKind {
					who = owner.String()
				}
				if err := requestOwnerReconcile(c, owner, at); err != nil {
					removed, perm := "", ""
					if !kube.WriteRefused(err) {
						// It may have been applied: not left behind.
						removed = "; " + removeOwnerRequest(c, owner)
					}
					if forbidden(err) && owner.Kind == components.PlatformModuleKind {
						perm = " " + platformModuleForbidden
					}
					return fail(fmt.Sprintf("Removed the opt-out from %s, but could not ask %s to reconcile: %v%s.%s The tool does not restore the values itself. Ask %s by hand: %s. The session stays until Revert to default sees the release.", name, owner, err, removed, perm, who, reconcileCommands(owner, at)), kube.NonEmpty(kube.ErrorCodeFromK8sErr(err), "prerequisites"))
				}
				logs = append(logs, fmt.Sprintf("%s: set %s=%s.", owner, ReconcileRequestedAnnotation, at))
				if err := observe(c, owner.String()+" restoring "+name, func(c *kube.Client) (bool, string, error) {
					return restoredCheck(c, ns, name, owner, session, needReady, &seen)
				}); err != nil {
					// The request is not left on the owner (best effort);
					// the next Revert sets it again.
					removed := removeOwnerRequest(c, owner)
					return fail(kube.SentenceStart(err.Error())+"; "+removed+". The session stays; Revert to default again asks "+who+" once more.", "not_ready")
				}
				logs = append(logs, owner.String()+" owns "+name+" again; "+back("it and the dashboard"))
				observed = true
				if err := requestOwnerReconcile(c, owner, nil); err != nil {
					note = fmt.Sprintf(" The request annotation stays on %s (%v); remove it with %s.", owner, err, reconcileRemoveCommand(owner))
				} else {
					logs = append(logs, fmt.Sprintf("%s: removed %s.", owner, ReconcileRequestedAnnotation))
				}
			}
		}
		if operator, failed = read(); failed != nil {
			return failed
		}
	}

	// Nothing above observed the release, but a workload's opt-out was
	// restored, stays, or its record is still there, or an RHOAI operation
	// follows (which always needs one check, a corrupt session or not): see
	// the operator put the release images back (and no opted-out workload
	// left on a Dashboard Dev build) first.
	if !observed && (len(restored) > 0 || len(kept) > 0 || len(pending) > 0 || !needReady || sessionErr != nil) {
		if owner := controllerOwner(operator); owner != nil && (owner.isPlatform() || owner.isPlatformModule()) {
			if err := observe(c, name+" restoring the dashboard workloads", func(c *kube.Client) (bool, string, error) {
				return restoredCheck(c, ns, name, owner, session, needReady, &seen)
			}); err != nil {
				return fail(kube.SentenceStart(strings.TrimPrefix(err.Error(), errObserveFailed.Error()+": "))+". Revert to default again checks once more.", "not_ready")
			}
			logs = append(logs, back("The dashboard workloads"))
			observed = true
		} else if len(pending) > 0 || !needReady || sessionErr != nil {
			stays := ""
			if len(pending) > 0 {
				stays = "; this tool's record of the opt-out of " + strings.Join(pending, ", ") + " stays"
			}
			return fail("Neither a Platform nor a PlatformModule owns "+name+", so the tool cannot see the operator put the release images back"+stays+". Retry once one owns "+name+".", "not_ready")
		}
	}
	// The records go only where this revert saw the release.
	if observed && len(pending) > 0 {
		dropped, left := dropSeenLegacyRecords(c, ns, pending, seen.released)
		logs = append(logs, dropped...)
		failures = append(failures, left...)
	}

	// 3. End the session. A valid one stays while workload annotations still
	// need cleanup, so the page keeps offering Revert; a corrupt one goes.
	var keep any
	if len(failures) > 0 && session != nil {
		keep = operator.Metadata.Annotations[SessionAnnotation]
	}
	// Who manages it now: its PlatformModule on RHOAI 3.7 and later.
	managedBy := "the Platform"
	if o := controllerOwner(operator); o != nil && o.isPlatformModule() {
		managedBy = o.String()
	}
	detail := "Returned " + name + " to " + managedBy
	if err := annotateOperatorRetrying(c, operator, map[string]any{SessionAnnotation: keep, dashboardDevLastActionAnnotation: action(detail)}, nil); err != nil {
		return fail("The release is back, but the session could not be removed from "+name+": "+err.Error()+". Retry Revert to default.", kube.ErrorCodeFromK8sErr(err))
	}
	message := name + " is managed by " + managedBy + " again, and the dashboard runs the installed release." + note
	if !needReady {
		// Before an RHOAI operation only the specs are seen (restoredCheck).
		message = "The Dashboard Dev session ended in the specs: " + name + " is managed by " + managedBy + " again, and the dashboard's Deployments name the installed release's images." + note
		if seen.notReady != "" {
			message += " Not Ready yet: " + seen.notReady + "; until the release rolls out, their old pods may still serve the Dashboard Dev build."
		}
	}
	for _, workload := range kept {
		message += " Deployment " + workload + " stays opted out of management (" + ManagedAnnotation + ": \"false\", which this tool did not set), so it keeps its images; to return it to the operator: " + workloadOptOutCommand(ns, workload) + "."
	}
	if session != nil && session.OperatorTarget != "" {
		message += " Objects the dev operator created (for example ConfigMap dashboard-namespaced-rbac-state) are left as they are; the tool never deletes them."
	}
	code := ""
	if len(failures) > 0 {
		message += " Some workload annotations could not be restored: " + strings.Join(failures, "; ") + ". Retry revert."
		code = "partial_failure"
	}
	logs = append(logs, message)
	record.Activity(c, types.ActivityEntry{Timestamp: kube.NowRFC3339(), User: user, Action: "revert-dashboard", Detail: message, Success: len(failures) == 0})
	return &types.OperationResponse{Success: len(failures) == 0, Message: message, ErrorCode: code, Logs: logs}
}

// sentences joins the non-empty ones with spaces.
func sentences(parts ...string) string {
	return strings.Join(slices.DeleteFunc(parts, func(s string) bool { return s == "" }), " ")
}

// revertOwner is the Platform Revert asks to reconcile: the one the session
// recorded, else the operator's Platform controller, else the only Platform
// there is. owner is nil, and why says why, when none of those is known.
func revertOwner(c *kube.Client, operator *Deployment, session *dashboardDevSession) (owner *dashboardDevOwner, why string, err error) {
	platforms, apiVersion, err := listPlatforms(c)
	if err != nil {
		return nil, "", err
	}
	candidates := []*dashboardDevOwner{}
	if session != nil && session.Owner != nil {
		candidates = append(candidates, session.Owner)
	}
	if o := controllerOwner(operator); o != nil && o.isPlatform() {
		candidates = append(candidates, o)
	}
	live := func(p platformObject) *dashboardDevOwner {
		// The live object's name, UID and the served version: a recorded
		// apiVersion may no longer be served after an RHOAI update.
		return &dashboardDevOwner{APIVersion: apiVersion, Kind: "Platform", Name: p.Metadata.Name, UID: p.Metadata.UID}
	}
	for _, o := range candidates {
		if p := findPlatform(platforms, o); p != nil {
			return live(*p), "", nil
		}
	}
	switch len(platforms) {
	case 1:
		return live(platforms[0]), "", nil
	case 0:
		return nil, "no Platform exists", nil
	}
	return nil, fmt.Sprintf("%d Platforms exist and no session names the one that owned %s", len(platforms), operator.Metadata.Name), nil
}

// Active reports whether the dashboard is overridden: the dashboard
// module's operator is opted out of the Platform, has no controller owner,
// is at 0 replicas (the pause of an older Dashboard Dev, or a change
// outside the tool), a session or a corrupt session annotation exists, or
// a Dashboard-owned workload carries the legacy PR flow's record of
// opendatahub.io/managed (LegacyOriginalManagedAnnotation; an opt-out
// without it is not the tool's), or an opted-out one still runs a
// Dashboard Dev build (left by the PR flow before that record; Revert
// names it and how to proceed). On a cluster
// without a dashboard module (RHOAI 3.4 and older) it reports the legacy
// flow's managed=false annotation, its saved original, or a PR/main build on
// rhods-dashboard. Without a DSCInitialization there is no dashboard, so
// nothing is active. When the operator cannot be identified it returns an
// error: callers refuse rather than assume either flow.
func Active(c *kube.Client) (bool, error) {
	active, _, err := ActiveOperator(c)
	return active, err
}

// ActiveOperator is Active; operator is the dashboard
// module's operator Deployment (namespace/name, "" on the legacy flow).
func ActiveOperator(c *kube.Client) (active bool, operator string, err error) {
	target, op, err := LoadOperator(c, true)
	if errors.Is(err, rhoai.ErrNoDSCInitialization) {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	if op == nil {
		if target.Namespace == "" || target.Removed != "" {
			return false, "", nil
		}
		active, err := legacyDashboardDevActive(c, target.Namespace)
		return active, "", err
	}
	if dashboardOverrideFromOperator(op, "", target).Active {
		return true, op.Ref(), nil
	}
	items, err := listDashboardNamespaceDeployments(c, op.Metadata.Namespace)
	if err != nil {
		return false, "", err
	}
	for _, d := range items {
		if _, saved := d.Metadata.Annotations[LegacyOriginalManagedAnnotation]; saved && d.Metadata.UID != op.Metadata.UID && dashboardOwner(d) != "" {
			return true, op.Ref(), nil
		}
	}
	// The PR flow before the record (before 2026-10-05) left
	// managed=false without one: an opted-out workload on a Dashboard Dev
	// build is an override nothing restores by itself (Revert names it).
	// Only those decide, from the same list: a workload no Dashboard owns
	// yet (awaiting adoption) or one not matched to the operator's env
	// stops no RHOAI operation.
	if len(optedOutDevBuilds(items, op)) > 0 {
		return true, op.Ref(), nil
	}
	return false, op.Ref(), nil
}

// OverriddenOperatorText names what a Dashboard Dev session overrides, for
// messages: "Deployment ns/name is opted out of Platform management", or the
// legacy flow's patch.
func OverriddenOperatorText(operator string) string {
	if operator == "" {
		return DeploymentName + " runs a PR build without operator management"
	}
	return "Deployment " + operator + " is opted out of Platform management"
}

func legacyDashboardDevActive(c *kube.Client, ns string) (bool, error) {
	var d Deployment
	found, err := c.GetIntoOptional(rhoai.NamespacedPath("apps/v1", "deployments", ns, DeploymentName), &d)
	if err != nil {
		return false, err
	}
	if !found {
		return false, nil
	}
	if _, saved := d.Metadata.Annotations[LegacyOriginalManagedAnnotation]; saved || d.Metadata.Annotations[ManagedAnnotation] == "false" {
		return true, nil
	}
	for _, ct := range d.Spec.Template.Spec.Containers {
		if repo, ok := PRContainerRepos[ct.Name]; ok {
			if kind, _, _ := ParseBuild(repo, ct.Image); kind != "" {
				return true, nil
			}
		}
	}
	return false, nil
}

// RevertForOperation is RevertForOperationNote without the note.
func RevertForOperation(c *kube.Client) error {
	_, err := RevertForOperationNote(c)
	return err
}

// RevertForOperationNote returns the dashboard to the Platform before an
// operation that changes RHOAI (update, reinstall, refresh, the
// DataScienceCluster's hard reset): an opted-out
// operator keeps its images and env through an RHOAI update, so the
// dashboard would not move to the new release. It does nothing when no
// override is active (note ""), otherwise reverts, which waits until the
// specs are on the release (restoredCheck without the Ready tests: the
// operation rolls the pods out anyway), then requires that Active reports
// nothing. note is what the operation's log says of it. Safe to repeat from
// any state.
func RevertForOperationNote(c *kube.Client) (note string, err error) {
	active, err := Active(c)
	if err != nil {
		return "", fmt.Errorf("check Dashboard Dev state: %w", err)
	}
	if !active {
		return "", nil
	}
	target, err := DiscoverTarget(c)
	if err != nil {
		return "", err
	}
	if target.Operator == nil {
		result, err := Revert(c)
		if err != nil {
			return "", fmt.Errorf("revert legacy dashboard override: %w", err)
		}
		if !result.Success {
			return "", fmt.Errorf("revert legacy dashboard override: %s", result.Message)
		}
		note = result.Message
	} else {
		result := revertOperatorTo(c, target, false)
		if !result.Success {
			return "", fmt.Errorf("revert Dashboard Dev: %s", result.Message)
		}
		note = result.Message
	}
	// Fail closed: the operation starts only when nothing reads as
	// overridden any more.
	still, operator, err := ActiveOperator(c)
	if err != nil {
		return "", fmt.Errorf("check Dashboard Dev state after the revert: %w", err)
	}
	if still {
		return "", fmt.Errorf("the dashboard still reads as overridden after the revert (%s); Revert to default on the Dashboard Dev page says what stays", OverriddenOperatorText(operator))
	}
	return note, nil
}
