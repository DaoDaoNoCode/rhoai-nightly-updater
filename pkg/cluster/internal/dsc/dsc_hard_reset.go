package dsc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/components"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/dashdev"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/record"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
	"gopkg.in/yaml.v3"
)

// Hard reset: delete the DataScienceCluster and create the release default
// in its place, with the same name and the namespaces of the old one. The
// operator's DSC finalizer (platform.opendatahub.io/finalizer) only marks
// the DSC's modules Removed on the Platform and is removed in the same
// reconcile; the module CRs the DSC owned are then garbage-collected and
// the Platform controller cleans the modules up afterwards
// (dsc_hard_reset_teardown.go, with the sources). The new DSC is created
// only once that is done (the validating webhook allows one
// DataScienceCluster). User resources (Notebooks, DSPAs, InferenceServices,
// model registries) are not owned by the DSC and survive; their controllers
// are gone until the components come back. A namespace the DSC (or what it
// owns) owns, and no other owner keeps, would not survive, so a hard reset
// is refused while one exists (namespaceOwnerBlocker, read with the
// signed-in user's own token).
//
// Before the delete, the new spec is validated against the live DSC (a
// server-side dry run), and the object to create is recorded in the
// operation ConfigMap: whatever stops the reset after the delete (a
// failure, the timeout, a lost lock, a restart of the tool), "Finish the
// hard reset" creates exactly that object once no DataScienceCluster
// exists (FinishHardReset). With it go the fields the new object keeps
// that this tool's field managers own in the old one: once the new
// DataScienceCluster exists, each manager is made an owner again
// (dsc_hard_reset_owners.go), so Clean up and MaaS Remove still know them
// as this tool's.

// The hard reset's waits. Tests shorten them; every wait runs on clk.
var (
	HardResetDeleteTimeout = 10 * time.Minute
	hardResetReadyTimeout  = 3 * time.Minute
	hardResetPollInterval  = 5 * time.Second
)

// platformName returns the platform the operator reports: the DSC's
// status.release.name, else the DSCInitialization's.
func (v *dscView) platformName(c *kube.Client) string {
	release, _ := v.status()["release"].(map[string]any)
	if name, _ := release["name"].(string); name != "" {
		return name
	}
	r, err := rhoai.ListServed(c, rhoai.DSCIGroup, "/apis/dscinitialization.opendatahub.io/%s/dscinitializations", nil, rhoai.DSCIFallbackVersions)
	if err != nil || r.Body == nil {
		return ""
	}
	var list struct {
		Items []struct {
			Status struct {
				Release struct {
					Name string `json:"name"`
				} `json:"release"`
			} `json:"status"`
		} `json:"items"`
	}
	if json.Unmarshal(r.Body, &list) != nil || len(list.Items) == 0 {
		return ""
	}
	return list.Items[0].Status.Release.Name
}

// managedPlatformRefusal is the refusal for a platform the hard reset is
// not offered on ("" on self-managed RHOAI).
func managedPlatformRefusal(platform string) string {
	if platform == SelfManagedPlatform {
		return ""
	}
	return fmt.Sprintf("The operator reports the platform as %q, not %q. Managed RHOAI recreates default-dsc itself, and on any platform this tool cannot identify a hard reset is not offered. Use the soft reset.",
		kube.NonEmpty(platform, "unknown"), SelfManagedPlatform)
}

// NewDefaultObject is the DataScienceCluster a hard reset creates: the
// release default (alm-examples) with components (ResetTarget: the release
// default's, with the toggles kept), the old DSC's name and the values of
// its protected fields (the workbench and AI Hub namespaces), where the
// default has the object that holds them.
func (v *dscView) NewDefaultObject(comps map[string]any) map[string]any {
	spec, _ := kube.NormalizeJSON(v.defaults).(map[string]any)
	if comps, _ = kube.NormalizeJSON(comps).(map[string]any); len(comps) > 0 {
		spec["components"] = comps
	}
	fields := make([]string, 0, len(v.protected))
	for f := range v.protected {
		fields = append(fields, f)
	}
	sort.Strings(fields)
	for _, f := range fields {
		keys := strings.Split(f, ".")
		old, ok := components.LookupPath(v.components(), keys)
		if !ok {
			continue
		}
		parent, ok := components.LookupPath(comps, keys[:len(keys)-1])
		if pm, isMap := parent.(map[string]any); ok && isMap {
			pm[keys[len(keys)-1]] = old
		}
	}
	meta := map[string]any{"name": v.name}
	if len(v.defaultsLabel) > 0 {
		meta["labels"] = v.defaultsLabel
	}
	return map[string]any{"apiVersion": v.apiVersion, "kind": "DataScienceCluster", "metadata": meta, "spec": spec}
}

// planHardReset plans the hard reset; keep keeps the components the user
// turned on (ResetTarget).
func (v *dscView) planHardReset(c *kube.Client, keep bool) *dscPlanned {
	p := v.newPlan("hard-reset")
	p.plan.KeepEnabled = keep
	if msg, code := v.readOnlyReason(); msg != "" {
		return p.refuse(msg, code)
	}
	if v.defaults == nil {
		return p.refuse(v.defaultsErr+" A hard reset needs the release default. Nothing was changed.", "prerequisites")
	}
	if msg := managedPlatformRefusal(v.platformName(c)); msg != "" {
		return p.refuse(msg, "managed_platform")
	}
	if why := OperatorDeploymentsBlocker(c); why != "" {
		return p.refuse("The RHOAI operator removes the DataScienceCluster's finalizer, so the deletion would hang: "+why+". Nothing was changed.", "prerequisites")
	}
	if why := namespaceOwnerBlocker(c); why != "" {
		return p.refuse("A hard reset is not possible. "+why+" Nothing was changed.", "prerequisites")
	}
	obj := v.NewDefaultObject(v.ResetTarget(p.plan, keep))
	created := v.asCreated(obj)
	text, err := yaml.Marshal(created)
	if err != nil {
		return p.refuse("Cannot build the new DataScienceCluster: "+err.Error(), "internal")
	}
	p.plan.NewObject = string(text)
	p.plan.DeleteTimeoutSeconds = int(HardResetDeleteTimeout / time.Second)
	p.plan.ProtectedFields = v.protectedFields()
	newSpec, _ := obj["spec"].(map[string]any)
	newComps, _ := newSpec["components"].(map[string]any)
	createdSpec, _ := created["spec"].(map[string]any)
	createdComps, _ := createdSpec["components"].(map[string]any)
	p.plan.Changes = v.changesBetween(v.defaultedComponents(v.components()), createdComps)
	for _, t := range v.tree {
		if len(t.Path) == 1 && v.componentEnabled(v.components(), t) {
			p.plan.TornDown = append(p.plan.TornDown, t.Key())
		}
		if t.Toggle && v.deployed(v.components(), t.Path) && !v.deployed(newComps, t.Path) {
			p.plan.StayRemoved = append(p.plan.StayRemoved, t.Key())
		}
	}
	removals := v.removalBlocks(c, v.components(), newComps, true)
	removals.addOwnedHolderChecks(c, v.uid)
	removals.applyTo(p)
	p.plan.Token = planToken("hard-reset", v.uid, v.apiVersion, created, keep)
	return p
}

// asCreated is obj as the API server stores it: its spec with what the
// installed CRD's defaults fill in (components.ApplySchemaDefaults). The plan shows
// and compares this object; the create sends obj and the API server fills
// in the same values.
func (v *dscView) asCreated(obj map[string]any) map[string]any {
	out, _ := kube.NormalizeJSON(obj).(map[string]any)
	if spec, ok := out["spec"].(map[string]any); ok {
		components.ApplySchemaDefaults(spec, v.spec)
	}
	return out
}

// hardResetRun emits the steps of the hard reset and keeps them as logs.
type hardResetRun struct {
	emit func(types.UpdateStepEvent)
	logs []string
	// summary is the activity log's line for a failed wait: names and
	// reasons only ("" to use the message's first line).
	summary string
}

func (r *hardResetRun) step(step, status, msg string) {
	r.logs = append(r.logs, msg)
	r.emit(types.UpdateStepEvent{Step: step, Status: status, Message: msg})
}

func (r *hardResetRun) fail(step, msg, code string) *types.OperationResponse {
	r.step(step, "failed", msg)
	return &types.OperationResponse{Success: false, Message: msg, Logs: r.logs, ErrorCode: code}
}

// dscDeleteOptions is the DeleteOptions of the hard reset: the DSC is deleted
// only if it is still the one the user reviewed (its UID), in the
// background: the garbage collector then deletes what it owns as owner-less
// objects, each module CR keeping its finalizer until its operator cleaned
// up. Foreground would also delete, in the foreground, the workloads a
// module CR owns while its operator may still need them (kubernetes v1.34
// garbagecollector.go:591-623; dsc_hard_reset_teardown.go). The reset waits
// for that cleanup itself (waitTeardown).
func dscDeleteOptions(uid, resourceVersion string) map[string]any {
	pre := map[string]any{"uid": uid}
	if resourceVersion != "" {
		pre["resourceVersion"] = resourceVersion
	}
	return map[string]any{"propagationPolicy": "Background", "preconditions": pre}
}

// deleteCheck reads the DSC right before its delete, after the dry runs,
// the end of a Dashboard Dev session (it can take minutes) and the record:
// it must still be the one reviewed (UID) with the spec reviewed, and
// nothing may hold a module the teardown waits for (holderChecks, and the
// modules of the CRs the DSC owns now). It returns the DSC as read, whose
// resourceVersion the delete is bound to (and whose managedFields and
// annotations give the marks the reset records), or why not to delete and
// the error code.
func (v *dscView) deleteCheck(c *kube.Client, holderChecks []string) (fresh map[string]any, meta kube.ObjectMeta, refusal, code string) {
	body, found, err := c.GetOptional(dscObjectPath(v.version, v.name))
	if err != nil {
		return nil, meta, "Cannot read DataScienceCluster " + v.name + " again right before deleting it: " + err.Error() + ".", kube.NonEmpty(kube.ErrorCodeFromK8sErr(err), "internal")
	}
	var obj map[string]any
	if found {
		if err := json.Unmarshal(body, &obj); err != nil {
			return nil, meta, "Cannot parse DataScienceCluster " + v.name + " read again right before deleting it: " + err.Error() + ".", "internal"
		}
	}
	if raw, err := json.Marshal(obj["metadata"]); err == nil {
		_ = json.Unmarshal(raw, &meta)
	}
	switch {
	case !found || meta.UID != v.uid:
		return nil, meta, fmt.Sprintf("DataScienceCluster %s was deleted or created again since it was checked.", v.name), "conflict"
	case !kube.JSONEqual(obj["spec"], v.obj["spec"]):
		return nil, meta, fmt.Sprintf("The spec of DataScienceCluster %s changed since you reviewed the hard reset. Review it again.", v.name), "conflict"
	case meta.ResourceVersion == "":
		return nil, meta, fmt.Sprintf("DataScienceCluster %s was read without a resourceVersion, so its delete cannot be limited to the object checked.", v.name), "internal"
	}
	check := removalCheck{holderChecks: slices.Clone(holderChecks)}
	check.addOwnedHolderChecks(c, v.uid)
	if blocks := append(check.blocked, holdersAppeared(c, check.holderChecks)...); len(blocks) > 0 {
		return nil, meta, strings.TrimSuffix(refusedResult(&types.DSCPlan{Blocked: blocks}).Message, " "), "prerequisites"
	}
	return obj, meta, "", ""
}

// finishHelp is said after every failure once the DSC was deleted: how to
// create exactly the planned object.
func finishHelp(yamlText string) string {
	return "Once no DataScienceCluster exists, use Finish the hard reset on the Components page: it creates exactly the object this reset planned (the tool recorded it). Or create it yourself with oc create -f - and this object:\n" + yamlText
}

// HardReset deletes the DataScienceCluster the user reviewed and creates
// the release default in its place. Steps: check, delete, wait_deleted,
// create, wait_ready. Every check runs before the delete: the plan's
// (removal blockers, the operator), the delete's and the new spec's server
// dry runs. It stops without creating anything when the old DSC is not
// gone by HardResetDeleteTimeout; it never removes a finalizer.
// revertDashboardDev ends a Dashboard Dev session before the hard reset
// changes anything (dashdev.RevertForOperationNote; tests replace it).
var revertDashboardDev = dashdev.RevertForOperationNote

// hardResetOperators reads the module operators the reset waits for
// (HardResetOperators; tests replace it).
var hardResetOperators = HardResetOperators

// operatorErrorCodeDashboardDevActive is operator.ErrorCodeDashboardDevActive
// (that package is a layer above).
const operatorErrorCodeDashboardDevActive = "dashboard_dev_active"

func HardReset(c *kube.Client, req types.DSCPlanRequest, emit func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
	r := &hardResetRun{emit: emit}
	r.step("check", "running", "Checking the DataScienceCluster, the operator and every component")
	if req.KeepEnabled == nil {
		res := keepEnabledMissing()
		return r.fail("check", res.Message, res.ErrorCode), nil
	}
	v, err := ReadView(c)
	if err != nil {
		return r.fail("check", "Cannot read the DataScienceCluster: "+err.Error()+". Nothing was changed.", kube.ErrorCodeFromK8sErr(err)), nil
	}
	p := v.planHardReset(c, *req.KeepEnabled)
	if p.plan.Refusal != "" || len(p.plan.Blocked) > 0 {
		res := refusedResult(p.plan)
		r.step("check", "failed", res.Message)
		res.Logs = append(r.logs, res.Logs...)
		return res, nil
	}
	if req.Confirm != v.name {
		return r.fail("check", fmt.Sprintf("Type the DataScienceCluster's name, %s, to confirm. Nothing was changed.", v.name), "validation"), nil
	}
	if req.Name != v.name || req.UID != v.uid || req.Token == "" || req.Token != p.plan.Token {
		return r.fail("check", "The DataScienceCluster or the release default changed since you reviewed the hard reset, so nothing was changed. Review it again.", "conflict"), nil
	}
	path := dscObjectPath(v.version, v.name)
	if _, _, err := kube.DeleteWithOptions(c, path, dscDeleteOptions(v.uid, ""), true); err != nil {
		return r.fail("check", kube.RefusedBy(err)+" refused deleting the DataScienceCluster in its dry run: "+rhoai.ConversionMessage(err)+". Nothing was changed.", kube.NonEmpty(kube.ErrorCodeFromK8sErr(err), "validation")), nil
	}
	obj := v.NewDefaultObject(v.ResetTarget(&types.DSCPlan{}, *req.KeepEnabled))
	// The new spec in a dry run against the live DSC: the schema
	// (fieldValidation=Strict), the CRD's validation rules and the
	// operator's validating webhook see it before anything is deleted. The
	// test of the UID makes it about this DSC only.
	validate := []kube.JSONPatchOp{components.PatchOp("test", []string{"metadata", "uid"}, v.uid), components.PatchOp("replace", []string{"spec"}, obj["spec"])}
	if _, err := patchDSCFields(c, path, validate, true); err != nil {
		// A failed test of the UID gets the same bare 422 as a refused
		// spec (see dsc_manager.go): the DSC read again tells them apart.
		if kube.IsK8sError(err, http.StatusUnprocessableEntity) {
			if meta, found, rerr := kube.ReadObjectMeta(c, path); rerr == nil && (!found || meta.UID != v.uid) {
				return r.fail("check", fmt.Sprintf("DataScienceCluster %s was deleted or created again after it was checked. Nothing was changed. Review the hard reset again.", v.name), "conflict"), nil
			}
		}
		return r.fail("check", "The API server refused the release default in a dry run against DataScienceCluster "+v.name+": "+rhoai.ConversionMessage(err)+". Nothing was changed.", kube.NonEmpty(kube.ErrorCodeFromK8sErr(err), "validation")), nil
	}
	createYAML := p.plan.NewObject
	objJSON, err := json.Marshal(obj)
	if err != nil {
		return r.fail("check", "Cannot build the new DataScienceCluster: "+err.Error()+". Nothing was changed.", "internal"), nil
	}
	// The module operators whose removal (the platform's phase 2) the reset
	// waits for after their module CRs are gone.
	ops, refusal, err := hardResetOperators(c, v.uid)
	if err != nil {
		return r.fail("check", "Cannot read the module CRs the DataScienceCluster owns and their operators: "+err.Error()+". Nothing was changed.", kube.NonEmpty(kube.ErrorCodeFromK8sErr(err), "prerequisites")), nil
	}
	if refusal != "" {
		return r.fail("check", "A hard reset is not possible: "+refusal+". Nothing was changed.", "prerequisites"), nil
	}
	// Nothing may hold a module the teardown waits for (a model made since
	// the plan would hang it), checked before the Dashboard Dev session
	// ends, so a refusal changes nothing.
	if _, _, refusal, code := v.deleteCheck(c, p.holderChecks); refusal != "" {
		return r.fail("check", refusal+" Nothing was changed.", code), nil
	}
	// A Dashboard Dev session ends then, as before Update and Refresh: the
	// recreated DataScienceCluster must bring the release dashboard.
	note, err := revertDashboardDev(c)
	if err != nil {
		return r.fail("check", "Could not end the Dashboard Dev session, so the hard reset was not started: "+err.Error()+". The DataScienceCluster was not changed.", operatorErrorCodeDashboardDevActive), nil
	}
	// What a stop before the delete has changed: nothing, or the ended
	// Dashboard Dev session.
	unchanged := " Nothing was changed."
	if note != "" {
		r.logs = append(r.logs, note)
		// The revert can take minutes: a module CR made meanwhile changes
		// what the teardown waits for, so the operators are read again.
		const ended = " Only the Dashboard Dev session was ended; the DataScienceCluster was not changed."
		unchanged = ended
		ops, refusal, err = hardResetOperators(c, v.uid)
		if err != nil {
			return r.fail("check", "Cannot read the module CRs the DataScienceCluster owns and their operators: "+err.Error()+"."+ended, kube.NonEmpty(kube.ErrorCodeFromK8sErr(err), "prerequisites")), nil
		}
		if refusal != "" {
			return r.fail("check", "A hard reset is not possible: "+refusal+"."+ended, "prerequisites"), nil
		}
	}
	// The dashboard's operator detached for a Dashboard Dev session on
	// RHOAI 3.7 must be back with its PlatformModule now (fail closed).
	if left := DashboardDevSessionLeft(ops); left != "" {
		return r.fail("check", "A hard reset is not possible: "+left+"."+unchanged, "prerequisites"), nil
	}
	// Last, right before the delete, again: the revert can take minutes (a
	// model made meanwhile would hang the teardown), and the delete is bound
	// to the DSC as read now.
	fresh, freshMeta, refusal, code := v.deleteCheck(c, p.holderChecks)
	if refusal != "" {
		return r.fail("check", refusal+unchanged, code), nil
	}
	// The kept fields this tool's field managers own, and its annotation
	// marks on kept fields, from that same read: what the delete takes away.
	owners, marks := v.keptFieldOwners(fresh, freshMeta, p.plan.Kept, obj), v.keptAnnotationMarks(fresh, freshMeta, p.plan.Kept, obj)
	rec := &types.DSCHardResetRecord{Name: v.name, OldUID: v.uid, APIVersion: v.apiVersion, Object: string(objJSON), YAML: createYAML,
		OperatorCSV: v.op.Name, OperatorVersion: v.op.Version, User: kube.GetUser(c), StartedAt: kube.Clock().Now().UTC().Format(time.RFC3339),
		FieldOwners: owners, AnnotationMarks: marks}
	for _, o := range ops {
		rec.ModuleOperators = append(rec.ModuleOperators, o.Record())
	}
	// Recorded before the delete it is bound to (the delete's
	// resourceVersion precondition refuses a DSC changed meanwhile).
	if err := record.SaveDSCHardResetRecord(c, rec); err != nil {
		return r.fail("check", "Cannot record the DataScienceCluster this reset creates, so the reset could not be finished after a failure: "+err.Error()+"."+unchanged, kube.NonEmpty(kube.ErrorCodeFromK8sErr(err), "internal")), nil
	}
	rv := freshMeta.ResourceVersion
	kept := ""
	if len(p.plan.Kept) > 0 {
		kept = ", keeping " + strings.Join(p.plan.Kept, ", ")
	}
	r.step("check", "success", fmt.Sprintf("DataScienceCluster %s can be reset: %d components are torn down and the release default of operator %s is created%s", v.name, len(p.plan.TornDown), v.op.Version, kept))

	r.step("delete", "running", "Deleting DataScienceCluster "+v.name)
	sent := kube.Clock().Now()
	if err := deleteDSCBounded(c, path, dscDeleteOptions(v.uid, rv), sent); err != nil {
		if dscDeleteRefused(err) {
			record.ClearDSCHardResetRecord(c)
			if kube.IsK8sNotFound(err) || kube.IsK8sConflict(err) {
				return r.fail("delete", "DataScienceCluster "+v.name+" changed, or was deleted or replaced, since the last check, so this reset did not delete it."+unchanged+" Reload the page and review it again.", "conflict"), nil
			}
			return r.fail("delete", "Deleting the DataScienceCluster failed: "+rhoai.ConversionMessage(err)+"."+unchanged, kube.ErrorCodeFromK8sErr(err)), nil
		}
		// No definite answer (the answer lost, a timeout, a 5xx): the API
		// server may have applied the delete, or may still apply it (a 504
		// says it may still be processing it). The DSC is read until the
		// delete's bound; the bound is this tool's own, so a DSC still
		// there after it does not prove the delete will never be applied,
		// and the record stays (Dismiss, or Finish once the DSC is gone).
		why, bound := rhoai.ConversionMessage(err), sent.Add(record.PendingCreateBound)
		until := bound.UTC().Format(time.RFC3339)
		r.step("delete", "running", fmt.Sprintf("Deleting DataScienceCluster %s got no definite answer (%s); reading it until %s to see whether the delete was applied", v.name, why, until))
		switch outcome, readAt, readErr := awaitDSCDeleteOutcome(c, path, v.uid, bound); outcome {
		case dscDeleteNotApplied:
			record.Action(c, "hard-reset-dsc", v.name+": the delete got no definite answer, and the DataScienceCluster was still there and not being deleted when read last", false)
			return r.fail("delete", fmt.Sprintf("Deleting DataScienceCluster %s got no definite answer (%s). Read at %s, it was still there and not being deleted; this tool cannot rule out that the API server still applies the delete. The reset stopped here and keeps its record. If the DataScienceCluster stays, dismiss the recorded hard reset on the Components page. %s",
				v.name, why, readAt.UTC().Format(time.RFC3339), finishHelp(createYAML)), kube.ErrorCodeFromK8sErr(err)), nil
		case dscDeleteUnknown:
			code := kube.NonEmpty(kube.ErrorCodeFromK8sErr(readErr), "timeout")
			if c.Context().Err() != nil {
				code = "interrupted"
			}
			record.Action(c, "hard-reset-dsc", v.name+": the delete got no definite answer, and whether it was applied is unknown", false)
			return r.fail("delete", fmt.Sprintf("Deleting DataScienceCluster %s got no definite answer (%s), and whether the API server applied it is unknown: %v. The reset stopped here and keeps its record. Check the DataScienceCluster with oc get datasciencecluster %s -o yaml. If it stays and is not being deleted, dismiss the recorded hard reset on the Components page. If it is gone or being deleted, the delete was applied. %s",
				v.name, why, readErr, v.name, finishHelp(createYAML)), code), nil
		}
		r.step("delete", "running", "DataScienceCluster "+v.name+" is being deleted or is gone: the delete was applied")
	}
	record.Action(c, "hard-reset-dsc", v.name+": deleted (uid "+v.uid+") for a hard reset", true)
	r.step("delete", "success", "Deleted DataScienceCluster "+v.name+" (propagation Background); the operator marks its modules Removed")

	r.step("wait_deleted", "running", "Waiting until the DataScienceCluster is gone and the platform has cleaned up its modules")
	if res := waitDSCGone(c, path, v, ops, r, createYAML); res != nil {
		// The activity log keeps names and reasons, not the operators'
		// condition text (the stream message has it).
		record.Action(c, "hard-reset-dsc", v.name+": "+kube.NonEmpty(r.summary, firstLine(res.Message)), false)
		return res, nil
	}

	r.step("create", "running", "Creating the release default DataScienceCluster "+v.name)
	uid, msg, code := createPlannedDSC(c, v.version, obj, rec)
	if msg != "" {
		res := r.fail("create", "The old DataScienceCluster was deleted, but "+msg+" "+finishHelp(createYAML), code)
		record.Action(c, "hard-reset-dsc", v.name+": deleted, creating the release default failed", false)
		return res, nil
	}
	record.Action(c, "hard-reset-dsc", v.name+": the release default of operator "+v.op.Version+" created", true)
	created := "Created the release default DataScienceCluster " + v.name
	if n := len(owners) + len(marks); n > 0 {
		r.step("create", "running", fmt.Sprintf("%s; putting back this tool's %d %s on the fields it kept", created, n, kube.Verb(n, "mark", "marks")))
	}
	// The record stays until the marks are back (restoreAfterCreate).
	logs, warning := restoreAfterCreate(c, rec, "hard-reset-dsc", path, uid, obj)
	r.logs = append(r.logs, logs...)
	r.step("create", "success", strings.TrimSpace(created+". "+warning))

	r.step("wait_ready", "running", "Waiting for the components to be ready")
	msg = waitDSCReady(c, path, r)
	if warning != "" {
		msg += " " + warning
	}
	slog.Info("dsc hard reset", "dsc", v.name, "user", kube.GetUser(c))
	return &types.OperationResponse{Success: true, Message: msg, Logs: r.logs}, nil
}

// deleteDSCBounded sends the hard reset's delete of the DSC at path (opts:
// dscDeleteOptions). It asks the API server to give up on it after
// kube.CreateTimeout and is not sent later than createSendWindow after sent,
// so a delete the API server applies is applied within
// record.PendingCreateBound of sent (awaitDSCDeleteOutcome).
func deleteDSCBounded(c *kube.Client, path string, opts map[string]any, sent time.Time) error {
	ctx, cancel := kube.Clock().WithDeadline(c.Context(), sent.Add(createSendWindow))
	defer cancel()
	_, _, err := kube.DeleteWithOptionsTimeout(c.WithContext(ctx), path, opts, kube.CreateTimeout)
	return err
}

// dscDeleteRefused reports whether a delete of the DSC that failed with err
// deleted nothing: the API server refused it outright (createRefused: a 4xx
// but 408), or this tool did not send it. The client sends a DELETE again
// only after a 429, which the API server answers before it handles the
// request (kube retryWait), so a 404 or 409 answers the only delete it
// handled, never one it applied before.
func dscDeleteRefused(err error) bool {
	var unsent *kube.UnsentRequestError
	return createRefused(err) || errors.As(err, &unsent)
}

// dscDeleteOutcome is what reads of the DSC tell about a delete of it that
// got no definite answer.
type dscDeleteOutcome int

const (
	// dscDeleteApplied: the DSC is gone, being deleted, or replaced (another UID).
	dscDeleteApplied dscDeleteOutcome = iota
	// dscDeleteNotApplied: read after the delete's bound, it is still the
	// one deleted, and not being deleted (the API server may still apply
	// the delete: the bound is this tool's own).
	dscDeleteNotApplied
	// dscDeleteUnknown: no read after the bound succeeded, or the reset was
	// stopped.
	dscDeleteUnknown
)

// awaitDSCDeleteOutcome reads the DSC at path (uid: the one deleted) every
// hardResetPollInterval after a delete without a definite answer, until it
// is gone or being deleted, or a read that starts at or after bound finds
// it still there and not being deleted (dscDeleteNotApplied, with the time
// of that read). A read that fails before bound is tried again; one at or
// after it, or a stop, leaves the outcome unknown, and the error says why.
func awaitDSCDeleteOutcome(c *kube.Client, path, uid string, bound time.Time) (dscDeleteOutcome, time.Time, error) {
	stopped := func() error { return fmt.Errorf("the reset was stopped (%s)", stopCause(c.Context())) }
	for {
		readAt := kube.Clock().Now()
		meta, found, err := kube.ReadObjectMeta(c, path)
		switch {
		case err != nil && c.Context().Err() != nil:
			return dscDeleteUnknown, readAt, stopped()
		case err != nil && !readAt.Before(bound):
			return dscDeleteUnknown, readAt, fmt.Errorf("it could not be read (%w)", err)
		case err != nil:
			// Tried again at the next poll.
		case !found || meta.UID != uid || meta.DeletionTimestamp != "":
			return dscDeleteApplied, readAt, nil
		case !readAt.Before(bound):
			return dscDeleteNotApplied, readAt, nil
		}
		if kube.Clock().Sleep(c.Context(), hardResetPollInterval) != nil {
			return dscDeleteUnknown, readAt, stopped()
		}
	}
}

// firstLine is s up to its first line break.
func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// createSendWindow is how long after its recorded start the create of the
// new DSC may still be sent (the record write before it included): the API
// server gives up on it kube.CreateTimeout after it arrives, so a create
// sent in time is stored, if at all, within record.PendingCreateBound of
// its start, the window createdByReset adopts in. The margin covers the
// start recorded in whole seconds and the request's way there.
const createSendWindow = record.PendingCreateBound - kube.CreateTimeout - 5*time.Second

// createPlannedDSC creates obj at version after checking that no
// DataScienceCluster exists (the operator allows one, and one that
// appeared meanwhile is someone else's) and a server-side dry run, with
// fieldValidation=Strict. Right before the create it records on rec a new
// create id and the time it starts (a record that cannot be written
// creates nothing); the object sent (the dry run's too) carries that id as
// its create-id annotation, the create asks the API server to give up
// after kube.CreateTimeout, and it is not sent later than createSendWindow
// after its start, so createdByReset finds the object it makes. A create
// refused outright stored nothing: the record forgets it (when that write
// fails, Finish waits out the create's bound). It returns the UID of the
// object created, or why it did not create it and an error code.
func createPlannedDSC(c *kube.Client, version string, obj map[string]any, rec *types.DSCHardResetRecord) (uid, why, code string) {
	listPath := fmt.Sprintf(rhoai.DSCListFmt, version)
	body, _, err := c.Get(listPath)
	if err != nil {
		return "", "the DataScienceClusters could not be listed before creating one: " + rhoai.ConversionMessage(err) + ". Nothing was created.", kube.NonEmpty(kube.ErrorCodeFromK8sErr(err), "internal")
	}
	var list struct {
		Items []struct {
			Metadata kube.ObjectMeta `json:"metadata"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return "", "the list of DataScienceClusters could not be read: " + err.Error() + ". Nothing was created.", "internal"
	}
	if len(list.Items) > 0 {
		return "", fmt.Sprintf("DataScienceCluster %s now exists (someone else, or the operator, created it), so nothing was created. Review it on the Components page.", list.Items[0].Metadata.Name), "conflict"
	}
	id, err := record.NewCreateID()
	if err != nil {
		return "", "the create could not be prepared (no random create id), so nothing was created.", "internal"
	}
	raw, err := json.Marshal(withCreateID(obj, id))
	if err != nil {
		return "", "the new DataScienceCluster could not be encoded: " + err.Error() + ". Nothing was created.", "internal"
	}
	q := url.Values{"fieldManager": {ComponentsManager}, "fieldValidation": {"Strict"}, "timeout": {kube.CreateTimeoutQuery()}}
	dry := url.Values{"fieldManager": {ComponentsManager}, "fieldValidation": {"Strict"}, "dryRun": {"All"}}
	if _, _, err := c.Do(http.MethodPost, listPath, "application/json", raw, dry); err != nil {
		return "", "the API server refused the release default in its dry run: " + rhoai.ConversionMessage(err) + ". Nothing was created.", kube.NonEmpty(kube.ErrorCodeFromK8sErr(err), "validation")
	}
	start := kube.Clock().Now()
	ctx, cancel := kube.Clock().WithDeadline(c.Context(), start.Add(createSendWindow))
	defer cancel()
	sc := c.WithContext(ctx)
	rec.CreateID, rec.CreateStartedAt = id, start.UTC().Format(time.RFC3339)
	if err := record.SaveDSCHardResetRecord(sc, rec); err != nil {
		return "", "the create could not be recorded before it was sent (" + kube.FactReadProblem(err) + "), so nothing was created.", kube.NonEmpty(kube.ErrorCodeFromK8sErr(err), "internal")
	}
	answer, _, err := sc.Do(http.MethodPost, listPath, "application/json", raw, q)
	if err != nil {
		if createRefused(err) {
			rec.CreateID, rec.CreateStartedAt = "", ""
			if serr := record.SaveDSCHardResetRecord(c, rec); serr != nil {
				kube.LogFactReadFailure("the hard reset record keeps a refused create; Finish waits out its bound", "dsc hard reset record", serr)
			}
		}
		return "", "creating the release default failed: " + rhoai.ConversionMessage(err) + ".", kube.NonEmpty(kube.ErrorCodeFromK8sErr(err), "internal")
	}
	meta, _ := kube.ParseObjectMeta(answer)
	return meta.UID, "", ""
}

// createRefused reports whether a create that failed with err stored
// nothing: the API server refused it outright (a 4xx but 408: validation,
// admission, a name taken, throttling). A 408 or 5xx, or no answer at all,
// may still be stored after the answer.
func createRefused(err error) bool {
	var k8s *kube.K8sError
	return errors.As(err, &k8s) && k8s.Status >= 400 && k8s.Status < 500 && k8s.Status != http.StatusRequestTimeout
}

// withCreateID is a copy of obj whose metadata.annotations carry createID
// as record.CreateIDAnnotation ("" leaves obj as it is). Only the create's
// body carries it: the record's object and YAML, the plan and the logs do
// not.
func withCreateID(obj map[string]any, createID string) map[string]any {
	out, _ := kube.NormalizeJSON(obj).(map[string]any)
	if createID == "" || out == nil {
		return out
	}
	meta, _ := out["metadata"].(map[string]any)
	if meta == nil {
		meta = map[string]any{}
		out["metadata"] = meta
	}
	ann, _ := meta["annotations"].(map[string]any)
	if ann == nil {
		ann = map[string]any{}
		meta["annotations"] = ann
	}
	ann[record.CreateIDAnnotation] = createID
	return out
}

// createdByReset reports whether the DataScienceCluster meta is the one
// rec's last create made: it has the recorded name, carries the recorded
// create id and was made within that create's time window (the rule a
// pending create is adopted by, record.Adoptable). Never for a record
// without a create id (one from before it was kept).
func createdByReset(rec *types.DSCHardResetRecord, meta kube.ObjectMeta) bool {
	return rec.CreateID != "" && meta.Name == rec.Name &&
		record.Adoptable(meta, record.PendingCreate{Nonce: rec.CreateID, StartedAt: rec.CreateStartedAt})
}

// dscWaitState is what one poll of a DSC being deleted or provisioned sees.
type dscWaitState struct {
	found      bool
	uid        string
	finalizers []string
	conditions []types.DSCConditionView
}

func readDSCWaitState(c *kube.Client, path string) (dscWaitState, error) {
	body, exists, err := c.GetOptional(path)
	if err != nil {
		return dscWaitState{}, err
	}
	if !exists {
		return dscWaitState{}, nil
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return dscWaitState{}, err
	}
	v := &dscView{obj: obj}
	var meta kube.ObjectMeta
	if raw, err := json.Marshal(obj["metadata"]); err == nil {
		_ = json.Unmarshal(raw, &meta)
	}
	return dscWaitState{found: true, uid: meta.UID, finalizers: meta.Finalizers, conditions: v.conditions()}, nil
}

// stopCause words why the operation's context ended (a lost lock names
// itself).
func stopCause(ctx context.Context) string {
	if cause := context.Cause(ctx); cause != nil {
		return cause.Error()
	}
	return "stopped"
}

// waitDSCGone polls until the old DSC is gone and its teardown is done
// (dsc_hard_reset_teardown.go): no module CR it owned is left, the module
// operators of those CRs (ops) are removed, and the Platform reports no
// module pending deletion. A read that fails is tried again until the
// deadline (the API server or the conversion webhook can be briefly
// unavailable while the operator cleans up). It returns the failed result
// when that is not done in time, a DSC with another UID appears, or the
// operation is stopped; nil once it is done. Every failure carries the
// planned object (yamlText) and the way to finish the reset.
func waitDSCGone(c *kube.Client, path string, v *dscView, ops []HardResetOperator, r *hardResetRun, yamlText string) *types.OperationResponse {
	deadline := kube.Clock().Now().Add(HardResetDeleteTimeout)
	last := ""
	var st dscWaitState
	var td TeardownState
	var readErr error
	gone := false
	interrupted := func() *types.OperationResponse {
		return r.fail("wait_deleted", fmt.Sprintf("The reset was stopped (%s) while DataScienceCluster %s and its modules were being removed. Nothing was created. %s", stopCause(c.Context()), v.name, finishHelp(yamlText)), "interrupted")
	}
	for {
		if c.Context().Err() != nil {
			return interrupted()
		}
		var err error
		st, err = readDSCWaitState(c, path)
		if err == nil && !st.found {
			if !gone {
				gone = true
				r.step("wait_deleted", "running", "DataScienceCluster "+v.name+" is gone")
			}
			td, err = readTeardown(c, v.uid, ops)
		}
		switch {
		case err != nil && c.Context().Err() != nil:
			return interrupted()
		case err != nil:
			readErr = err
			if msg := "Cannot read the cluster now (" + err.Error() + "); trying again"; msg != last {
				last = msg
				r.step("wait_deleted", "running", msg)
			}
		case !st.found && td.done():
			r.step("wait_deleted", "success", "DataScienceCluster "+v.name+" is gone and the platform has cleaned up its modules")
			return nil
		case !st.found:
			readErr = nil
			if msg := td.Progress(); msg != last {
				last = msg
				r.step("wait_deleted", "running", msg)
			}
		case st.uid != v.uid:
			return r.fail("wait_deleted", fmt.Sprintf("A new DataScienceCluster %s appeared (UID %s) before this reset created one: someone else, or the operator, created it. This reset creates nothing. Review it on the Components page. The object this reset planned was:\n%s", v.name, st.uid, yamlText), "conflict")
		default:
			readErr = nil
			if msg := deletionProgress(st); msg != last {
				last = msg
				r.step("wait_deleted", "running", msg)
			}
		}
		if !kube.Clock().Now().Before(deadline) {
			break
		}
		if err := kube.Clock().Sleep(c.Context(), hardResetPollInterval); err != nil {
			return interrupted()
		}
	}
	if readErr != nil {
		return r.fail("wait_deleted", fmt.Sprintf("The cluster could not be read for the last poll of %s: %v. Nothing was created. Check the DataScienceCluster with oc get datasciencecluster %s -o yaml and the modules in Diagnostics (Platform modules). %s",
			HardResetDeleteTimeout, readErr, v.name, finishHelp(yamlText)), kube.NonEmpty(kube.ErrorCodeFromK8sErr(readErr), "timeout"))
	}
	if !st.found {
		r.summary = fmt.Sprintf("deleted; after %s %s", HardResetDeleteTimeout, td.Summary())
		return r.fail("wait_deleted", fmt.Sprintf("DataScienceCluster %s is gone, but after %s %s. Nothing was created. %s",
			v.name, HardResetDeleteTimeout, td.Stuck(), finishHelp(yamlText)), "timeout")
	}
	r.summary = fmt.Sprintf("still being deleted after %s: finalizer %s remains", HardResetDeleteTimeout, kube.NonEmpty(strings.Join(st.finalizers, ", "), "none"))
	return r.fail("wait_deleted", fmt.Sprintf("DataScienceCluster %s is still being deleted after %s: finalizer %s remains (%s). The RHOAI operator's DSC finalizer only marks the DSC's modules Removed on the Platform and is removed in the same reconcile, so a finalizer that stays means the operator has not processed the deletion: check that it runs and read its logs (its Deployment, named in the installed CSV, is in namespace %s). Nothing was created. "+
		"Do not remove the finalizer by hand: the modules would not be marked Removed. %s",
		v.name, HardResetDeleteTimeout, kube.NonEmpty(strings.Join(st.finalizers, ", "), "none"), kube.NonEmpty(modulesNote(st), "no module status reported"), rhoai.SubNS, finishHelp(yamlText)), "timeout")
}

// deletionProgress words a poll of the DSC being deleted.
func deletionProgress(st dscWaitState) string {
	msg := "Still deleting: finalizer " + kube.NonEmpty(strings.Join(st.finalizers, ", "), "none")
	if note := modulesNote(st); note != "" {
		msg += "; " + note
	}
	return msg
}

// modulesNote is the ModulesReady condition's message, which lists the
// modules pending deletion.
func modulesNote(st dscWaitState) string {
	for _, cd := range st.conditions {
		if cd.Type == "ModulesReady" && cd.Message != "" {
			return "ModulesReady: " + kube.TruncateText(cd.Message, 300)
		}
	}
	return ""
}

// waitDSCReady polls the new DSC until its Ready condition is True, and
// words what is still provisioning when hardResetReadyTimeout passes.
func waitDSCReady(c *kube.Client, path string, r *hardResetRun) string {
	deadline := kube.Clock().Now().Add(hardResetReadyTimeout)
	last := ""
	var st dscWaitState
	for {
		var err error
		st, err = readDSCWaitState(c, path)
		if err == nil && st.found {
			if ready, waiting := readyState(st); ready {
				r.step("wait_ready", "success", "The DataScienceCluster is Ready")
				return "The DataScienceCluster was reset to the release default and is Ready."
			} else if waiting != last {
				last = waiting
				r.step("wait_ready", "running", "Still provisioning: "+waiting)
			}
		}
		if !kube.Clock().Now().Before(deadline) {
			break
		}
		if kube.Clock().Sleep(c.Context(), hardResetPollInterval) != nil {
			break
		}
	}
	msg := fmt.Sprintf("The DataScienceCluster was reset to the release default. It is not Ready yet after %s: %s. The operator keeps provisioning; this page shows each component as it comes up.", hardResetReadyTimeout, kube.NonEmpty(last, "no status reported yet"))
	r.step("wait_ready", "success", msg)
	return msg
}

// readyState reports Ready=True, or the conditions that are not True yet
// (Removed components are not waited for).
func readyState(st dscWaitState) (bool, string) {
	var waiting []string
	for _, cd := range st.conditions {
		if cd.Type == "Ready" && cd.Status == "True" {
			return true, ""
		}
		if cd.Status != "True" && cd.Reason != "Removed" && !strings.HasSuffix(cd.Type, "Dependencies") {
			waiting = append(waiting, cd.Type+" ("+kube.NonEmpty(cd.Reason, cd.Status)+")")
		}
	}
	return false, strings.Join(waiting, ", ")
}

// --- finishing a hard reset ---------------------------------------------------

// What Finish the hard reset does, as its token binds it: create the
// recorded DataScienceCluster, put back the marks on the one the record
// names, or take the one that carries the reset's create id as the reset's
// and put back the marks on it.
const (
	FinishCreate = "create"
	FinishMarks  = "marks"
	FinishAdopt  = "adopt"
)

// PendingHardResetToken binds "Finish the hard reset" to the action
// reviewed (action, on the DataScienceCluster uid; "" for a create), the
// recorded object, the marks it puts back, its phase and its last create
// (id and start): a record edited after the review, or a cluster on which
// Finish would now do something else, is refused.
func PendingHardResetToken(rec *types.DSCHardResetRecord, action, uid string) string {
	return planToken("finish-hard-reset", action, uid, rec.Name, rec.APIVersion, rec.Object, rec.FieldOwners, rec.AnnotationMarks, rec.Phase, rec.NewUID, rec.CreateID, rec.CreateStartedAt)
}

// finishAction is what Finish the hard reset does with rec while live is
// the DataScienceCluster (nil: none exists): FinishCreate, FinishMarks on
// the one the record names, FinishAdopt on the one that carries the
// reset's create id (createdByReset); or why it does nothing and the error
// code. A DataScienceCluster being deleted gets nothing.
func finishAction(rec *types.DSCHardResetRecord, live *kube.ObjectMeta) (action, refusal, code string) {
	if live == nil {
		if rec.Phase != "" {
			return "", "The recorded hard reset already created its DataScienceCluster, which is gone now, so Finish creates nothing. Create DataScienceCluster creates the release default again, without the old name and namespaces. Nothing was changed.", "conflict"
		}
		return FinishCreate, "", ""
	}
	action = FinishMarks
	switch {
	case rec.Phase == types.DSCHardResetRestoring && rec.NewUID != "" && live.UID == rec.NewUID:
	case rec.Phase == "" && createdByReset(rec, *live):
		action = FinishAdopt
	default:
		return "", fmt.Sprintf("DataScienceCluster %s now exists, so there is nothing to finish. Nothing was changed.", live.Name), "conflict"
	}
	if live.DeletionTimestamp != "" {
		return "", fmt.Sprintf("DataScienceCluster %s is being deleted, so this tool's marks are not put back on it. Nothing was changed.", live.Name), "conflict"
	}
	return action, "", ""
}

// earlierCreateRefusal is the refusal of any create of a DataScienceCluster
// (Finish's, Create DataScienceCluster's) while the last create of rec's
// may still be stored ("" when it may not): a create now would fail, or
// race that one.
func earlierCreateRefusal(rec *types.DSCHardResetRecord) string {
	if !earlierCreateMayBeStored(rec) {
		return ""
	}
	return fmt.Sprintf("A hard reset sent its create of DataScienceCluster %s at %s, and the API server may still store it for up to %s after that. Nothing was changed; check again after that time.",
		rec.Name, rec.CreateStartedAt, record.PendingCreateBound)
}

// EarlierCreateRefusal reads the recorded hard reset and returns
// earlierCreateRefusal of it, failing closed: a record that cannot be read
// refuses too. It returns the refusal and its error code ("" when a create
// may go ahead).
func EarlierCreateRefusal(c *kube.Client) (msg, code string) {
	rec, err := record.ReadDSCHardResetRecord(c)
	if err != nil {
		return "Cannot check whether an earlier create of a hard reset is still pending (" + kube.FactReadProblem(err) + "). Nothing was changed; try again.", kube.NonEmpty(kube.ErrorCodeFromK8sErr(err), "internal")
	}
	if rec == nil {
		return "", ""
	}
	if msg := earlierCreateRefusal(rec); msg != "" {
		return msg, "conflict"
	}
	return "", ""
}

// earlierCreateMayBeStored reports whether the last create of rec's
// DataScienceCluster may still be stored (it was sent, and its bound,
// record.PendingCreateBound after its start, has not passed).
func earlierCreateMayBeStored(rec *types.DSCHardResetRecord) bool {
	return rec.CreateID != "" && record.MayStillStore(record.PendingCreate{StartedAt: rec.CreateStartedAt})
}

// PendingHardReset is the recorded hard reset the Components page offers to
// finish, as finishAction decides: while no DataScienceCluster exists and
// the reset never created one (once it did, only Dismiss), or while the one it created
// (live) exists and only its marks are left to put back: the record says so
// (Phase DSCHardResetRestoring, its UID), or the run stopped before it
// recorded that and the DSC carries the reset's create id (Adopt). live is
// nil when no DataScienceCluster exists.
func PendingHardReset(c *kube.Client, live *kube.ObjectMeta) (*types.DSCPendingHardReset, error) {
	st, err := record.ReadDSCHardResetState(c)
	rec := st.Record
	if err != nil || rec == nil {
		return nil, err
	}
	p := &types.DSCPendingHardReset{Name: rec.Name, APIVersion: rec.APIVersion, NewObject: rec.YAML, OperatorVersion: rec.OperatorVersion,
		User: rec.User, StartedAt: rec.StartedAt, DismissToken: dismissToken(rec.Name, st.Raw),
		FieldMarks: len(rec.FieldOwners) + len(rec.AnnotationMarks)}
	// Dismiss is offered as its endpoint allows it: not while an earlier
	// create may still be stored, nor while an operation holds the lock.
	p.DismissBlocked = dismissRefusal(rec)
	if p.DismissBlocked == "" && st.Locked {
		p.DismissBlocked = "An operation is running on this cluster. Dismiss the hard reset after it finishes."
	}
	p.CanDismiss = p.DismissBlocked == ""
	action, refusal, _ := finishAction(rec, live)
	if live == nil {
		// While no DSC exists, Finish is offered only when it would create
		// one; otherwise the record can only be dismissed.
		p.EarlierCreatePending = earlierCreateMayBeStored(rec)
		if refusal != "" {
			p.Blocked = strings.TrimSuffix(refusal, " Nothing was changed.")
			return p, nil
		}
		p.Token = PendingHardResetToken(rec, action, "")
		return p, nil
	}
	switch {
	case refusal != "" && live.UID == rec.OldUID && (live.DeletionTimestamp != "" || st.Locked):
		// The DSC the reset deletes is going, or the reset still runs:
		// nothing to offer yet.
		return nil, nil
	case refusal != "" && live.UID == rec.OldUID:
		// The DSC the reset reviewed is still there, not being deleted, and
		// nothing runs: the reset stopped before its delete, or its delete
		// got no definite answer (the API server may still apply it; once
		// the DSC is gone, Finish is offered).
		p.Blocked = fmt.Sprintf("DataScienceCluster %s, which the hard reset was to delete, is still there and is not being deleted; only the reset's record is left. If the DataScienceCluster is deleted after all, Finish the hard reset is offered.", live.Name)
		return p, nil
	case refusal != "":
		// Nothing to finish on this DSC: the record can only be dismissed.
		p.Blocked = strings.TrimSuffix(refusal, " Nothing was changed.")
		return p, nil
	}
	p.Token = PendingHardResetToken(rec, action, live.UID)
	if action == FinishAdopt {
		p.Adopt = true
	} else {
		p.Phase = rec.Phase
	}
	return p, nil
}

// FinishHardReset creates the DataScienceCluster a hard reset recorded
// and did not create, exactly as recorded, behind the hard reset's guards:
// it is the object the user reviewed (its token), no DataScienceCluster
// exists, the CRD still stores the recorded version, the installed operator
// is still the one whose release default it is, the platform is
// self-managed, the operator runs, and the API server accepts it in a dry
// run. When the DataScienceCluster the reset created exists (the record
// names its UID, or it carries the reset's create id: createdByReset), it
// runs the same guards (finishGuards) and puts back only the marks
// (finishMarks).
func FinishHardReset(c *kube.Client, req types.DSCFinishRequest) (*types.OperationResponse, error) {
	refuse := func(msg, code string) (*types.OperationResponse, error) {
		return &types.OperationResponse{Success: false, Message: msg, ErrorCode: code}, nil
	}
	rec, err := record.ReadDSCHardResetRecord(c)
	if err != nil {
		return refuse("Cannot read the recorded hard reset: "+err.Error()+". Nothing was changed.", kube.NonEmpty(kube.ErrorCodeFromK8sErr(err), "internal"))
	}
	if rec == nil {
		return refuse("No hard reset is waiting to be finished. Nothing was changed.", "conflict")
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(rec.Object), &obj); err != nil {
		return refuse("The recorded DataScienceCluster cannot be read: "+err.Error()+". Nothing was changed.", "internal")
	}
	group, version, _ := strings.Cut(rec.APIVersion, "/")
	if group != rhoai.DSCGroup || version == "" || obj["apiVersion"] != rec.APIVersion {
		return refuse(fmt.Sprintf("The recorded DataScienceCluster has apiVersion %q, which is not a DataScienceCluster version. Nothing was changed.", rec.APIVersion), "internal")
	}
	v, err := ReadView(c)
	if err != nil {
		return nil, err
	}
	if v.state == rhoai.DSCStateNoCRD {
		return refuse("The DataScienceCluster API is not installed now. Nothing was changed.", "prerequisites")
	}
	var live *kube.ObjectMeta
	if v.state == rhoai.DSCStatePresent {
		live = &v.meta
	}
	action, refusal, code := finishAction(rec, live)
	if refusal != "" {
		return refuse(refusal, code)
	}
	// The action reviewed, on the DSC reviewed: a token for taking the DSC
	// never creates one, and one for a create never takes a DSC.
	if req.Name != rec.Name || req.Token != PendingHardResetToken(rec, action, v.uid) {
		return refuse("The recorded hard reset changed since you reviewed it, so nothing was changed. Reload the page and review it again.", "conflict")
	}
	if action != FinishCreate {
		// The DSC the reset created: recorded (its UID), or adopted by its
		// create id when the run stopped before it recorded that.
		return finishMarks(c, v, rec, version, obj, action == FinishAdopt)
	}
	// An earlier create of this reset that failed with a timeout or a
	// server error may still be stored until its bound passes: a create
	// now would then fail, or leave that object with a create id the
	// record no longer names.
	if msg := earlierCreateRefusal(rec); msg != "" {
		return refuse(msg, "conflict")
	}
	// The same teardown the reset waits for (dsc_hard_reset_teardown.go).
	var ops []HardResetOperator
	for _, s := range rec.ModuleOperators {
		o, ok := ParseHardResetOperator(s)
		if !ok {
			return refuse(fmt.Sprintf("The recorded hard reset names a module operator the tool cannot read (%q). Nothing was changed.", s), "internal")
		}
		ops = append(ops, o)
	}
	td, err := readTeardown(c, rec.OldUID, ops)
	if err != nil {
		return refuse("Cannot check that the old DataScienceCluster's modules are cleaned up: "+err.Error()+". Nothing was changed.", kube.NonEmpty(kube.ErrorCodeFromK8sErr(err), "prerequisites"))
	}
	if !td.done() {
		return refuse("The old DataScienceCluster's modules are not cleaned up yet: "+td.Stuck()+". Nothing was changed; finish the hard reset once they are.", "prerequisites")
	}
	if msg, code := finishGuards(c, v, rec, version, false); msg != "" {
		return refuse(msg, code)
	}
	uid, msg, code := createPlannedDSC(c, version, obj, rec)
	if msg != "" {
		return refuse("The hard reset is not finished: "+msg, code)
	}
	record.Action(c, "finish-hard-reset-dsc", rec.Name+": the release default of operator "+rec.OperatorVersion+" created (hard reset finished)", true)
	// The marks the reset recorded, as the reset itself puts them back
	// after its create.
	logs, warning := restoreAfterCreate(c, rec, "finish-hard-reset-dsc", dscObjectPath(version, rec.Name), uid, obj)
	slog.Info("dsc hard reset finished", "dsc", rec.Name, "user", kube.GetUser(c))
	message := fmt.Sprintf("Created DataScienceCluster %s: the hard reset is finished. The operator brings the components up; this page shows each as it comes up.", rec.Name)
	if warning != "" {
		message += " " + warning
	}
	return &types.OperationResponse{Success: true, Message: message, Logs: logs}, nil
}

// finishGuards are the checks Finish the hard reset runs before it writes
// anything, whether it creates the recorded DataScienceCluster or puts back
// the marks on the one the reset created (exists): the CRD still stores the
// recorded version, the record names only marks this tool writes, on the
// CRD's toggles, the installed operator is still the one whose release
// default the reset planned, the platform is self-managed, and the operator
// runs. A read that fails refuses. It returns the refusal and its error
// code ("" when every check passes).
func finishGuards(c *kube.Client, v *dscView, rec *types.DSCHardResetRecord, version string, exists bool) (msg, code string) {
	notUsed, notNow := " so the recorded object is not used. Create the DataScienceCluster again with Create DataScienceCluster.", "The DataScienceCluster is not created now: "
	if exists {
		notUsed, notNow = " so this tool's marks are not put back: the fields the reset kept keep their values, and Clean up treats them as set by someone else.", "This tool's marks are not put back now: "
	}
	crd, err := components.ReadDSCCRD(c)
	if err != nil {
		return "Cannot read the DataScienceCluster CRD: " + err.Error() + ". Nothing was changed.", kube.NonEmpty(kube.ErrorCodeFromK8sErr(err), "prerequisites")
	}
	if crd.Storage() != version || crd.Version(version) == nil {
		return fmt.Sprintf("The DataScienceCluster CRD now stores %s, not %s, the version the reset planned,%s Nothing was changed.", kube.NonEmpty(crd.Storage(), "no version"), version, notUsed), "prerequisites"
	}
	// Only the marks this tool writes, on the CRD's toggles (fail closed,
	// before anything is written).
	if why := recordedMarksRefusal(rec.FieldOwners, rec.AnnotationMarks, togglesByKey(crd.Version(version).Spec)); why != "" {
		return "The hard reset is not finished: " + why + ". Nothing was changed.", "validation"
	}
	op, err := components.ReadInstalledOperator(c)
	if err != nil {
		return "Cannot read the installed operator: " + err.Error() + ". Nothing was changed.", kube.NonEmpty(kube.ErrorCodeFromK8sErr(err), "prerequisites")
	}
	if op.Name != rec.OperatorCSV {
		return fmt.Sprintf("The installed operator is %s now, not %s, whose release default the reset planned,%s Nothing was changed.", op.Name, rec.OperatorCSV, notUsed), "prerequisites"
	}
	if msg := managedPlatformRefusal(v.platformName(c)); msg != "" {
		if exists {
			msg += " This tool's marks are not put back. Nothing was changed."
		}
		return msg, "managed_platform"
	}
	if why := OperatorDeploymentsBlocker(c); why != "" {
		return notNow + why + ". Nothing was changed.", "prerequisites"
	}
	return "", ""
}

// DismissHardReset forgets the recorded hard reset, as the user reviewed it
// (req.Token: PendingHardResetToken with FinishDismiss, so a token reviewed
// for another action never dismisses): it clears only the record, and
// nothing on the cluster changes. The fields the reset kept then count as
// set by someone else (no mark of this tool on them), so Clean up and later
// changes leave them alone. Refused while an earlier create of the reset may
// still be stored, as Finish is.
func DismissHardReset(c *kube.Client, req types.DSCFinishRequest) (*types.OperationResponse, error) {
	refuse := func(msg, code string) (*types.OperationResponse, error) {
		return &types.OperationResponse{Success: false, Message: msg, ErrorCode: code}, nil
	}
	const changed = "The recorded hard reset changed since you reviewed it, so nothing was changed. Reload the page and review it again."
	st, err := record.ReadDSCHardResetState(c)
	if err != nil {
		return refuse("Cannot read the recorded hard reset: "+err.Error()+". Nothing was changed.", kube.NonEmpty(kube.ErrorCodeFromK8sErr(err), "internal"))
	}
	rec := st.Record
	if rec == nil {
		return refuse("No hard reset is recorded. Nothing was changed.", "conflict")
	}
	if req.Name != rec.Name || req.Token != dismissToken(rec.Name, st.Raw) {
		return refuse(changed, "conflict")
	}
	if msg := dismissRefusal(rec); msg != "" {
		return refuse(msg, "conflict")
	}
	// Only the value reviewed: a record edited or replaced since is kept.
	if err := record.ForgetDSCHardResetRecordIf(c, st.Raw); err != nil {
		if errors.Is(err, record.ErrDSCHardResetChanged) {
			return refuse(changed, "conflict")
		}
		return refuse("Cannot clear the recorded hard reset ("+kube.FactReadProblem(err)+"). Nothing was changed.", kube.NonEmpty(kube.ErrorCodeFromK8sErr(err), "internal"))
	}
	owners, marks := len(rec.FieldOwners), len(rec.AnnotationMarks)
	slog.Info("dsc hard reset record dismissed", "dsc", rec.Name, "fieldOwners", owners, "annotationMarks", marks, "user", kube.GetUser(c))
	msg := fmt.Sprintf("Dismissed the recorded hard reset of DataScienceCluster %s. Nothing on the cluster changed.", rec.Name)
	if n := owners + marks; n > 0 {
		msg += fmt.Sprintf(" This tool no longer puts back the marks of the %d it recorded that are not back yet; marks already on the DataScienceCluster stay and still apply.", n)
	}
	return &types.OperationResponse{Success: true, Message: msg}, nil
}

// dismissToken binds Dismiss to the record exactly as stored (raw): any
// change to it, of any field, refuses the dismissal.
func dismissToken(name, raw string) string {
	return planToken("dismiss-hard-reset", name, raw)
}

// dismissRefusal is why the record cannot be dismissed now ("" when it
// can): until the create is known to have made the DSC (the phase), one
// that may still be stored needs the record's create id to be told apart.
func dismissRefusal(rec *types.DSCHardResetRecord) string {
	if rec.Phase != "" {
		return ""
	}
	return earlierCreateRefusal(rec)
}

// finishMarks finishes a hard reset whose DataScienceCluster exists (v, the
// one it created) and that stopped while it put back this tool's marks
// (rec.NewUID), or before it recorded that it created it (adopt: the DSC
// carries its create id, createdByReset). Behind finishGuards it records
// an adopted DSC's UID and phase first (a record that cannot be written
// refuses, with nothing written to the DSC), then puts back the recorded
// marks (each is written only where it is missing, so again is the same)
// and clears the record. A record without marks is only cleared.
func finishMarks(c *kube.Client, v *dscView, rec *types.DSCHardResetRecord, version string, obj map[string]any, adopt bool) (*types.OperationResponse, error) {
	if msg, code := finishGuards(c, v, rec, version, true); msg != "" {
		return &types.OperationResponse{Success: false, ErrorCode: code, Message: msg}, nil
	}
	marks := len(rec.FieldOwners) + len(rec.AnnotationMarks)
	if adopt && marks > 0 {
		rec.Phase, rec.NewUID = types.DSCHardResetRestoring, v.uid
		if err := record.SaveDSCHardResetRecord(c, rec); err != nil {
			return &types.OperationResponse{Success: false, ErrorCode: kube.NonEmpty(kube.ErrorCodeFromK8sErr(err), "internal"),
				Message: fmt.Sprintf("Cannot record that DataScienceCluster %s is the one this hard reset created (%s), so this tool's marks are not put back. Nothing was changed.", rec.Name, kube.FactReadProblem(err))}, nil
		}
	}
	if adopt {
		record.Action(c, "finish-hard-reset-dsc", rec.Name+": the DataScienceCluster this hard reset created (uid "+v.uid+") is taken as its own", true)
	}
	logs, warning := restoreAfterCreate(c, rec, "finish-hard-reset-dsc", dscObjectPath(version, rec.Name), v.uid, obj)
	slog.Info("dsc hard reset marks finished", "dsc", rec.Name, "user", kube.GetUser(c))
	message := fmt.Sprintf("Put back this tool's marks on the fields DataScienceCluster %s kept: the hard reset is finished.", rec.Name)
	if marks == 0 {
		message = fmt.Sprintf("DataScienceCluster %s is the one this hard reset created: the hard reset is finished.", rec.Name)
	}
	if warning != "" {
		message = fmt.Sprintf("The hard reset of DataScienceCluster %s is finished. %s", rec.Name, warning)
	}
	return &types.OperationResponse{Success: true, Message: message, Logs: logs}, nil
}
