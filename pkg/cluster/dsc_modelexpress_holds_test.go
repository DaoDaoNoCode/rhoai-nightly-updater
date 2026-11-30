package cluster

import (
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/dsc"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/features"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// ModelExpressServers hold the Kserve module CR as LLMInferenceServices do
// (component_users.go listModelExpressServers: kserve-module
// reconciler.go:195-211, modelexpress.go:13-38). Each caller of the holder
// check is covered here: the plan (dsc_manager.go removalBlocks), the
// re-check right before a write or the delete (holdersAppeared), the hard
// reset's owned module CRs (addOwnedHolderChecks), the repair, Clean up
// (features.RestoreComponents) and dsc.ComponentUsers (Diagnostics'
// leftovers).

const (
	mesGroupPath   = "/apis/modelexpress.opendatahub.io"
	mesListPath    = "/apis/modelexpress.opendatahub.io/v1alpha1/modelexpressservers"
	mesVersionPath = "/apis/modelexpress.opendatahub.io/v1alpha1"
	mesGroupDoc    = `{"kind":"APIGroup","name":"modelexpress.opendatahub.io","versions":[{"groupVersion":"modelexpress.opendatahub.io/v1alpha1","version":"v1alpha1"}],` +
		`"preferredVersion":{"groupVersion":"modelexpress.opendatahub.io/v1alpha1","version":"v1alpha1"}}`
	mesHangText   = "in use by ModelExpressServer team/mx, so its removal would hang; delete those ModelExpressServers first"
	mesStuckText  = "ModelExpressServer team/mx (stuck terminating: its modelexpress.opendatahub.io/auth-delegator finalizer is still set, which the ModelExpress operator removes)"
	mesFinalizer  = "modelexpress.opendatahub.io/auth-delegator"
	mesDeletedAt  = "2026-11-30T10:00:00Z"
	mesNamespace  = "team"
	mesServerName = "mx"
)

// serveMES makes discovery serve the ModelExpressServer API.
func serveMES(f *resourceFake) {
	if f.groups == nil {
		f.groups = map[string]string{}
	}
	f.groups[mesGroupPath] = mesGroupDoc
	if f.listKinds == nil {
		f.listKinds = map[string]string{}
	}
	f.listKinds["modelexpressservers"] = "ModelExpressServerList"
}

// putMES stores ModelExpressServer team/mx (and serves its API): deleting
// sets its deletionTimestamp; finalizer its auth-delegator finalizer.
func putMES(f *resourceFake, deleting, finalizer bool) {
	serveMES(f)
	meta := map[string]any{"name": mesServerName, "namespace": mesNamespace}
	if deleting {
		meta["deletionTimestamp"] = mesDeletedAt
	}
	if finalizer {
		meta["finalizers"] = []any{mesFinalizer}
	}
	f.put(rhoai.NamespacedPath("modelexpress.opendatahub.io/v1alpha1", "modelexpressservers", mesNamespace, mesServerName), map[string]any{
		"metadata": meta, "spec": map[string]any{"metadataBackend": map[string]any{"redis": map[string]any{"url": "redis://user:hunter2@redis:6379"}}}})
}

// putMESMode stores ModelExpressServer team/mx with spec.security.mode
// mode and no finalizer, running.
func putMESMode(f *resourceFake, mode string) {
	serveMES(f)
	f.put(rhoai.NamespacedPath("modelexpress.opendatahub.io/v1alpha1", "modelexpressservers", mesNamespace, mesServerName), map[string]any{
		"metadata": map[string]any{"name": mesServerName, "namespace": mesNamespace},
		"spec":     map[string]any{"security": map[string]any{"mode": mode}}})
}

// The plan (the preview, with the ServiceAccount) blocks every removal of
// kserve while a ModelExpressServer exists: the hard reset and the toggle.
func TestKServeRemovalBlockedByAModelExpressServer(t *testing.T) {
	for _, tc := range []struct{ action, path, to string }{{"hard-reset", "", ""}, {"toggle", "kserve", "Removed"}} {
		f, c := managerWorld(t, nil)
		putMES(f, false, true)
		plan := mustPlan(t, c, tc.action, tc.path, tc.to, false)
		if got := blockOf(plan, "kserve"); !slices.Contains(got, mesHangText) {
			t.Fatalf("%s: kserve blocked for %q (all %+v)", tc.action, got, plan.Blocked)
		}
		// The list is read with the signed-in admin's token; the check
		// decodes only metadata and spec.security.mode (mesItem), so the
		// Redis URL in the spec here goes no further than the read.
		calls := f.callsTo(http.MethodGet, mesListPath)
		if len(calls) == 0 || calls[0].Token != fakeUserToken {
			t.Fatalf("%s: list calls %+v", tc.action, calls)
		}
	}
}

// Models and ModelExpressServers together: the hint names both.
func TestKServeHoldHintNamesModelsAndModelExpressServers(t *testing.T) {
	f, c := managerWorld(t, nil)
	putMES(f, false, true)
	putLLMISvc(f, false)
	plan := mustPlan(t, c, "hard-reset", "", "", true)
	want := []string{"in use by LLMInferenceService recipe-dev/qwen25-05b-instruct, ModelExpressServer team/mx, so its removal would hang; delete those models and ModelExpressServers first"}
	if got := blockOf(plan, "kserve"); !reflect.DeepEqual(got, want) {
		t.Fatalf("kserve blocked for %q", got)
	}
}

// A ModelExpressServer being deleted that keeps the auth-delegator
// finalizer still holds the module (the operator lists it): it blocks and
// is called stuck terminating. One being deleted without it holds nothing.
func TestKServeHoldStuckTerminatingModelExpressServer(t *testing.T) {
	t.Run("stuck", func(t *testing.T) {
		f, c := managerWorld(t, nil)
		putMES(f, true, true)
		plan := mustPlan(t, c, "hard-reset", "", "", true)
		want := []string{"in use by " + mesStuckText + ", so its removal would hang; delete those ModelExpressServers first"}
		if got := blockOf(plan, "kserve"); !reflect.DeepEqual(got, want) {
			t.Fatalf("kserve blocked for %q", got)
		}
		// What only needs the component ignores objects being deleted.
		if users, err := dsc.ComponentUsers(c, "kserve"); err != nil || len(users) != 0 {
			t.Fatalf("users = %v, %v", users, err)
		}
	})
	t.Run("finalizer gone", func(t *testing.T) {
		f, c := managerWorld(t, nil)
		putMES(f, true, false)
		if got := blockOf(mustPlan(t, c, "hard-reset", "", "", true), "kserve"); got != nil {
			t.Fatalf("kserve blocked for %q", got)
		}
	})
}

// dsc.ComponentUsers (Diagnostics' leftovers) names a live one that
// carries the finalizer.
func TestComponentUsersNamesALiveModelExpressServer(t *testing.T) {
	f, c := managerWorld(t, nil)
	putMES(f, false, true)
	users, err := dsc.ComponentUsers(c, "kserve")
	if err != nil || !reflect.DeepEqual(users, []string{"ModelExpressServer team/mx"}) {
		t.Fatalf("users = %v, %v", users, err)
	}
}

// A running ModelExpressServer without the auth-delegator finalizer (its
// security.mode is not enforce, the default) does not hold the module:
// the module only waits for servers carrying it (modelexpress.go:33-37).
func TestModelExpressServerWithoutTheFinalizerDoesNotHoldKServe(t *testing.T) {
	f, c := managerWorld(t, nil)
	putMES(f, false, false)
	if got := blockOf(mustPlan(t, c, "hard-reset", "", "", true), "kserve"); got != nil {
		t.Fatalf("kserve blocked for %q", got)
	}
	if users, err := dsc.ComponentUsers(c, "kserve"); err != nil || len(users) != 0 {
		t.Fatalf("users = %v, %v", users, err)
	}
}

// No ModelExpressServer API (discovery does not serve the group): no
// holder, and no list is made.
func TestKServeNotBlockedWithoutTheModelExpressServerAPI(t *testing.T) {
	f, c := managerWorld(t, nil)
	if got := blockOf(mustPlan(t, c, "hard-reset", "", "", true), "kserve"); got != nil {
		t.Fatalf("kserve blocked for %q", got)
	}
	if n := len(f.callsTo(http.MethodGet, mesListPath)); n != 0 {
		t.Fatalf("listed ModelExpressServers %d times", n)
	}
}

// Any other failure blocks (fail closed): a list answered 403 or 500, a
// discovery that fails, a served group whose list answers 404, and an
// answer without items.
func TestKServeModelExpressServerReadsFailClosed(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(f *resourceFake)
		want string
	}{
		{"list 403", func(f *resourceFake) {
			serveMES(f)
			f.fail = map[string]int{"GET " + mesListPath: http.StatusForbidden}
		}, "list ModelExpressServers (HTTP 403)"},
		{"list 500", func(f *resourceFake) {
			serveMES(f)
			f.fail = map[string]int{"GET " + mesListPath: http.StatusInternalServerError}
		}, "list ModelExpressServers (HTTP 500)"},
		{"discovery 500", func(f *resourceFake) { f.fail = map[string]int{"GET " + mesGroupPath: http.StatusInternalServerError} }, "discovery of modelexpress.opendatahub.io failed"},
		{"404, version discovery unreadable", func(f *resourceFake) { serveMES(f); f.fail = map[string]int{"GET " + mesListPath: http.StatusNotFound} }, "cannot tell whether it is served"},
		{"404, version discovery fails", func(f *resourceFake) {
			serveMES(f)
			f.fail = map[string]int{"GET " + mesListPath: http.StatusNotFound, "GET " + mesVersionPath: http.StatusInternalServerError}
		}, "discovery of /apis/modelexpress.opendatahub.io/v1alpha1 failed"},
		{"404 while discovery advertises it", func(f *resourceFake) {
			serveMES(f)
			f.groups[mesVersionPath] = `{"kind":"APIResourceList","apiVersion":"v1","groupVersion":"modelexpress.opendatahub.io/v1alpha1","resources":[{"name":"modelexpressservers","kind":"ModelExpressServer"}]}`
			f.fail = map[string]int{"GET " + mesListPath: http.StatusNotFound}
		}, "answered 404 although discovery lists modelexpressservers"},
		{"404, version discovery for another group/version", func(f *resourceFake) {
			serveMES(f)
			f.groups[mesVersionPath] = `{"kind":"APIResourceList","apiVersion":"v1","groupVersion":"other.example.io/v1","resources":[]}`
			f.fail = map[string]int{"GET " + mesListPath: http.StatusNotFound}
		}, "is not this version's resource list"},
		{"404, version discovery of another kind", func(f *resourceFake) {
			serveMES(f)
			f.groups[mesVersionPath] = `{"kind":"APIGroup","apiVersion":"v1","groupVersion":"modelexpress.opendatahub.io/v1alpha1","resources":[]}`
			f.fail = map[string]int{"GET " + mesListPath: http.StatusNotFound}
		}, "is not this version's resource list"},
		{"404, version discovery not an object", func(f *resourceFake) {
			serveMES(f)
			f.groups[mesVersionPath] = `["modelexpressservers"]`
			f.fail = map[string]int{"GET " + mesListPath: http.StatusNotFound}
		}, "is not this version's resource list"},
		{"404, version discovery without resources", func(f *resourceFake) {
			serveMES(f)
			f.groups[mesVersionPath] = `{"kind":"APIResourceList","apiVersion":"v1","groupVersion":"modelexpress.opendatahub.io/v1alpha1"}`
			f.fail = map[string]int{"GET " + mesListPath: http.StatusNotFound}
		}, "is not this version's resource list"},
		{"404, version discovery with a nameless resource", func(f *resourceFake) {
			serveMES(f)
			f.groups[mesVersionPath] = `{"kind":"APIResourceList","apiVersion":"v1","groupVersion":"modelexpress.opendatahub.io/v1alpha1","resources":[{"kind":"ModelExpressServer"}]}`
			f.fail = map[string]int{"GET " + mesListPath: http.StatusNotFound}
		}, "has a resource without a name"},
		{"404, version discovery with another apiVersion", func(f *resourceFake) {
			serveMES(f)
			f.groups[mesVersionPath] = `{"kind":"APIResourceList","apiVersion":"v2","groupVersion":"modelexpress.opendatahub.io/v1alpha1","resources":[]}`
			f.fail = map[string]int{"GET " + mesListPath: http.StatusNotFound}
		}, "is not this version's resource list"},
		{"a null item", mesListAnswer(`{"kind":"ModelExpressServerList","apiVersion":"modelexpress.opendatahub.io/v1alpha1","items":[null]}`), "an item has no name or namespace"},
		{"an item without a namespace", mesListAnswer(`{"kind":"ModelExpressServerList","items":[{"metadata":{"name":"mx","finalizers":[]}}]}`), "an item has no name or namespace"},
		{"not a list", mesListAnswer(`{"kind":"ModelExpressServer","items":[]}`), "the answer is not a list"},
		{"no kind", mesListAnswer(`{"items":[]}`), "the answer is not a list"},
		{"no items", func(f *resourceFake) {
			serveMES(f)
			f.intercept = func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
				if r.Method == http.MethodGet && r.URL.Path == mesListPath {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"kind":"PartialObjectMetadataList"}`))
					return true
				}
				return false
			}
		}, "the answer has no items"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := managerWorld(t, nil)
			tc.set(f)
			got := blockOf(mustPlan(t, c, "hard-reset", "", "", true), "kserve")
			if len(got) != 1 || !strings.HasPrefix(got[0], "could not check what still uses kserve: ") || !strings.Contains(got[0], tc.want) {
				t.Fatalf("kserve blocked for %q", got)
			}
		})
	}
}

// The hard reset checks again right before its delete (holdersAppeared):
// a ModelExpressServer made while the Dashboard Dev session ended refuses
// it, and the DSC is not deleted.
func TestHardResetRechecksModelExpressServersRightBeforeTheDelete(t *testing.T) {
	f, c := managerWorld(t, nil)
	serveMES(f)
	t.Cleanup(dsc.SetRevertDashboardDevForTest(func(*kube.Client) (string, error) {
		putMES(f, false, true)
		return "", nil
	}))
	res, _ := runHardReset(t, c, nil)
	if res.Success || res.ErrorCode != "prerequisites" || !strings.Contains(res.Message, mesHangText) {
		t.Fatalf("result = %+v", res)
	}
	for _, d := range f.callsTo(http.MethodDelete, dscV3Path) {
		if !d.dryRun() {
			t.Fatal("deleted the DSC")
		}
	}
}

// Setting kserve to Removed with the reviewed token: a ModelExpressServer
// made at the dry run is caught right before the write.
func TestKServeToggleRechecksModelExpressServersBeforeTheWrite(t *testing.T) {
	f, c := managerWorld(t, nil)
	serveMES(f)
	plan := mustPlan(t, c, "toggle", "kserve", "Removed", false)
	if len(plan.Blocked) != 0 {
		t.Fatalf("blocked = %+v", plan.Blocked)
	}
	added := false
	f.beforeServe = func(method, path string) {
		if method == http.MethodPatch && path == dscV3Path && !added {
			added = true
			putMES(f, false, true)
		}
	}
	res, _ := SetDSCManagementState(c, types.DSCToggleRequest{Name: "default-dsc", Path: "kserve", From: "Managed", To: "Removed", UID: plan.UID, Token: plan.Token})
	if res.Success || res.ErrorCode != "prerequisites" || !strings.Contains(res.Message, mesHangText) {
		t.Fatalf("result = %+v", res)
	}
	assertNoRealDSCPatch(t, f)
}

// The hard reset checks the holders of module CRs the DSC still owns
// (addOwnedHolderChecks): kserve Removed in the spec, its Kserve CR still
// deleting, and a ModelExpressServer holding it.
func TestHardResetChecksModelExpressServersOfModuleCRsTheDSCStillOwns(t *testing.T) {
	f, c := managerWorld(t, func(obj map[string]any) {
		setPath(t, obj, "spec.components.kserve.managementState", "Removed")
	})
	f.groups["/apis/"+rhoai.ComponentAPIGroup] = `{"kind":"APIGroup","name":"components.platform.opendatahub.io","preferredVersion":{"groupVersion":"components.platform.opendatahub.io/v1alpha1","version":"v1alpha1"}}`
	f.groups["/apis/components.platform.opendatahub.io/v1alpha1"] = `{"resources":[{"name":"kserves","kind":"Kserve","verbs":["list","get","patch"]}]}`
	f.put("/apis/components.platform.opendatahub.io/v1alpha1/kserves/default-kserve", map[string]any{"metadata": map[string]any{
		"name": "default-kserve", "deletionTimestamp": "2026-11-27T10:00:00Z", "finalizers": []any{"kserve-module.opendatahub.io/finalizer"},
		"ownerReferences": []any{map[string]any{"apiVersion": "datasciencecluster.opendatahub.io/v2", "kind": "DataScienceCluster", "name": "default-dsc", "uid": liveDSCUID}}}})
	putMES(f, false, true)
	plan := mustPlan(t, c, "hard-reset", "", "", true)
	if got := blockOf(plan, "kserve"); !slices.Contains(got, mesHangText) {
		t.Fatalf("kserve blocked for %q (all %+v)", got, plan.Blocked)
	}
}

// The version-matched repair that would set kserve to Removed refuses
// while a ModelExpressServer exists, before any PATCH.
func TestRepairRefusesRemovingKServeWhileAModelExpressServerExists(t *testing.T) {
	f, c := managerWorld(t, nil)
	releaseDefaultWithKServeRemoved(t, f)
	compat := checkDSCCompatibility(c, f.get(dscV3Path))
	if !slices.Contains(compat.ResetRemovals, "kserve") {
		t.Fatalf("removals = %v", compat.ResetRemovals)
	}
	putMES(f, false, true)
	res, err := RepairDSC(c, "default-dsc", "reset-defaults", "3.6.0", "datasciencecluster.opendatahub.io/v3", nil, compat.ResetRemovals)
	if err != nil || res.Success || res.ErrorCode != "prerequisites" || !strings.Contains(res.Message, mesHangText) {
		t.Fatalf("repair = %+v, %v", res, err)
	}
	assertNoDSCPatch(t, f)
}

// Clean up keeps kserve while a ModelExpressServer is stuck terminating
// (dsc.RemovalUsers), and when the list fails (fail closed).
func TestRestoreComponentsKeepsKServeForModelExpressServers(t *testing.T) {
	setUp := func(t *testing.T) *prereqCluster {
		pc := newPrereqCluster(t)
		if res, _ := runPrereqs(t, pc.c, "models"); !res.Success {
			t.Fatalf("setup: %+v", res)
		}
		return pc
	}
	t.Run("stuck terminating", func(t *testing.T) {
		pc := setUp(t)
		putMES(pc.f, true, true)
		n := len(pc.f.mutations())
		res, err := features.RestoreComponents(pc.c, []string{"kserve"})
		if err != nil || !res.Success || !strings.Contains(res.Message, "Not turned back: kserve (in use: "+mesStuckText+")") {
			t.Fatalf("restore: %+v %v", res, err)
		}
		if len(pc.f.mutations()) != n || componentState(pc.f, "kserve") == "Removed" {
			t.Fatal("kserve turned back while a ModelExpressServer holds it")
		}
	})
	t.Run("list fails", func(t *testing.T) {
		pc := setUp(t)
		serveMES(pc.f)
		pc.f.fail = map[string]int{"GET " + mesListPath: http.StatusInternalServerError}
		res, err := features.RestoreComponents(pc.c, []string{"kserve"})
		if err != nil || componentState(pc.f, "kserve") == "Removed" || !strings.Contains(res.Message, "Cannot tell whether anything still uses kserve") {
			t.Fatalf("restore: %+v %v", res, err)
		}
	})
}

// A served group whose versions' discovery confirms it has no
// modelexpressservers (the collection answers 404): no holder.
func TestKServeNotBlockedWhenDiscoveryConfirmsNoModelExpressServers(t *testing.T) {
	f, c := managerWorld(t, nil)
	serveMES(f)
	f.groups[mesVersionPath] = `{"kind":"APIResourceList","apiVersion":"v1","groupVersion":"modelexpress.opendatahub.io/v1alpha1",` +
		`"resources":[{"name":"modelcacheentries","singularName":"modelcacheentry","namespaced":true,"kind":"ModelCacheEntry","verbs":["get","list","watch","create","update","patch","delete"]}]}`
	f.fail = map[string]int{"GET " + mesListPath: http.StatusNotFound}
	if got := blockOf(mustPlan(t, c, "hard-reset", "", "", true), "kserve"); got != nil {
		t.Fatalf("kserve blocked for %q", got)
	}
}

// ModelExpressServers are read with the signed-in admin's own token only,
// also in the plan (whose client is the ServiceAccount's): a server's spec
// can hold a Redis URL with credentials, and the ServiceAccount is granted
// no read of them.
func TestModelExpressServersAreReadWithTheSignedInUsersToken(t *testing.T) {
	f, c := managerWorld(t, nil)
	putMES(f, false, true)
	mustPlan(t, c, "toggle", "kserve", "Removed", false)
	calls := f.callsTo(http.MethodGet, mesListPath)
	if len(calls) == 0 {
		t.Fatal("ModelExpressServers not listed")
	}
	for _, call := range append(calls, f.callsTo(http.MethodGet, mesGroupPath)...) {
		if call.Token != fakeUserToken {
			t.Fatalf("%s read with token %q", call.Path, call.Token)
		}
	}
}

// With no signed-in user the check cannot tell, and blocks (fail closed).
func TestModelExpressServerCheckWithoutASignedInUserBlocks(t *testing.T) {
	f, c := managerWorld(t, nil)
	serveMES(f)
	c.SetSignedInUser(nil)
	got := blockOf(mustPlan(t, c, "toggle", "kserve", "Removed", false), "kserve")
	if len(got) != 1 || !strings.Contains(got[0], "ModelExpressServers are read with your own sign-in, and this request has none") {
		t.Fatalf("kserve blocked for %q", got)
	}
	if n := len(f.callsTo(http.MethodGet, mesListPath)); n != 0 {
		t.Fatalf("listed ModelExpressServers %d times", n)
	}
}

// Clean up reads what uses kserve again right before its write: a
// ModelExpressServer or a model made after the first check (here, between
// the two lists) keeps kserve on, and nothing is written.
func TestRestoreComponentsRechecksHoldersRightBeforeTheWrite(t *testing.T) {
	for _, tc := range []struct {
		name, list, want string
		put              func(pc *prereqCluster)
	}{
		{"ModelExpressServer", mesListPath, "ModelExpressServer team/mx", func(pc *prereqCluster) { putMES(pc.f, false, true) }},
		{"LLMInferenceService", llmisvcListPath, "LLMInferenceService p/late", func(pc *prereqCluster) {
			pc.f.putJSON("/apis/serving.kserve.io/v1alpha2/namespaces/p/llminferenceservices/late", `{"metadata":{"name":"late","namespace":"p"}}`)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pc := newPrereqCluster(t)
			if res, _ := runPrereqs(t, pc.c, "models"); !res.Success {
				t.Fatalf("setup: %+v", res)
			}
			serveMES(pc.f)
			lists := 0
			pc.f.beforeServe = func(method, path string) {
				if method == http.MethodGet && path == tc.list {
					if lists++; lists == 2 {
						tc.put(pc)
					}
				}
			}
			n := len(pc.f.mutations())
			res, err := features.RestoreComponents(pc.c, []string{"kserve"})
			if err != nil || !res.Success || !strings.Contains(res.Message, "Not turned back: kserve (in use: "+tc.want+")") {
				t.Fatalf("restore: %+v %v", res, err)
			}
			if lists != 2 || len(pc.f.mutations()) != n || componentState(pc.f, "kserve") == "Removed" {
				t.Fatalf("lists %d, kserve %s, writes %d", lists, componentState(pc.f, "kserve"), len(pc.f.mutations())-n)
			}
		})
	}
}

// A 403 to the ServiceAccount's read in the plan says how to fix it: an
// install on an older template (TemplateHint).
func TestKServeHolderReadForbiddenSaysToRedeploy(t *testing.T) {
	f, c := managerWorld(t, nil)
	f.fail = map[string]int{"GET " + llmisvcListPath: http.StatusForbidden}
	got := blockOf(mustPlan(t, c, "hard-reset", "", "", true), "kserve")
	if len(got) != 1 || !strings.HasPrefix(got[0], "could not check what still uses kserve: ") || !strings.Contains(got[0], "deploy/template.yaml") {
		t.Fatalf("kserve blocked for %q", got)
	}
}

// mesListAnswer makes the ModelExpressServer list answer body.
func mesListAnswer(body string) func(f *resourceFake) {
	return func(f *resourceFake) {
		serveMES(f)
		f.intercept = func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
			if r.Method == http.MethodGet && r.URL.Path == mesListPath {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(body))
				return true
			}
			return false
		}
	}
}

// A running server with spec.security.mode enforce holds kserve before its
// operator has added the finalizer (it is about to); one in disabled mode
// (the default) does not.
func TestModelExpressServerPendingEnforceHoldsKServe(t *testing.T) {
	t.Run("enforce", func(t *testing.T) {
		f, c := managerWorld(t, nil)
		putMESMode(f, "enforce")
		if got := blockOf(mustPlan(t, c, "hard-reset", "", "", true), "kserve"); !reflect.DeepEqual(got, []string{mesHangText}) {
			t.Fatalf("kserve blocked for %q", got)
		}
	})
	t.Run("disabled", func(t *testing.T) {
		f, c := managerWorld(t, nil)
		putMESMode(f, "disabled")
		if got := blockOf(mustPlan(t, c, "hard-reset", "", "", true), "kserve"); got != nil {
			t.Fatalf("kserve blocked for %q", got)
		}
	})
	t.Run("enforce, being deleted without the finalizer", func(t *testing.T) {
		f, c := managerWorld(t, nil)
		serveMES(f)
		f.put(rhoai.NamespacedPath("modelexpress.opendatahub.io/v1alpha1", "modelexpressservers", mesNamespace, mesServerName), map[string]any{
			"metadata": map[string]any{"name": mesServerName, "namespace": mesNamespace, "deletionTimestamp": mesDeletedAt},
			"spec":     map[string]any{"security": map[string]any{"mode": "enforce"}}})
		if got := blockOf(mustPlan(t, c, "hard-reset", "", "", true), "kserve"); got != nil {
			t.Fatalf("kserve blocked for %q", got)
		}
	})
}

// A sign-in that ends after the admin gate (401 to the user's token on the
// ModelExpressServer list) makes the check say it could not complete and
// to sign in again, as Diagnostics' leftovers show it, not that "the
// operation stopped".
func TestModelExpressServerCheckSaysToSignInAgainOn401(t *testing.T) {
	f, c := managerWorld(t, nil)
	serveMES(f)
	f.failAs = map[string]int{fakeUserToken + " GET " + mesListPath: http.StatusUnauthorized}
	_, err := dsc.ComponentUsers(c, "kserve")
	if err == nil || !strings.Contains(err.Error(), "could not complete") || !strings.Contains(err.Error(), "log in again") || strings.Contains(err.Error(), "operation stopped") {
		t.Fatalf("err = %v", err)
	}
	if kube.ErrorCodeFromK8sErr(err) != "sign_in_ended" {
		t.Fatalf("code = %q", kube.ErrorCodeFromK8sErr(err))
	}
	got := blockOf(mustPlan(t, c, "toggle", "kserve", "Removed", false), "kserve")
	if len(got) != 1 || !strings.Contains(got[0], "could not complete") || strings.Contains(got[0], "operation stopped") {
		t.Fatalf("kserve blocked for %q", got)
	}
}

// A failed ModelExpressServer read shows its HTTP status only, never the
// API server's message (a 403 names the user): neither in the plan nor in
// the refused change's answer.
func TestModelExpressServerReadErrorShowsNoServerText(t *testing.T) {
	const leak = `User "alice-private-name" cannot list resource; MARKER-7731`
	for _, path := range []string{mesListPath, mesGroupPath} {
		f, c := managerWorld(t, nil)
		serveMES(f)
		key := fakeUserToken + " GET " + path
		f.failAs = map[string]int{key: http.StatusForbidden}
		f.failMessage[key] = leak
		plan := mustPlan(t, c, "toggle", "kserve", "Removed", false)
		got := blockOf(plan, "kserve")
		if len(got) != 1 || !strings.Contains(got[0], "HTTP 403") {
			t.Fatalf("%s: kserve blocked for %q", path, got)
		}
		res, _ := SetDSCManagementState(c, types.DSCToggleRequest{Name: "default-dsc", Path: "kserve", From: "Managed", To: "Removed", UID: plan.UID, Token: plan.Token})
		if res.Success {
			t.Fatalf("%s: result = %+v", path, res)
		}
		for _, text := range append(got, res.Message, strings.Join(res.Logs, "\n")) {
			if strings.Contains(text, "alice-private-name") || strings.Contains(text, "MARKER-7731") {
				t.Fatalf("%s: the server's text is shown: %q", path, text)
			}
		}
	}
}
