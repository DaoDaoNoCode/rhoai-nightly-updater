package cluster

import (
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/components"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/dsc"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/envkit"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/features"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/record"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/serving"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// The live case (recipe-e2e4, 2026-11-27): MaaS and the Kueue component
// were set up by this tool, a hard reset kept them, and Clean up of MaaS
// then refused because the recreated DSC's fields belonged to the
// create's manager alone.

const (
	kueueManager = envkit.DSCComponentManagerPrefix + "kueue"
	maasState    = "spec.components.aigateway.modelsAsAService.managementState"
)

// fieldsOf is a fieldsV1 tree that owns each dotted path.
func fieldsOf(paths ...string) map[string]any {
	root := map[string]any{}
	for _, p := range paths {
		node := root
		for _, k := range strings.Split(p, ".") {
			next, ok := node["f:"+k].(map[string]any)
			if !ok {
				next = map[string]any{}
				node["f:"+k] = next
			}
			node = next
		}
	}
	return root
}

// ownedFieldsWorld is managerWorld with the DSC as this tool's MaaS setup
// and Environment Kueue setup leave it (aigateway, modelsAsAService and
// kueue owned by their managers), mlflowoperator also set by this tool
// (on in the release default too, so not kept), sparkoperator turned on by
// the operator's manager (kept, no tool manager), the MaaS portal turned
// on by the MaaS tab (its annotation mark, "Removed" before), and the MaaS
// record.
func ownedFieldsWorld(t *testing.T) (*resourceFake, *Client) {
	t.Helper()
	f, c := managerWorld(t, func(obj map[string]any) {
		setPath(t, obj, "spec.components.kueue.managementState", "Unmanaged")
		setPath(t, obj, "spec.components.sparkoperator.managementState", "Managed")
		setPath(t, obj, "spec.components.dashboard.maasPortal.managementState", "Managed")
		ensureMap(obj, "metadata")["annotations"] = map[string]any{serving.MaaSPortalAnnotation: "Removed"}
		ensureMap(obj, "metadata")["managedFields"] = []any{
			map[string]any{"manager": serving.MaaSPortalManager, "operation": "Update",
				"fieldsV1": fieldsOf("spec.components.dashboard.maasPortal.managementState", "metadata.annotations."+serving.MaaSPortalAnnotation)},
			map[string]any{"manager": "manager", "operation": "Update", "fieldsV1": fieldsOf("spec.components.sparkoperator.managementState")},
			map[string]any{"manager": serving.MaaSDSCManager, "operation": "Update", "fieldsV1": fieldsOf("spec.components.aigateway.managementState", maasState)},
			map[string]any{"manager": kueueManager, "operation": "Update", "fieldsV1": fieldsOf("spec.components.kueue.managementState")},
			map[string]any{"manager": envkit.DSCComponentManagerPrefix + "mlflowoperator", "operation": "Update", "fieldsV1": fieldsOf("spec.components.mlflowoperator.managementState")},
			map[string]any{"manager": "datasciencecluster", "operation": "Apply", "subresource": "status", "fieldsV1": fieldsOf("status.phase")},
		}
	})
	maasServed(f)
	putMaaSRecord(t, f, serving.MaaSRecord{DSCChanged: true, PreviousModelsAsAService: "Removed", AIGatewayChanged: true, PreviousAIGateway: "Removed",
		DBNamespace: "redhat-ai-gateway-infra", Database: "cnpg"})
	return f, c
}

// leaves returns the dotted paths of the leaves of v under prefix.
func leaves(prefix string, v any) map[string]any {
	out := map[string]any{}
	m, ok := v.(map[string]any)
	if !ok {
		out[prefix] = v
		return out
	}
	for k, child := range m {
		for p, leaf := range leaves(prefix+"."+k, child) {
			out[p] = leaf
		}
	}
	return out
}

// serveDSCApply makes the fake answer a server-side apply of a DSC as the
// API server does for these applies: metadata.uid must be the object's
// (none: 409, "uid mismatch", as the apply would otherwise create it),
// metadata.resourceVersion its current one (409); a field applied with
// another value than the stored one is a conflict (409; never forced: a
// force is refused here); otherwise the manager's Apply entry owns exactly
// the applied fields, besides their other owners, and no applied value
// changes. As the API server does, a field the manager's earlier apply
// owned that this one leaves out is dropped from the entry, and removed
// from the object when no other entry owns it. before, when set, runs
// before each apply is checked (a controller's write in between).
func serveDSCApply(t *testing.T, f *resourceFake, before func(n int, obj map[string]any)) {
	n := 0
	f.intercept = func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		if r.Method != http.MethodPatch || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/apply-patch") || !strings.Contains(r.URL.Path, "/datascienceclusters/") {
			return false
		}
		n++
		if r.URL.Query().Has("force") {
			f.status(w, 400, "the test refuses a forced apply")
			return true
		}
		k, _ := parseFakePath(r.URL.Path)
		obj := f.objects[k]
		var patch map[string]any
		if err := json.Unmarshal(body, &patch); err != nil {
			f.status(w, 400, "bad body")
			return true
		}
		pm := ensureMap(patch, "metadata")
		if obj == nil {
			f.status(w, 409, "uid mismatch: the provided object specified uid, and no existing object was found")
			return true
		}
		if before != nil {
			before(n, obj)
		}
		meta := ensureMap(obj, "metadata")
		switch {
		case pm["uid"] != meta["uid"]:
			f.status(w, 422, "metadata.uid: field is immutable")
			return true
		case pm["resourceVersion"] != meta["resourceVersion"]:
			f.status(w, 409, "the object has been modified")
			return true
		}
		applied := leaves("spec", patch["spec"])
		var owned []string
		for p, v := range applied {
			cur, _ := components.LookupPath(obj, strings.Split(p, "."))
			if !kube.JSONEqual(cur, v) {
				f.status(w, 409, "Apply failed with 1 conflict: conflict with another manager: "+p)
				return true
			}
			owned = append(owned, p)
		}
		next := deepCopyObject(obj)
		nextMeta := ensureMap(next, "metadata")
		entries, _ := nextMeta["managedFields"].([]any)
		manager := r.URL.Query().Get("fieldManager")
		var kept []any
		var before []string
		for _, e := range entries {
			em, _ := e.(map[string]any)
			if em["manager"] == manager && em["operation"] == "Apply" && em["subresource"] == nil {
				fv, _ := em["fieldsV1"].(map[string]any)
				before = fieldLeaves("", fv)
				continue
			}
			kept = append(kept, e)
		}
		for _, p := range before {
			if slices.Contains(owned, p) || ownedByAnother(kept, p) {
				continue
			}
			setPath(t, next, p, nil) // pruned: nobody owns it any more
		}
		nextMeta["managedFields"] = append(kept, map[string]any{"manager": manager, "operation": "Apply", "fieldsV1": fieldsOf(owned...)})
		f.bumpRV(nextMeta)
		f.objects[k] = next
		f.write(w, 200, next)
		return true
	}
}

// runHardResetKeeping is runHardReset with keepEnabled planned and sent.
func runHardResetKeeping(t *testing.T, c *Client, keep bool) (*types.OperationResponse, []UpdateStepEvent) {
	t.Helper()
	plan, err := PlanDSCChange(c, "hard-reset", "", "", false, keep)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Refusal != "" || len(plan.Blocked) > 0 {
		t.Fatalf("plan refused: %q %+v", plan.Refusal, plan.Blocked)
	}
	var steps []UpdateStepEvent
	res, err := HardResetDSC(c, types.DSCPlanRequest{Name: plan.Name, UID: plan.UID, Token: plan.Token, Confirm: plan.Name, KeepEnabled: new(keep)},
		func(e UpdateStepEvent) { steps = append(steps, e) })
	if err != nil {
		t.Fatal(err)
	}
	return res, steps
}

// recordedHardReset returns the hard reset record the reset wrote to the
// operation ConfigMap (it clears it once the DSC is created).
func recordedHardReset(t *testing.T, f *resourceFake) types.DSCHardResetRecord {
	t.Helper()
	f.mu.Lock()
	calls := append([]fakeCall{}, f.calls...)
	f.mu.Unlock()
	for _, call := range calls {
		if !strings.HasSuffix(call.Path, "/"+record.OperationConfigMapName) || call.Method == http.MethodGet {
			continue
		}
		var cm map[string]any
		_ = json.Unmarshal([]byte(call.Body), &cm)
		if raw, _ := ensureMap(cm, "data")[record.DSCHardResetKey].(string); raw != "" {
			var rec types.DSCHardResetRecord
			if err := json.Unmarshal([]byte(raw), &rec); err != nil {
				t.Fatal(err)
			}
			return rec
		}
	}
	t.Fatal("no hard reset record written")
	return types.DSCHardResetRecord{}
}

// activityNames reports whether an activity write carries all of want.
func activityNames(f *resourceFake, want ...string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, call := range f.calls {
		if !strings.HasSuffix(call.Path, "/"+record.ActivityConfigMapName) || call.Method == http.MethodGet {
			continue
		}
		all := true
		for _, w := range want {
			all = all && strings.Contains(call.Body, w)
		}
		if all {
			return true
		}
	}
	return false
}

// fieldLeaves returns the dotted paths a fieldsV1 tree owns (its "f:"
// leaves).
func fieldLeaves(prefix string, node map[string]any) []string {
	var out []string
	for k, child := range node {
		name, ok := strings.CutPrefix(k, "f:")
		if !ok {
			continue
		}
		p := strings.TrimPrefix(prefix+"."+name, ".")
		cm, _ := child.(map[string]any)
		if sub := fieldLeaves(p, cm); len(sub) > 0 {
			out = append(out, sub...)
		} else {
			out = append(out, p)
		}
	}
	return out
}

// ownedByAnother reports whether one of entries owns the dotted path.
func ownedByAnother(entries []any, path string) bool {
	for _, e := range entries {
		em, _ := e.(map[string]any)
		if em["subresource"] != nil {
			continue
		}
		fv, _ := em["fieldsV1"].(map[string]any)
		if slices.Contains(fieldLeaves("", fv), path) {
			return true
		}
	}
	return false
}

// appliesTo returns the server-side applies sent to the DSC.
func appliesTo(f *resourceFake) []fakeCall {
	var out []fakeCall
	for _, c := range f.callsTo(http.MethodPatch, dscV3Path) {
		if strings.HasPrefix(c.ContentType, "application/apply-patch") {
			out = append(out, c)
		}
	}
	return out
}

// ownersOf returns "<manager> <field>" for each recorded owner.
func ownersOf(owners []types.DSCFieldOwner) []string {
	var out []string
	for _, o := range owners {
		out = append(out, o.Manager+" "+strings.Join(o.Path, "."))
	}
	sort.Strings(out)
	return out
}

func dscMeta(t *testing.T, obj map[string]any) kube.ObjectMeta {
	t.Helper()
	raw, _ := json.Marshal(obj["metadata"])
	var m kube.ObjectMeta
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// assertOwnersBack checks that the DSC at dscV3Path has its kept fields
// owned by this tool's managers again, as each ownership check reads them.
func assertOwnersBack(t *testing.T, f *resourceFake) {
	t.Helper()
	created := f.get(dscV3Path)
	meta := dscMeta(t, created)
	if meta.UID == liveDSCUID {
		t.Fatal("the old DSC is still there")
	}
	if !features.DSCComponentOwned(created, "kueue") {
		t.Errorf("kueue is not the Kueue setup's: %+v", meta.ManagedFields)
	}
	for _, p := range []string{maasState, "spec.components.aigateway.managementState"} {
		if !meta.OwnsFieldPath([]string{serving.MaaSDSCManager}, fieldsV1Keys(p)...) {
			t.Errorf("%s is not MaaS's: %+v", p, meta.ManagedFields)
		}
	}
	// Not kept (the release default has it on too): left to the create.
	if features.DSCComponentOwned(created, "mlflowoperator") {
		t.Error("mlflowoperator, not kept, was made the tool's again")
	}
	if s, _ := components.LookupState(comps(created), []string{"aigateway", "modelsAsAService"}); s != "Managed" {
		t.Errorf("modelsAsAService = %s", s)
	}
	if s, _ := components.LookupState(comps(created), []string{"kueue"}); s != "Unmanaged" {
		t.Errorf("kueue = %s", s)
	}
	// The portal's mark: the annotation, with the state before.
	if meta.Annotations[serving.MaaSPortalAnnotation] != "Removed" {
		t.Errorf("portal mark = %v", meta.Annotations)
	}
	if s, _ := components.LookupState(comps(created), []string{"dashboard", "maasPortal"}); s != "Managed" {
		t.Errorf("maasPortal = %s", s)
	}
}

// markPatches returns the merge patches of the DSC that set the portal's
// mark.
func markPatches(f *resourceFake) []fakeCall {
	var out []fakeCall
	for _, c := range f.callsTo(http.MethodPatch, dscV3Path) {
		if strings.HasPrefix(c.ContentType, "application/merge-patch") && strings.Contains(c.Body, serving.MaaSPortalAnnotation) {
			out = append(out, c)
		}
	}
	return out
}

// assertMarkPatch checks the patch that set the portal's mark: only that
// annotation, as the portal's field manager, bound to the new DSC.
func assertMarkPatch(t *testing.T, f *resourceFake) {
	t.Helper()
	p := markPatches(f)
	if len(p) != 1 || p[0].Query.Get("fieldManager") != serving.MaaSPortalManager {
		t.Fatalf("mark patches = %+v", p)
	}
	var body map[string]any
	_ = json.Unmarshal([]byte(p[0].Body), &body)
	meta := ensureMap(body, "metadata")
	if len(body) != 1 || meta["uid"] == nil || meta["uid"] == liveDSCUID || meta["resourceVersion"] == nil ||
		!reflect.DeepEqual(meta["annotations"], map[string]any{serving.MaaSPortalAnnotation: "Removed"}) {
		t.Fatalf("mark patch = %s", p[0].Body)
	}
}

func fieldsV1Keys(dotted string) []string {
	var out []string
	for _, k := range strings.Split(dotted, ".") {
		out = append(out, "f:"+k)
	}
	return out
}

// assertApplies checks every apply: as a guard manager, not forced,
// Strict, bound to the new DSC's uid and resourceVersion, carrying only
// fields of the kept components, never sparkoperator (no tool manager) or
// mlflowoperator (not kept).
func assertApplies(t *testing.T, f *resourceFake) {
	t.Helper()
	applies := appliesTo(f)
	if len(applies) == 0 {
		t.Fatal("no apply")
	}
	managers := map[string]bool{}
	for _, a := range applies {
		managers[a.Query.Get("fieldManager")] = true
		if a.Query.Has("force") || a.Query.Get("fieldValidation") != "Strict" || a.Query.Has("dryRun") {
			t.Errorf("apply query = %v", a.Query)
		}
		var body map[string]any
		_ = json.Unmarshal([]byte(a.Body), &body)
		meta := ensureMap(body, "metadata")
		if meta["uid"] == nil || meta["uid"] == liveDSCUID || meta["resourceVersion"] == nil || meta["name"] != "default-dsc" || body["kind"] != "DataScienceCluster" {
			t.Errorf("apply not bound to the new DSC: %s", a.Body)
		}
		for _, bad := range []string{"sparkoperator", "mlflowoperator", "workbenchNamespace", "dashboard"} {
			if strings.Contains(a.Body, bad) {
				t.Errorf("apply carries %s: %s", bad, a.Body)
			}
		}
	}
	var got []string
	for m := range managers {
		got = append(got, m)
	}
	sort.Strings(got)
	if want := []string{kueueManager, serving.MaaSDSCManager}; !slices.Equal(got, want) {
		t.Errorf("managers = %v, want %v", got, want)
	}
}

// A hard reset that keeps MaaS and Kueue makes their managers owners again,
// after a retry when the operator wrote the DSC between the read and the
// apply; Clean up of MaaS then turns MaaS back and the Kueue component
// counts as the Kueue setup's.
func TestHardResetKeepsTheToolsFieldOwners(t *testing.T) {
	f, c := ownedFieldsWorld(t)
	operatorRemovesDSCAfter(f, 2)
	serveDSCApply(t, f, func(n int, obj map[string]any) {
		if n == 1 { // the operator's status write moves the resourceVersion
			f.bumpRV(ensureMap(obj, "metadata"))
		}
	})
	res, steps := runHardResetKeeping(t, c, true)
	recorded := recordedHardReset(t, f)
	if !res.Success || strings.Contains(res.Message, "lost this tool's mark") {
		t.Fatalf("result = %+v", res)
	}
	want := []string{
		kueueManager + " spec.components.kueue.managementState",
		serving.MaaSDSCManager + " spec.components.aigateway.managementState",
		serving.MaaSDSCManager + " " + maasState,
	}
	if got := ownersOf(recorded.FieldOwners); !slices.Equal(got, want) {
		t.Fatalf("recorded owners = %v, want %v", got, want)
	}
	if m := recorded.AnnotationMarks; len(m) != 1 || m[0].Annotation != serving.MaaSPortalAnnotation || m[0].Value != "Removed" ||
		m[0].Manager != serving.MaaSPortalManager || strings.Join(m[0].Path, ".") != "spec.components.dashboard.maasPortal.managementState" {
		t.Fatalf("recorded marks = %+v", m)
	}
	assertMarkPatch(t, f)
	if len(appliesTo(f)) != 3 { // MaaS twice (the first one conflicted), Kueue once
		t.Fatalf("applies = %+v", appliesTo(f))
	}
	assertApplies(t, f)
	assertOwnersBack(t, f)
	if got := stepNames(steps); !strings.Contains(got, "create:running create:success wait_ready") {
		t.Fatalf("steps = %s", got)
	}
	if !slices.ContainsFunc(res.Logs, func(l string) bool {
		return strings.Contains(l, "marks on the fields it kept are back") && strings.Contains(l, "kueue.managementState ("+kueueManager+")") &&
			strings.Contains(l, "annotation "+serving.MaaSPortalAnnotation+"=Removed ("+serving.MaaSPortalManager+")")
	}) {
		t.Fatalf("logs = %v", res.Logs)
	}

	// Clean up of MaaS passes the ownership check and turns MaaS back.
	f.beforeServe, f.onGet, f.intercept = nil, nil, nil
	f.onMergePatch = recordDSCFieldManagers
	out, _ := runMaaSOp(t, c, types.MaaSRequest{Action: "teardown"})
	if !out.Success || strings.Contains(out.Message, "was set after this tool's setup") {
		t.Fatalf("MaaS Clean up refused: %+v", out)
	}
	after := comps(f.get(dscV3Path))
	if s, _ := components.LookupState(after, []string{"aigateway", "modelsAsAService"}); s != "Removed" {
		t.Fatalf("modelsAsAService = %s after Clean up: %+v", s, out)
	}
	if s, _ := components.LookupState(after, []string{"aigateway"}); s != "Removed" {
		t.Fatalf("aigateway = %s after Clean up (dscAIGatewayOwned): %+v", s, out)
	}
	// The portal is put back as before the reset: off, its mark gone.
	if s, _ := components.LookupState(after, []string{"dashboard", "maasPortal"}); s != "Removed" {
		t.Fatalf("maasPortal = %s after Clean up: %+v", s, out)
	}
	if _, ok := dscMeta(t, f.get(dscV3Path)).Annotations[serving.MaaSPortalAnnotation]; ok {
		t.Fatal("the portal's mark is left after Clean up")
	}
}

// Finish the hard reset after a stop restores the owners the reset
// recorded.
func TestFinishHardResetRestoresTheRecordedFieldOwners(t *testing.T) {
	f, c := ownedFieldsWorld(t)
	res, _ := runHardResetKeeping(t, c, true)
	if res.Success || res.ErrorCode != "timeout" {
		t.Fatalf("result = %+v", res)
	}
	var rec types.DSCHardResetRecord
	if err := json.Unmarshal([]byte(hardResetRecordOf(t, f)), &rec); err != nil || len(rec.FieldOwners) != 3 || len(rec.AnnotationMarks) != 1 {
		t.Fatalf("record = %+v, %v", rec, err)
	}
	if len(appliesTo(f))+len(markPatches(f)) != 0 {
		t.Fatal("applied before the create")
	}
	// The operator removes the old DSC later; the tool restarted meanwhile
	// (Finish reads only the record).
	f.mu.Lock()
	k, _ := parseFakePath(dscV3Path)
	delete(f.objects, k)
	f.mu.Unlock()
	f.put("/apis/dscinitialization.opendatahub.io/v2/dscinitializations/default-dsci", map[string]any{
		"metadata": map[string]any{"name": "default-dsci"}, "status": map[string]any{"release": map[string]any{"name": dsc.SelfManagedPlatform}}})
	serveDSCApply(t, f, nil)
	pending, err := dsc.PendingHardReset(c, nil)
	if err != nil || pending == nil {
		t.Fatalf("pending = %+v, %v", pending, err)
	}
	fin, _ := FinishDSCHardReset(c, types.DSCFinishRequest{Name: pending.Name, Token: pending.Token})
	if !fin.Success || strings.Contains(fin.Message, "lost this tool's mark") {
		t.Fatalf("finish = %+v", fin)
	}
	assertApplies(t, f)
	assertMarkPatch(t, f)
	assertOwnersBack(t, f)
}

// The applies fail: the reset still succeeds (the DSC exists) and says
// which fields lost the tool's mark and what that means, in its message,
// its create step and the activity log. A field set to another value
// right after the create is not applied at all.
func TestHardResetWarnsWhenTheOwnersAreNotRestored(t *testing.T) {
	for _, tc := range []struct {
		name     string
		serve    func(f *resourceFake)
		want     []string
		activity string
		notWant  []string
	}{
		{"refused", func(f *resourceFake) {
			f.intercept = func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
				if r.Method == http.MethodPatch && strings.HasPrefix(r.Header.Get("Content-Type"), "application/apply-patch") {
					f.status(w, http.StatusForbidden, "forbidden")
					return true
				}
				return false
			}
		}, []string{
			"aigateway.modelsAsAService.managementState (the API server refused the apply: forbidden): Clean up of MaaS will then ask you to turn MaaS off yourself",
			"kueue.managementState (the API server refused the apply: forbidden): Clean up will then not turn kueue back",
		}, "kept fields lost this tool's mark: kueue.managementState (" + kueueManager + ")", nil},
		{"changed after the create", func(f *resourceFake) {
			serveDSCApply(t, f, nil)
			prev := f.onGet
			f.onGet = func(k fakeKey, obj map[string]any) {
				prev(k, obj)
				if k.plural == "datascienceclusters" && ensureMap(obj, "metadata")["uid"] != liveDSCUID {
					// Someone set kueue Removed: the stored object, so the
					// apply sees it too.
					setPath(t, f.objects[k], "spec.components.kueue.managementState", "Removed")
					setPath(t, obj, "spec.components.kueue.managementState", "Removed")
				}
			}
		}, []string{"These kept fields were changed after the create, so they are no longer this tool's: kueue.managementState (set to another value after the create)."},
			"changed after the create: kueue.managementState (" + kueueManager + ")", []string{"Clean up will then not turn kueue back"}},
		{"the read that confirms them fails", func(f *resourceFake) {
			serveDSCApply(t, f, nil)
			applies := f.intercept
			marked := false
			f.intercept = func(w http.ResponseWriter, r *http.Request, body []byte) bool {
				if r.URL.Path == dscV3Path && r.Method == http.MethodPatch && strings.Contains(string(body), serving.MaaSPortalAnnotation) {
					marked = true // the last write; the next read confirms
				} else if r.URL.Path == dscV3Path && r.Method == http.MethodGet && marked {
					marked = false
					f.status(w, http.StatusInternalServerError, "etcd timeout")
					return true
				}
				return applies(w, r, body)
			}
		}, []string{"This tool could not confirm its mark on: kueue.managementState (the DataScienceCluster could not be read: ",
			"annotation " + serving.MaaSPortalAnnotation + " (the DataScienceCluster could not be read: "},
			"could not confirm the tool's mark on: ", []string{"lost this tool's mark", "Clean up will then", "Clean up of MaaS will then"}},
		{"the portal's mark refused", func(f *resourceFake) {
			serveDSCApply(t, f, nil)
			applies := f.intercept
			f.intercept = func(w http.ResponseWriter, r *http.Request, body []byte) bool {
				if r.Method == http.MethodPatch && r.URL.Path == dscV3Path && strings.HasPrefix(r.Header.Get("Content-Type"), "application/merge-patch") && strings.Contains(string(body), serving.MaaSPortalAnnotation) {
					f.status(w, http.StatusForbidden, "forbidden")
					return true
				}
				return applies(w, r, body)
			}
		}, []string{"annotation " + serving.MaaSPortalAnnotation + " (the API server refused the patch: forbidden): Clean up of MaaS will then leave the MaaS portal on"},
			"kept fields lost this tool's mark: annotation " + serving.MaaSPortalAnnotation + " (" + serving.MaaSPortalManager + ")", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := ownedFieldsWorld(t)
			operatorRemovesDSCAfter(f, 2)
			tc.serve(f)
			res, steps := runHardResetKeeping(t, c, true)
			if !res.Success || !strings.Contains(res.Message, "The DataScienceCluster exists. ") {
				t.Fatalf("result = %+v", res)
			}
			for _, w := range tc.want {
				if !strings.Contains(res.Message, w) {
					t.Errorf("message lacks %q: %s", w, res.Message)
				}
			}
			var create string
			for _, s := range steps {
				if s.Step == "create" && s.Status == "success" {
					create = s.Message
				}
			}
			if !strings.Contains(create, "The DataScienceCluster exists. ") {
				t.Errorf("create step = %q", create)
			}
			for _, bad := range tc.notWant {
				if strings.Contains(res.Message, bad) {
					t.Errorf("message has %q: %s", bad, res.Message)
				}
			}
			if hardResetRecordOf(t, f) != "" {
				t.Error("the record is left after the restore ended")
			}
			if !activityNames(f, "default-dsc: created; ", tc.activity) {
				t.Error("no activity entry names the fields")
			}
			if tc.name == "changed after the create" {
				for _, a := range appliesTo(f) {
					if strings.Contains(a.Body, "kueue") {
						t.Errorf("applied kueue after it changed: %s", a.Body)
					}
				}
			}
		})
	}
}

// A field the reset keeps that no tool manager owns (sparkoperator, the
// operator's) and a field a tool manager owns that the reset does not keep
// (mlflowoperator, on in the release default too) get no apply; without
// keepEnabled nothing is kept, so nothing is recorded or applied, and the
// portal's mark is dropped.
func TestHardResetReassertsOnlyKeptToolOwnedFields(t *testing.T) {
	for _, keep := range []bool{true, false} {
		f, c := ownedFieldsWorld(t)
		if !keep {
			// MaaS would be taken away: its guard refuses while the record
			// says this tool set it up.
			putMaaSRecord(t, f, serving.MaaSRecord{})
		}
		operatorRemovesDSCAfter(f, 2)
		serveDSCApply(t, f, nil)
		res, _ := runHardResetKeeping(t, c, keep)
		if !res.Success {
			t.Fatalf("keep %v: result = %+v", keep, res)
		}
		for _, a := range appliesTo(f) {
			if strings.Contains(a.Body, "sparkoperator") || strings.Contains(a.Body, "mlflowoperator") {
				t.Fatalf("keep %v: applied %s", keep, a.Body)
			}
		}
		created := f.get(dscV3Path)
		if s, _ := components.LookupState(comps(created), []string{"sparkoperator"}); keep && s != "Managed" {
			t.Fatalf("sparkoperator = %s", s)
		}
		if !keep && len(appliesTo(f))+len(markPatches(f)) != 0 {
			t.Fatalf("applied without keeping: %+v %+v", appliesTo(f), markPatches(f))
		}
		// The portal is the release default's (Removed) without keeping:
		// its mark is dropped, as Clean up must not turn it "back".
		if _, ok := dscMeta(t, created).Annotations[serving.MaaSPortalAnnotation]; ok == !keep {
			t.Fatalf("keep %v: portal mark on the new DSC = %v", keep, ok)
		}
		if keep && len(appliesTo(f)) != 2 {
			t.Fatalf("applies = %+v", appliesTo(f))
		}
	}
}
