package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/dashdev"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/registry"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// The Platform that owns the fixture's operator: not named "default" and at
// a version the code must read from the owner reference, not assume.
const (
	fixturePlatformName       = "fixture-platform"
	fixturePlatformUID        = "platform-uid"
	fixturePlatformAPIVersion = "config.opendatahub.io/v1alpha2"
	fixtureOperatorImage      = "quay.io/rhoai/odh-dashboard-operator-rhel9@sha256:" + "0000000000000000000000000000000000000000000000000000000000000001"
)

// dashboardDevFixture is a stateful Kubernetes API with the behaviour Dashboard
// Dev relies on, as observed live on RHOAI 3.7.0-ea.1:
//   - the Platform owns the operator; opendatahub.io/managed: "false" on it
//     makes the Platform drop its owner reference (unless noDetach);
//   - a change of the operator's env or image restarts it, and it renders
//     each workload's container from its RELATED_IMAGE_* env (unless
//     noRollout);
//   - a change of the Platform's annotations makes it reconcile: when the
//     operator is not opted out, it applies the release image and env and
//     its owner reference again (unless noRestore).
type dashboardDevFixture struct {
	mu        sync.Mutex
	operator  dashdev.Deployment
	workloads map[string]dashdev.Deployment
	// renders maps a workload to the operator env var its container runs.
	renders map[string]string
	// The release the Platform applies.
	releaseEnv   map[string]string
	releaseImage string
	platform     map[string]any
	platforms    []map[string]any // more Platforms in the list
	writes       []string
	failWorkload string
	// workloadConflicts makes the next N workload patches conflict;
	// workloadPatchRVs records the resourceVersion each one was bound to.
	workloadConflicts int
	workloadPatchRVs  []string
	pods              []map[string]any
	podListCalls      int
	// failOperatorPatch makes every dashboard-operator patch fail with this status.
	failOperatorPatch int
	// operatorConflicts makes the next N dashboard-operator patches conflict.
	operatorConflicts int
	// envConflicts makes the next N env patches conflict, calling onEnvConflict.
	envConflicts  int
	onEnvConflict func(*dashdev.Deployment)
	// failEnvPatch makes the next env patches fail with this status.
	failEnvPatch int
	envPatches   []map[string]any
	// failPlatformPatch makes Platform patches fail with this status.
	failPlatformPatch int
	platformPatches   []map[string]any
	noDetach          bool
	noRollout         bool
	noRestore         bool
	// platformModule: RHOAI 3.7, where PlatformModule "dashboard" deploys
	// and owns the operator (toPlatformModule), and the Platform no longer
	// applies it, so a Platform patch restores nothing. A patch of the
	// PlatformModule is recorded and restores, as its reconcile would.
	platformModule        bool
	platformModulePatches []map[string]any
	// platformModuleAdopts: the PlatformModule reconciles the operator as
	// soon as its opt-out is gone, without being asked (it also reconciles
	// on changes of the module's CR and its other watches).
	platformModuleAdopts bool
	// failPlatformModulePatch makes PlatformModule patches fail with this
	// status; platformModuleAnnotations are the PlatformModule's.
	failPlatformModulePatch   int
	platformModuleAnnotations map[string]any
	// detachOnRequest: the PlatformModule drops its owner reference from
	// the opted-out operator only when asked to reconcile (its own
	// annotation changes), not on the operator's change.
	detachOnRequest bool
	// platformModuleUID is the live PlatformModule's UID (default
	// fixturePlatformModuleUID: another one is a recreated PlatformModule);
	// platformModuleDeleting sets its deletionTimestamp.
	platformModuleUID      string
	platformModuleDeleting bool
	// platformModulePatchStatus answers the real PlatformModule patches in
	// order (0: applied); failPlatformModuleDryRun answers dry runs.
	platformModulePatchStatus []int
	failPlatformModuleDryRun  int
	platformModuleDryRuns     int
	// failGet answers a GET of these paths with the status.
	failGet map[string]int
	// releaseScalesToZero: the release the Platform applies has the
	// operator at 0 replicas.
	releaseScalesToZero bool
	dashboardDeleting   bool
	dashboardNotReady   bool
	// removed: the DataScienceCluster removed the dashboard; the operator,
	// its workloads and the Dashboard CR are gone.
	removed bool
	// release is the DataScienceCluster's status.release.version ("" none).
	release string
	// lag: the cluster answers late, as a real one does: the Platform drops
	// its owner reference, and the restore applies, only on later reads of
	// the operator (the owner back before the image and env); the operator's
	// status trails its generation; and it renders one workload per read.
	lag           bool
	pendingDetach int
	// restoreOrder is the order a lagging Platform restores in, one step
	// per read once nothing else is pending: "owner", "env", "image", or
	// "release" (all three); default owner, then release.
	restoreOrder []string
	restoreSteps []string
	// statusAfterRender: the operator renders its workloads before its own
	// status catches up (its new pod works while the old one terminates).
	statusAfterRender    bool
	pendingStatus        int
	pendingRender        []string
	pendingWorkloadReady []string
	operatorGets         int
	onEnvPatch           func(*dashboardDevFixture)
	discovery            map[string]string
	// configMapWrites are the bodies of every ConfigMap write (the
	// activity log among them).
	configMapWrites []string
	reads           []string
	patchPaths      []string
}

func dashboardFixtureDeployment(name, container, image, owner string) dashdev.Deployment {
	var d dashdev.Deployment
	data := fmt.Sprintf(`{"metadata":{"name":%q,"uid":%q,"resourceVersion":"1","generation":1,"ownerReferences":[{"kind":"Dashboard","apiVersion":"components.platform.opendatahub.io/v1alpha1","controller":true,"uid":%q}]},"spec":{"replicas":1,"template":{"spec":{"containers":[{"name":%q,"image":%q}]}}},"status":{"observedGeneration":1,"replicas":1,"updatedReplicas":1,"readyReplicas":1}}`, name, "uid-"+name, owner, container, image)
	json.Unmarshal([]byte(data), &d)
	return d
}

func newDashboardDevFixture(t *testing.T) (*dashboardDevFixture, *Client) {
	t.Helper()
	f := &dashboardDevFixture{workloads: map[string]dashdev.Deployment{}}
	json.Unmarshal([]byte(`{"metadata":{"name":"dashboard-module-manager","namespace":"custom-apps","uid":"operator-uid","resourceVersion":"1","generation":1,"annotations":{},
		"ownerReferences":[{"apiVersion":"`+fixturePlatformAPIVersion+`","kind":"Platform","name":"`+fixturePlatformName+`","uid":"`+fixturePlatformUID+`","controller":true}]},
		"spec":{"replicas":2,"selector":{"matchLabels":{"app":"dashboard-operator"}},"template":{"spec":{"containers":[{"name":"manager","image":"`+fixtureOperatorImage+`","env":[{"name":"RELATED_IMAGE_ODH_DASHBOARD_IMAGE","value":"release-host"},{"name":"RELATED_IMAGE_ODH_MOD_ARCH_NOTEBOOKS_IMAGE","value":"release-notebooks"},{"name":"RELATED_IMAGE_ODH_MOD_ARCH_FUTURE_IMAGE","value":"release-future"},{"name":"RELATED_IMAGE_ODH_KUBE_RBAC_PROXY_IMAGE","value":"release-proxy"}]}]}}},
		"status":{"observedGeneration":1,"replicas":2,"updatedReplicas":2,"readyReplicas":2}}`), &f.operator)
	f.workloads[dashdev.DeploymentName] = dashboardFixtureDeployment(dashdev.DeploymentName, dashdev.ContainerName, "release-host", "dashboard-owner")
	f.workloads["notebooks-ui"] = dashboardFixtureDeployment("notebooks-ui", "notebooks-ui", "release-notebooks", "dashboard-owner")
	// No naming convention is required when the original image matches the env.
	f.workloads["future-workload"] = dashboardFixtureDeployment("future-workload", "custom-name", "release-future", "dashboard-owner")
	f.workloads["unrelated"] = dashboardFixtureDeployment("unrelated", dashdev.ContainerName, "release-host", "different-owner")
	f.workloads["proxy"] = dashboardFixtureDeployment("proxy", "kube-rbac-proxy", "release-proxy", "dashboard-owner")
	f.renders = map[string]string{dashdev.DeploymentName: "RELATED_IMAGE_ODH_DASHBOARD_IMAGE", "notebooks-ui": "RELATED_IMAGE_ODH_MOD_ARCH_NOTEBOOKS_IMAGE", "future-workload": "RELATED_IMAGE_ODH_MOD_ARCH_FUTURE_IMAGE", "proxy": "RELATED_IMAGE_ODH_KUBE_RBAC_PROXY_IMAGE"}
	f.snapshotRelease()
	f.platform = map[string]any{"apiVersion": fixturePlatformAPIVersion, "kind": "Platform", "metadata": map[string]any{"name": fixturePlatformName, "uid": fixturePlatformUID, "annotations": map[string]any{}}}
	isolateClusterCaches(t)
	f.discovery = dashboardModuleDiscoveryRoutes(fixtureAppsNS)
	f.release = "3.6.0"
	f.discovery["/apis/datasciencecluster.opendatahub.io"] = `{"kind":"APIGroup","name":"datasciencecluster.opendatahub.io","versions":[{"groupVersion":"datasciencecluster.opendatahub.io/v2","version":"v2"}],"preferredVersion":{"groupVersion":"datasciencecluster.opendatahub.io/v2","version":"v2"}}`
	f.discovery["/apis/config.opendatahub.io"] = `{"kind":"APIGroup","name":"config.opendatahub.io","versions":[{"groupVersion":"config.opendatahub.io/v1alpha2","version":"v1alpha2"}],"preferredVersion":{"groupVersion":"config.opendatahub.io/v1alpha2","version":"v1alpha2"}}`
	t.Cleanup(dashdev.SetOperatorTimingForTest(time.Minute, time.Second))
	t.Cleanup(dashdev.SetDeploymentsReadyTimingForTest(time.Minute, time.Second))
	srv := newFakePlainServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, newTestClient(testClientOptions{BaseURL: srv.URL, HTTPClient: srv.Client(), Ctx: context.Background()})
}

// snapshotRelease records the operator's current image and env as the
// release the Platform applies (a test that changes them calls it again).
func (f *dashboardDevFixture) snapshotRelease() {
	f.releaseEnv = map[string]string{}
	for _, e := range f.operator.Spec.Template.Spec.Containers[0].Env {
		f.releaseEnv[e.Name] = e.Value
	}
	f.releaseImage = f.operator.Spec.Template.Spec.Containers[0].Image
}

func (f *dashboardDevFixture) env(name string) string {
	for _, e := range f.operator.Spec.Template.Spec.Containers[0].Env {
		if e.Name == name {
			return e.Value
		}
	}
	return ""
}

func (f *dashboardDevFixture) owned() bool {
	uid := f.platform["metadata"].(map[string]any)["uid"]
	if f.platformModule {
		uid = fixturePlatformModuleUID
	}
	return len(f.operator.Metadata.OwnerReferences) == 1 && f.operator.Metadata.OwnerReferences[0].UID == uid
}

// The PlatformModule that deploys the dashboard module's operator on RHOAI
// 3.7 (live: Deployment dashboard-operator owned by PlatformModule
// dashboard, config.opendatahub.io/v1alpha2, controller).
const (
	fixturePlatformModuleUID        = "platformmodule-dashboard-uid"
	fixturePlatformModuleAPIVersion = "config.opendatahub.io/v1alpha2"
)

// toPlatformModule makes the fixture an RHOAI 3.7 cluster
// (toPlatformModuleCluster), and another module's operator in the
// namespace is owned by its PlatformModule too.
func (f *dashboardDevFixture) toPlatformModule() {
	f.toPlatformModuleCluster()
	var sibling dashdev.Deployment
	json.Unmarshal([]byte(`{"metadata":{"name":"workbenches-operator","uid":"uid-workbenches-operator","ownerReferences":[{"apiVersion":"`+fixturePlatformModuleAPIVersion+`","kind":"PlatformModule","name":"workbenches","uid":"platformmodule-workbenches-uid","controller":true}]},"spec":{"replicas":1,"template":{"spec":{"containers":[{"name":"manager","image":"workbenches-operator-image"}]}}},"status":{"replicas":1,"readyReplicas":1}}`), &sibling)
	f.workloads["workbenches-operator"] = sibling
}

// toPlatformModuleCluster makes the fixture an RHOAI 3.7 cluster without
// any other PlatformModule-owned Deployment (only the dashboard module
// Managed, or mid-upgrade): API discovery lists platformmodules next to
// platforms (live, 3.7.0-ea.1), and PlatformModule dashboard owns the
// operator when something owns it.
func (f *dashboardDevFixture) toPlatformModuleCluster() {
	f.platformModule = true
	f.discovery["/apis/config.opendatahub.io/v1alpha2"] = `{"kind":"APIResourceList","groupVersion":"config.opendatahub.io/v1alpha2","resources":[{"name":"platforms","kind":"Platform","namespaced":false},{"name":"platformmodules","kind":"PlatformModule","namespaced":false}]}`
	if len(f.operator.Metadata.OwnerReferences) > 0 {
		raw, _ := json.Marshal(f.owner())
		f.operator.Metadata.OwnerReferences = nil
		json.Unmarshal(raw, &f.operator.Metadata.OwnerReferences)
	}
}

// platformModuleObject is PlatformModule dashboard as the API returns it.
func (f *dashboardDevFixture) platformModuleObject() map[string]any {
	meta := map[string]any{"name": "dashboard", "uid": f.livePlatformModuleUID(), "annotations": f.platformModuleAnnotations}
	if f.platformModuleDeleting {
		meta["deletionTimestamp"] = "2026-12-15T10:00:00Z"
	}
	return map[string]any{"apiVersion": fixturePlatformModuleAPIVersion, "kind": "PlatformModule", "metadata": meta}
}

func (f *dashboardDevFixture) livePlatformModuleUID() string {
	if f.platformModuleUID != "" {
		return f.platformModuleUID
	}
	return fixturePlatformModuleUID
}

// rollout is the operator restarting on its new template: it becomes ready
// and renders every workload from its env.
func (f *dashboardDevFixture) rollout() {
	f.operator.Metadata.Generation++
	if f.noRollout {
		return
	}
	if f.lag {
		f.pendingStatus, f.pendingRender = 2, nil
		if f.statusAfterRender {
			f.pendingRender = f.renderNames()
		}
		return
	}
	f.statusCaughtUp()
	f.render()
}

func (f *dashboardDevFixture) renderNames() []string {
	var names []string
	for name := range f.renders {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func (f *dashboardDevFixture) statusCaughtUp() {
	f.operator.Status.ObservedGeneration = f.operator.Metadata.Generation
	r := *f.operator.Spec.Replicas
	f.operator.Status.Replicas, f.operator.Status.UpdatedReplicas, f.operator.Status.ReadyReplicas = r, r, r
}

// readOperator is one read of the operator: with lag, the next pending step
// of the cluster becomes visible.
func (f *dashboardDevFixture) readOperator() {
	f.operatorGets++
	if !f.lag {
		return
	}
	switch {
	case f.pendingDetach > 0:
		if f.pendingDetach--; f.pendingDetach == 0 && f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] == "false" {
			f.operator.Metadata.OwnerReferences = nil
		}
	case f.pendingStatus > 0 && (!f.statusAfterRender || len(f.pendingRender) == 0):
		if f.pendingStatus--; f.pendingStatus == 0 {
			f.statusCaughtUp()
			if !f.statusAfterRender {
				f.pendingRender = f.renderNames()
			}
		}
	case len(f.pendingRender) > 0:
		name := f.pendingRender[0]
		f.pendingRender = f.pendingRender[1:]
		f.renderOne(name)
	case len(f.pendingWorkloadReady) > 0:
		name := f.pendingWorkloadReady[0]
		f.pendingWorkloadReady = f.pendingWorkloadReady[1:]
		if d, ok := f.workloads[name]; ok {
			d.Status.ObservedGeneration = d.Metadata.Generation
			f.workloads[name] = d
		}
	case len(f.restoreSteps) > 0:
		step := f.restoreSteps[0]
		f.restoreSteps = f.restoreSteps[1:]
		switch step {
		case "owner":
			raw, _ := json.Marshal(f.owner())
			json.Unmarshal(raw, &f.operator.Metadata.OwnerReferences)
		case "env":
			f.applyEnv()
		case "image":
			f.applyImage()
		case "release":
			f.applyRelease()
		}
	}
}

func (f *dashboardDevFixture) render() {
	for name := range f.renders {
		f.renderOne(name)
	}
}

// renderOne is the operator applying one workload from its env; it skips a
// workload with opendatahub.io/managed: "false" (pkg/deploy's opt-out).
func (f *dashboardDevFixture) renderOne(name string) {
	env := f.renders[name]
	d, ok := f.workloads[name]
	if !ok || f.env(env) == "" || d.Spec.Template.Spec.Containers[0].Image == f.env(env) || d.Metadata.Annotations[dashdev.ManagedAnnotation] == "false" {
		return
	}
	d.Spec.Template.Spec.Containers[0].Image = f.env(env)
	d.Metadata.Generation++
	if f.lag {
		// Its new pods are not ready yet.
		f.pendingWorkloadReady = append(f.pendingWorkloadReady, name)
	} else {
		d.Status.ObservedGeneration = d.Metadata.Generation
	}
	f.workloads[name] = d
}

// owner is the live Platform (PlatformModule dashboard on RHOAI 3.7) as the
// operator's controller owner reference.
func (f *dashboardDevFixture) owner() any {
	if f.platformModule {
		return []any{map[string]any{"apiVersion": fixturePlatformModuleAPIVersion, "kind": "PlatformModule", "name": "dashboard", "uid": fixturePlatformModuleUID, "controller": true, "blockOwnerDeletion": true}}
	}
	pm := f.platform["metadata"].(map[string]any)
	return []any{map[string]any{"apiVersion": f.platform["apiVersion"], "kind": "Platform", "name": pm["name"], "uid": pm["uid"], "controller": true}}
}

// restore is the Platform's reconcile of a Deployment it may manage.
func (f *dashboardDevFixture) restore() {
	if f.noRestore || f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] == "false" {
		return
	}
	if f.lag {
		f.restoreSteps = append([]string{}, f.restoreOrder...)
		if len(f.restoreSteps) == 0 {
			f.restoreSteps = []string{"owner", "release"}
		}
		return
	}
	f.applyRelease()
}

// applyRelease is the Platform's apply of the release image and env, with
// its owner reference.
func (f *dashboardDevFixture) applyRelease() {
	raw, _ := json.Marshal(f.owner())
	json.Unmarshal(raw, &f.operator.Metadata.OwnerReferences)
	if f.releaseScalesToZero {
		zero := 0
		f.operator.Spec.Replicas = &zero
	}
	changed := f.setImage()
	if f.setEnv() {
		changed = true
	}
	if changed {
		f.rollout()
	}
}

func (f *dashboardDevFixture) applyEnv() {
	if f.setEnv() {
		f.rollout()
	}
}

func (f *dashboardDevFixture) applyImage() {
	if f.setImage() {
		f.rollout()
	}
}

func (f *dashboardDevFixture) setImage() bool {
	changed := f.operator.Spec.Template.Spec.Containers[0].Image != f.releaseImage
	f.operator.Spec.Template.Spec.Containers[0].Image = f.releaseImage
	return changed
}

func (f *dashboardDevFixture) setEnv() bool {
	changed := false
	for i, e := range f.operator.Spec.Template.Spec.Containers[0].Env {
		if v, ok := f.releaseEnv[e.Name]; ok && v != e.Value {
			f.operator.Spec.Template.Spec.Containers[0].Env[i].Value = v
			changed = true
		}
	}
	return changed
}

func writeStatus(w http.ResponseWriter, code int, reason string) {
	w.WriteHeader(code)
	io.WriteString(w, `{"kind":"Status","status":"Failure","reason":"`+reason+`","message":"injected","code":`+fmt.Sprint(code)+`}`)
}

func (f *dashboardDevFixture) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	name := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	if r.Method == "GET" {
		f.reads = append(f.reads, r.URL.Path)
		if code := f.failGet[r.URL.Path]; code != 0 {
			writeStatus(w, code, http.StatusText(code))
			return
		}
		if body, ok := f.discovery[r.URL.Path]; ok {
			io.WriteString(w, body)
			return
		}
		if f.removed {
			switch name {
			case "dashboards", "deployments":
				io.WriteString(w, `{"items":[]}`)
				return
			case fixtureOperatorName, dashdev.DeploymentName:
				writeStatus(w, http.StatusNotFound, "NotFound")
				return
			}
		}
		if strings.Contains(r.URL.Path, "/platformmodules/") {
			if !f.platformModule || r.URL.Path != "/apis/config.opendatahub.io/v1alpha2/platformmodules/dashboard" {
				writeStatus(w, http.StatusNotFound, "NotFound")
				return
			}
			json.NewEncoder(w).Encode(f.platformModuleObject())
			return
		}
		switch name {
		case fixtureOperatorName:
			f.readOperator()
			json.NewEncoder(w).Encode(f.operator)
		case "datascienceclusters", "default-dsc":
			dsc := map[string]any{"apiVersion": "datasciencecluster.opendatahub.io/v2", "kind": "DataScienceCluster", "metadata": map[string]any{"name": "default-dsc", "uid": "dsc-uid"}}
			if f.release != "" {
				dsc["status"] = map[string]any{"release": map[string]any{"name": "OpenShift AI Self-Managed", "version": f.release}}
			}
			if name == "default-dsc" {
				json.NewEncoder(w).Encode(dsc)
			} else {
				json.NewEncoder(w).Encode(map[string]any{"items": []any{dsc}})
			}
		case "platforms":
			items := []any{f.platform}
			for _, p := range f.platforms {
				items = append(items, p)
			}
			json.NewEncoder(w).Encode(map[string]any{"items": items})
		case "dashboards":
			meta := map[string]any{"name": "default-dashboard"}
			if f.dashboardDeleting {
				meta["deletionTimestamp"] = "2026-10-05T10:00:00Z"
			}
			status := "True"
			if f.dashboardNotReady {
				status = "False"
			}
			json.NewEncoder(w).Encode(map[string]any{"items": []any{map[string]any{"metadata": meta, "status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": status, "reason": "Fixture"}}}}}})
		case "deployments", "":
			items := []any{dashboardModuleOperatorListItem(f.operator)}
			for _, d := range f.workloads {
				items = append(items, d)
			}
			json.NewEncoder(w).Encode(map[string]any{"items": items})
		case "pods":
			f.podListCalls++
			items := f.pods
			if items == nil {
				items = []map[string]any{}
			}
			json.NewEncoder(w).Encode(map[string]any{"items": items})
		default:
			if d, ok := f.workloads[name]; ok {
				json.NewEncoder(w).Encode(d)
			} else {
				writeStatus(w, http.StatusNotFound, "NotFound")
			}
		}
		return
	}
	if r.Method != "PATCH" {
		if strings.Contains(r.URL.Path, "/configmaps") {
			body, _ := io.ReadAll(r.Body)
			f.configMapWrites = append(f.configMapWrites, string(body))
		}
		io.WriteString(w, `{}`)
		return
	}
	var patch map[string]any
	json.NewDecoder(r.Body).Decode(&patch)
	if strings.Contains(r.URL.Path, "/platformmodules/") && r.URL.Query().Get("dryRun") == "All" {
		// A dry run changes nothing: not a write.
		f.platformModuleDryRuns++
		if f.failPlatformModuleDryRun != 0 {
			writeStatus(w, f.failPlatformModuleDryRun, http.StatusText(f.failPlatformModuleDryRun))
			return
		}
		json.NewEncoder(w).Encode(f.platformModuleObject())
		return
	}
	f.writes = append(f.writes, name)
	f.patchPaths = append(f.patchPaths, r.URL.Path)
	metadata, _ := patch["metadata"].(map[string]any)
	switch {
	case strings.Contains(r.URL.Path, "/platforms/"):
		f.platformPatches = append(f.platformPatches, patch)
		if f.failPlatformPatch != 0 {
			writeStatus(w, f.failPlatformPatch, "Forbidden")
			return
		}
		pm := f.platform["metadata"].(map[string]any)
		if name != pm["name"] || !strings.Contains(r.URL.Path, "/"+strings.Split(f.platform["apiVersion"].(string), "/")[1]+"/") {
			writeStatus(w, http.StatusNotFound, "NotFound")
			return
		}
		if metadata["uid"] != nil && metadata["uid"] != pm["uid"] {
			// As the API server answers a merge patch whose uid differs.
			writeStatus(w, http.StatusUnprocessableEntity, "Invalid")
			return
		}
		ann := pm["annotations"].(map[string]any)
		for k, v := range metadata["annotations"].(map[string]any) {
			if v == nil {
				delete(ann, k)
			} else {
				ann[k] = v
			}
		}
		if !f.platformModule {
			f.restore()
		}
		json.NewEncoder(w).Encode(f.platform)
		return
	case strings.Contains(r.URL.Path, "/platformmodules/"):
		f.platformModulePatches = append(f.platformModulePatches, patch)
		if f.failPlatformModulePatch != 0 {
			writeStatus(w, f.failPlatformModulePatch, http.StatusText(f.failPlatformModulePatch))
			return
		}
		if len(f.platformModulePatchStatus) > 0 {
			code := f.platformModulePatchStatus[0]
			f.platformModulePatchStatus = f.platformModulePatchStatus[1:]
			if code != 0 {
				writeStatus(w, code, http.StatusText(code))
				return
			}
		}
		if !f.platformModule || r.URL.Path != "/apis/config.opendatahub.io/v1alpha2/platformmodules/dashboard" {
			writeStatus(w, http.StatusNotFound, "NotFound")
			return
		}
		if metadata["uid"] != nil && metadata["uid"] != f.livePlatformModuleUID() {
			writeStatus(w, http.StatusUnprocessableEntity, "Invalid")
			return
		}
		if f.platformModuleAnnotations == nil {
			f.platformModuleAnnotations = map[string]any{}
		}
		annotations, _ := metadata["annotations"].(map[string]any)
		for k, v := range annotations {
			if v == nil {
				delete(f.platformModuleAnnotations, k)
			} else {
				f.platformModuleAnnotations[k] = v
			}
		}
		// Its reconcile: the deploy action drops its owner reference from
		// an opted-out operator, or applies the release and re-adopts it.
		if f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] == "false" {
			if !f.noDetach {
				f.operator.Metadata.OwnerReferences = nil
			}
		} else {
			f.restore()
		}
		json.NewEncoder(w).Encode(f.platformModuleObject())
		return
	case name == fixtureOperatorName:
		f.patchOperator(w, r, patch, metadata)
		return
	}
	if name == f.failWorkload {
		writeStatus(w, http.StatusForbidden, "Forbidden")
		return
	}
	d, ok := f.workloads[name]
	if !ok {
		writeStatus(w, http.StatusNotFound, "NotFound")
		return
	}
	if _, ok := patch["spec"]; ok {
		panic("Dashboard Dev patched a workload's spec: the operator renders workloads")
	}
	if uid, ok := metadata["uid"].(string); ok && uid != d.Metadata.UID {
		writeStatus(w, http.StatusConflict, "Conflict")
		return
	}
	rv, _ := metadata["resourceVersion"].(string)
	f.workloadPatchRVs = append(f.workloadPatchRVs, rv)
	if f.workloadConflicts > 0 {
		f.workloadConflicts--
		writeStatus(w, http.StatusConflict, "Conflict")
		return
	}
	if annotations, ok := metadata["annotations"].(map[string]any); ok {
		merged := map[string]string{}
		maps.Copy(merged, d.Metadata.Annotations)
		for k, v := range annotations {
			if v == nil {
				delete(merged, k)
			} else {
				merged[k] = v.(string)
			}
		}
		d.Metadata.Annotations = merged
	}
	f.workloads[name] = d
	// The dashboard operator owns its workloads and reconciles one at once
	// when its opt-out goes (odh-dashboard controller_setup.go Owns).
	if _, still := d.Metadata.Annotations[dashdev.ManagedAnnotation]; !still {
		f.renderOne(name)
		d = f.workloads[name]
	}
	json.NewEncoder(w).Encode(d)
}

func (f *dashboardDevFixture) patchOperator(w http.ResponseWriter, r *http.Request, patch, metadata map[string]any) {
	strategic := strings.Contains(r.Header.Get("Content-Type"), "strategic")
	if f.failOperatorPatch != 0 {
		writeStatus(w, f.failOperatorPatch, "Forbidden")
		return
	}
	if strategic && f.failEnvPatch != 0 {
		writeStatus(w, f.failEnvPatch, "Forbidden")
		return
	}
	if f.operatorConflicts > 0 || (strategic && f.envConflicts > 0) {
		if strategic {
			f.envConflicts--
			if f.onEnvConflict != nil {
				f.onEnvConflict(&f.operator)
			}
		} else {
			f.operatorConflicts--
		}
		f.operator.Metadata.ResourceVersion += "-next"
		writeStatus(w, http.StatusConflict, "Conflict")
		return
	}
	if v, ok := metadata["resourceVersion"].(string); ok && v != f.operator.Metadata.ResourceVersion {
		writeStatus(w, http.StatusConflict, "Conflict")
		return
	}
	if v, ok := metadata["uid"].(string); ok && v != f.operator.Metadata.UID {
		writeStatus(w, http.StatusConflict, "Conflict")
		return
	}
	if f.operator.Metadata.Annotations == nil {
		f.operator.Metadata.Annotations = map[string]string{}
	}
	if annotations, ok := metadata["annotations"].(map[string]any); ok {
		for key, value := range annotations {
			if value == nil {
				delete(f.operator.Metadata.Annotations, key)
			} else {
				f.operator.Metadata.Annotations[key] = value.(string)
			}
		}
	}
	changed := false
	if spec, ok := patch["spec"].(map[string]any); ok {
		if replicas, ok := spec["replicas"].(float64); ok {
			n := int(replicas)
			f.operator.Spec.Replicas = &n
			changed = true
		}
		if tmpl, ok := spec["template"].(map[string]any); ok {
			f.envPatches = append(f.envPatches, patch)
			for _, raw := range tmpl["spec"].(map[string]any)["containers"].([]any) {
				ct := raw.(map[string]any)
				for i := range f.operator.Spec.Template.Spec.Containers {
					c := &f.operator.Spec.Template.Spec.Containers[i]
					if c.Name != ct["name"] {
						continue
					}
					if image, ok := ct["image"].(string); ok {
						c.Image = image
					}
					envs, _ := ct["env"].([]any)
					for _, e := range envs {
						entry := e.(map[string]any)
						found := false
						for j := range c.Env {
							if c.Env[j].Name == entry["name"] {
								c.Env[j].Value, found = entry["value"].(string), true
							}
						}
						if !found {
							panic("Dashboard Dev added env var " + entry["name"].(string))
						}
					}
				}
			}
			changed = true
		}
	}
	f.operator.Metadata.ResourceVersion += "+"
	// The Platform's deploy action on an opted-out object: drop its owner reference.
	if f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] == "false" && !f.noDetach && (!f.platformModule || !f.detachOnRequest) && len(f.operator.Metadata.OwnerReferences) > 0 {
		if f.lag {
			if f.pendingDetach == 0 {
				f.pendingDetach = 2
			}
		} else {
			f.operator.Metadata.OwnerReferences = nil
		}
	}
	if changed {
		f.rollout()
	}
	if f.platformModule && f.platformModuleAdopts && f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] != "false" && len(f.operator.Metadata.OwnerReferences) == 0 {
		f.restore()
	}
	if strategic && f.onEnvPatch != nil {
		f.onEnvPatch(f)
	}
	json.NewEncoder(w).Encode(f.operator)
}

// envTargets are the operator's env values that differ from the release.
func (f *dashboardDevFixture) changedEnv() map[string]string {
	out := map[string]string{}
	for _, e := range f.operator.Spec.Template.Spec.Containers[0].Env {
		if e.Value != f.releaseEnv[e.Name] {
			out[e.Name] = e.Value
		}
	}
	return out
}

func mockDashboardRegistry(t *testing.T, statuses map[string]int) {
	t.Helper()
	t.Cleanup(registry.SetHTTPClientForTest(&http.Client{Transport: dscSampleTransport(func(r *http.Request) (*http.Response, error) {
		status := http.StatusOK
		for key, s := range statuses {
			if strings.Contains(r.URL.Path, key) {
				status = s
			}
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Docker-Content-Digest": []string{"sha256:" + strings.Repeat("a", 64)}}, Body: io.NopCloser(strings.NewReader(""))}, nil
	})}))
}

// Deploy opts the operator out, waits for the Platform to drop its owner,
// sets only the existing RELATED_IMAGE_* values (never a workload), and the
// operator rolls the workloads out; Revert removes the opt-out, asks the
// recorded Platform to reconcile, and waits until the release is back.
func TestDashboardMainOptsOutAndRevertRestoresThroughThePlatform(t *testing.T) {
	mockDashboardRegistry(t, nil)
	f, c := newDashboardDevFixture(t)
	result, err := DeployDashboardMain(c)
	if err != nil || !result.Success {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] != "false" || f.owned() {
		t.Fatalf("operator not opted out: %+v", f.operator.Metadata)
	}
	session, _ := dashdev.SessionOf(&f.operator)
	if session == nil {
		t.Fatal("no session")
	}
	raw := f.operator.Metadata.Annotations[dashdev.SessionAnnotation]
	if !strings.Contains(raw, `"owner":{"apiVersion":"`+fixturePlatformAPIVersion+`","kind":"Platform","name":"`+fixturePlatformName+`","uid":"`+fixturePlatformUID+`"}`) || strings.Contains(raw, `"replicas"`) {
		t.Fatalf("session does not record the owner (or records replicas): %s", raw)
	}
	if *f.operator.Spec.Replicas != 2 {
		t.Fatal("the operator was scaled")
	}
	changed := f.changedEnv()
	if len(changed) != 3 || changed["RELATED_IMAGE_ODH_KUBE_RBAC_PROXY_IMAGE"] != "" {
		t.Fatalf("env changes = %v", changed)
	}
	if f.workloads["unrelated"].Spec.Template.Spec.Containers[0].Image != "release-host" || f.workloads["proxy"].Spec.Template.Spec.Containers[0].Image != "release-proxy" {
		t.Fatal("changed uncontrolled or infrastructure images")
	}
	// The default RHOAI flavor deploys the Konflux odh-stable build of main.
	if got := f.workloads["future-workload"].Spec.Template.Spec.Containers[0].Image; !strings.Contains(got, "odh-mod-arch-future:odh-stable@sha256:") {
		t.Fatalf("future module not rolled out: %s", got)
	}
	if f.operator.Spec.Template.Spec.Containers[0].Image != fixtureOperatorImage {
		t.Fatal("the operator image changed without an operator build")
	}
	if !strings.Contains(result.Message, "opted out of Platform management") || strings.Contains(result.Message, "paused") {
		t.Fatalf("message = %q", result.Message)
	}
	var state types.DashboardState
	populateDashboardDevState(c, &state)
	if !state.IsDevMode || state.DevMode != "main" || len(state.DevImages) != 3 || state.Managed || !state.DevImagesMatchTarget || state.DefaultImagesRestored {
		t.Fatalf("state=%+v", state)
	}
	if host := devImage(t, state, dashdev.DeploymentName); host.DefaultImage != "release-host" || host.Running != "main" {
		t.Fatalf("host=%+v", host)
	}
	if len(f.platformPatches) != 0 {
		t.Fatal("deploy patched the Platform")
	}
	fresh := *c
	result, err = RevertDashboardImage(&fresh)
	if err != nil || !result.Success {
		t.Fatalf("revert=%+v err=%v", result, err)
	}
	if !f.owned() || f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] != "" || len(f.changedEnv()) != 0 {
		t.Fatalf("not restored: %+v env=%v", f.operator.Metadata, f.changedEnv())
	}
	if _, ok := f.operator.Metadata.Annotations[dashdev.SessionAnnotation]; ok {
		t.Fatal("session retained after successful revert")
	}
	if got := fixtureImage(f, dashdev.DeploymentName); got != "release-host" {
		t.Fatalf("host = %s after revert", got)
	}
	// One reconcile request with the time, then its removal.
	if len(f.platformPatches) != 2 {
		t.Fatalf("platform patches = %v", f.platformPatches)
	}
	first := f.platformPatches[0]["metadata"].(map[string]any)
	if first["uid"] != fixturePlatformUID || first["annotations"].(map[string]any)[dashdev.ReconcileRequestedAnnotation] == nil {
		t.Fatalf("reconcile request = %v", first)
	}
	if len(f.platformPatches[0]) != 1 {
		t.Fatalf("the Platform patch is not metadata-only: %v", f.platformPatches[0])
	}
	if v, ok := f.platformPatches[1]["metadata"].(map[string]any)["annotations"].(map[string]any)[dashdev.ReconcileRequestedAnnotation]; !ok || v != nil {
		t.Fatalf("request not removed: %v", f.platformPatches[1])
	}
	if _, left := f.platform["metadata"].(map[string]any)["annotations"].(map[string]any)[dashdev.ReconcileRequestedAnnotation]; left {
		t.Fatal("the request annotation stays on the Platform")
	}
	if !slices.Contains(f.patchPaths, "/apis/config.opendatahub.io/v1alpha2/platforms/"+fixturePlatformName) {
		t.Fatalf("platform patch paths = %v", f.patchPaths)
	}
	state = types.DashboardState{}
	populateDashboardDevState(c, &state)
	if !state.Managed || (state.Override != nil && state.Override.Active) || !state.DefaultImagesRestored {
		t.Fatalf("state after revert = %+v", state)
	}
}

// Every dev tag resolves to its own digest in the dev repository: a release
// image's digest under a dev repository's name is not a dev build.
func TestDashboardDevResolvesEachTagToItsOwnDigest(t *testing.T) {
	f, c := newDashboardDevFixture(t)
	releaseDigest := "sha256:" + strings.Repeat("e", 64)
	for i, e := range f.operator.Spec.Template.Spec.Containers[0].Env {
		f.operator.Spec.Template.Spec.Containers[0].Env[i].Value = "quay.io/rhoai/" + strings.ToLower(e.Name) + "@" + releaseDigest
	}
	f.render()
	f.snapshotRelease()
	mockDashboardTags(t, append(allFixtureTags("odh-pr-5"), "odh-dashboard-operator:odh-pr-5")...)
	if result, err := dashdev.DeployBuildOperator(c, "pr", 5, "", dashdev.OperatorBuildMatch); err != nil || !result.Success {
		t.Fatalf("deploy: %+v %v", result, err)
	}
	for env, repo := range map[string]string{"RELATED_IMAGE_ODH_DASHBOARD_IMAGE": "odh-dashboard", "RELATED_IMAGE_ODH_MOD_ARCH_NOTEBOOKS_IMAGE": "odh-mod-arch-notebooks", "RELATED_IMAGE_ODH_MOD_ARCH_FUTURE_IMAGE": "odh-mod-arch-future"} {
		if got, want := f.env(env), "quay.io/opendatahub/"+repo+":odh-pr-5@"+fixtureDigest(repo+":odh-pr-5"); got != want {
			t.Errorf("%s = %s, want %s", env, got, want)
		}
	}
	if got, want := f.operator.Spec.Template.Spec.Containers[0].Image, "quay.io/opendatahub/odh-dashboard-operator:odh-pr-5@"+fixtureDigest("odh-dashboard-operator:odh-pr-5"); got != want {
		t.Fatalf("operator image = %s, want %s", got, want)
	}
	for _, e := range f.operator.Spec.Template.Spec.Containers[0].Env {
		if strings.Contains(e.Value, "opendatahub") && strings.Contains(e.Value, releaseDigest) {
			t.Fatalf("%s kept the release digest: %s", e.Name, e.Value)
		}
	}
}

// The operator of the selected build runs with the dashboard; switching back
// to the installed operator within the session restores its image; Revert
// brings the release operator back through the Platform.
func TestDashboardDevOperatorBuild(t *testing.T) {
	f, c := newDashboardDevFixture(t)
	mockDashboardTags(t, append(append(allFixtureTags("odh-pr-5"), "odh-dashboard-operator:odh-pr-5"), append(allFixtureTags("odh-stable"), "odh-dashboard-operator:odh-stable")...)...)
	result, err := dashdev.DeployBuildOperator(c, "pr", 5, "", dashdev.OperatorBuildMatch)
	if err != nil || !result.Success || !strings.Contains(result.Message, "CRDs and RBAC") {
		t.Fatalf("deploy: %+v %v", result, err)
	}
	override, _ := DashboardOverrideSummary(c)
	if override.OperatorBuild != dashdev.OperatorBuildMatch || !strings.Contains(override.OperatorImage, "odh-dashboard-operator:odh-pr-5@") || override.Platform != fixturePlatformName {
		t.Fatalf("override = %+v", override)
	}
	// Components count dashboard containers, as the deploy message does.
	if len(override.Components) != 3 || slices.ContainsFunc(override.Components, func(c types.DashboardOverrideComponent) bool { return c.Deployment == fixtureOperatorName }) {
		t.Fatalf("components = %+v", override.Components)
	}
	// Latest main pins the operator under its commit tag, like the dashboard.
	mustDeployOperator(t, c, "main", 0, dashdev.OperatorBuildMatch)
	if got, want := f.operator.Spec.Template.Spec.Containers[0].Image, "quay.io/opendatahub/odh-dashboard-operator:"+fixtureCommitTag("odh-dashboard-operator:odh-stable")+"@"+fixtureDigest("odh-dashboard-operator:odh-stable"); got != want {
		t.Fatalf("operator image = %s, want %s", got, want)
	}
	mustDeployOperator(t, c, "main", 0, dashdev.OperatorBuildInstalled)
	if got := f.operator.Spec.Template.Spec.Containers[0].Image; got != fixtureOperatorImage {
		t.Fatalf("operator image = %s after switching to the installed operator", got)
	}
	mustDeployOperator(t, c, "pr", 5, dashdev.OperatorBuildMatch)
	result, err = RevertDashboardImage(c)
	if err != nil || !result.Success || f.operator.Spec.Template.Spec.Containers[0].Image != fixtureOperatorImage || !strings.Contains(result.Message, "dashboard-namespaced-rbac-state") {
		t.Fatalf("revert: %+v %v image=%s", result, err, f.operator.Spec.Template.Spec.Containers[0].Image)
	}
	t.Run("missing-build-changes-nothing", func(t *testing.T) {
		f, c := newDashboardDevFixture(t)
		mockDashboardTags(t, allFixtureTags("odh-pr-6")...)
		result, err := dashdev.DeployBuildOperator(c, "pr", 6, "", dashdev.OperatorBuildMatch)
		if err != nil || result.Success || result.ErrorCode != "validation" || len(f.writes) != 0 {
			t.Fatalf("result=%+v err=%v writes=%v", result, err, f.writes)
		}
	})
	t.Run("invalid-choice", func(t *testing.T) {
		f, c := newDashboardDevFixture(t)
		result, err := dashdev.DeployBuildOperator(c, "pr", 6, "", "latest")
		if err != nil || result.Success || result.ErrorCode != "validation" || len(f.writes) != 0 {
			t.Fatalf("result=%+v err=%v", result, err)
		}
	})
}

func mustDeployOperator(t *testing.T, c *Client, mode string, pr int, operatorBuild string) {
	t.Helper()
	if result, err := dashdev.DeployBuildOperator(c, mode, pr, "", operatorBuild); err != nil || !result.Success {
		t.Fatalf("deploy %s %d %s: %+v %v", mode, pr, operatorBuild, result, err)
	}
}

// The env patch only changes values of entries the operator already has.
func TestDashboardDeployOnlyChangesExistingEnv(t *testing.T) {
	mockDashboardRegistry(t, nil)
	f, c := newDashboardDevFixture(t)
	mustDeploy(t, c, "pr", 3, "")
	if len(f.envPatches) != 1 {
		t.Fatalf("env patches = %v", f.envPatches)
	}
	raw, _ := json.Marshal(f.envPatches[0])
	for _, unwanted := range []string{"RELATED_IMAGE_ODH_KUBE_RBAC_PROXY_IMAGE", "RELATED_IMAGE_ODH_DASHBOARD_OPERATOR_IMAGE", `"image"`, "replicas"} {
		if strings.Contains(string(raw), unwanted) {
			t.Fatalf("env patch has %s: %s", unwanted, raw)
		}
	}
}

func TestDashboardOperatorEnvPatchRetriesConflicts(t *testing.T) {
	mockDashboardRegistry(t, nil)
	f, c := newDashboardDevFixture(t)
	f.envConflicts = 2
	if result, err := DeployDashboardMain(c); err != nil || !result.Success {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if len(f.envPatches) != 1 || len(f.changedEnv()) != 3 {
		t.Fatalf("env patches=%d changed=%v", len(f.envPatches), f.changedEnv())
	}
}

func TestDashboardOperatorEnvPatchRejectsConcurrentChanges(t *testing.T) {
	for _, change := range []string{"env-value", "env-gone", "uid", "owner-back", "opt-out-removed"} {
		t.Run(change, func(t *testing.T) {
			mockDashboardRegistry(t, nil)
			f, c := newDashboardDevFixture(t)
			f.envConflicts = 1
			f.onEnvConflict = func(d *dashdev.Deployment) {
				switch change {
				case "env-value":
					d.Spec.Template.Spec.Containers[0].Env[1].Value = "someone-elses-build"
				case "env-gone":
					d.Spec.Template.Spec.Containers[0].Env = d.Spec.Template.Spec.Containers[0].Env[:1]
				case "uid":
					d.Metadata.UID = "replacement"
				case "owner-back":
					raw, _ := json.Marshal(f.owner())
					json.Unmarshal(raw, &d.Metadata.OwnerReferences)
				case "opt-out-removed":
					delete(d.Metadata.Annotations, dashdev.ManagedAnnotation)
				}
			}
			result, err := DeployDashboardMain(c)
			if err != nil || result.Success || len(f.envPatches) != 0 {
				t.Fatalf("overwrote a concurrent change: result=%+v err=%v patches=%v", result, err, f.envPatches)
			}
		})
	}
}

func TestDashboardOperatorEnvPatchRetriesAreBounded(t *testing.T) {
	mockDashboardRegistry(t, nil)
	f, c := newDashboardDevFixture(t)
	f.envConflicts = 10
	result, err := DeployDashboardMain(c)
	if err != nil || result.Success || result.ErrorCode != "partial_failure" || f.envConflicts != 5 {
		t.Fatalf("result=%+v err=%v conflicts left=%d", result, err, f.envConflicts)
	}
}

func TestDashboardPartialStateDoesNotClaimMainIsApplied(t *testing.T) {
	mockDashboardRegistry(t, nil)
	f, c := newDashboardDevFixture(t)
	f.failEnvPatch = http.StatusForbidden
	result, err := DeployDashboardMain(c)
	if err != nil || result.Success || result.ErrorCode != "partial_failure" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	var state types.DashboardState
	populateDashboardDevState(c, &state)
	if state.DevImagesMatchTarget || !state.IsDevMode {
		t.Fatalf("state=%+v", state)
	}
	for _, image := range state.DevImages {
		if image.MatchesTarget || image.TargetImage == "" {
			t.Fatalf("unchanged container marked applied: %+v", image)
		}
	}
	if _, err := dashdev.WaitDeploymentsReady(c); err == nil || !strings.Contains(err.Error(), "did not finish") {
		t.Fatalf("wait = %v", err)
	}
}

func TestDashboardPRSkipsUnbuiltComponents(t *testing.T) {
	mockDashboardRegistry(t, map[string]int{"odh-mod-arch-notebooks": 404, "odh-mod-arch-future": 404})
	f, c := newDashboardDevFixture(t)
	result, err := DeployPRImage(c, 123)
	if err != nil || !result.Success {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if f.workloads["notebooks-ui"].Spec.Template.Spec.Containers[0].Image != "release-notebooks" {
		t.Fatal("unbuilt component changed")
	}
	if !strings.Contains(f.workloads[dashdev.DeploymentName].Spec.Template.Spec.Containers[0].Image, ":odh-pr-123@") {
		t.Fatal("host PR not rolled out")
	}
	var state types.DashboardState
	populateDashboardDevState(c, &state)
	if !state.DevImagesMatchTarget {
		t.Fatalf("unbuilt PR components incorrectly marked incomplete: %+v", state)
	}
}

func TestDashboardTargetStatusDetectsMissingOrReplacedWorkloads(t *testing.T) {
	for _, removed := range []bool{false, true} {
		t.Run(fmt.Sprintf("removed=%v", removed), func(t *testing.T) {
			mockDashboardRegistry(t, nil)
			f, c := newDashboardDevFixture(t)
			result, err := DeployDashboardMain(c)
			if err != nil || !result.Success {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if removed {
				delete(f.workloads, "notebooks-ui")
			} else {
				d := f.workloads["notebooks-ui"]
				d.Metadata.UID = "replacement-uid"
				f.workloads["notebooks-ui"] = d
			}
			var state types.DashboardState
			populateDashboardDevState(c, &state)
			if state.DevImagesMatchTarget {
				t.Fatalf("missing or replaced target incorrectly marked applied: %+v", state)
			}
		})
	}
}

func TestDashboardLegacyTargetStatusPreservesPRReadiness(t *testing.T) {
	state := types.DashboardState{IsCustomPR: true, PodReady: true}
	dashdev.PopulateStateWithOperator(nil, &state, dashdev.Target{Legacy: "no Dashboard kind is served"}, nil, nil)
	if !state.AllDevImagesReady || !state.DevImagesMatchTarget || !state.IsDevMode {
		t.Fatalf("legacy PR readiness lost: %+v", state)
	}
}

func TestDashboardPreflightFailuresChangeNothing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		mode   string
	}{{"missing-main", 404, "main"}, {"registry-error", 503, "pr"}, {"unauthorized", 401, "pr"}} {
		t.Run(tc.name, func(t *testing.T) {
			mockDashboardRegistry(t, map[string]int{"odh-mod-arch-notebooks": tc.status})
			f, c := newDashboardDevFixture(t)
			result, err := dashdev.DeployBuild(c, tc.mode, 123, "")
			if err != nil || result.Success || len(f.writes) > 0 {
				t.Fatalf("result=%+v err=%v writes=%v", result, err, f.writes)
			}
		})
	}
}

// When the Platform never drops its owner reference, no value is changed:
// it would roll them back. The opt-out stays, and Revert removes it.
func TestDashboardPlatformNotDetachingStopsBeforeTheImages(t *testing.T) {
	mockDashboardRegistry(t, nil)
	f, c := newDashboardDevFixture(t)
	f.noDetach = true
	result, err := DeployDashboardMain(c)
	if err != nil || result.Success || len(f.envPatches) != 0 || f.operator.Metadata.Annotations[dashdev.SessionAnnotation] == "" || !strings.Contains(result.Message, "owner reference") {
		t.Fatalf("result=%+v err=%v env patches=%v", result, err, f.envPatches)
	}
	result, err = RevertDashboardImage(c)
	if err != nil || !result.Success || f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] != "" || f.operator.Metadata.Annotations[dashdev.SessionAnnotation] != "" {
		t.Fatalf("revert=%+v err=%v", result, err)
	}
}

// A failed env patch leaves the session; deploying again finishes it. A
// failed Platform patch stops Revert with the manual command and never
// writes the release values itself.
func TestDashboardPartialFailureAndRetry(t *testing.T) {
	mockDashboardRegistry(t, nil)
	f, c := newDashboardDevFixture(t)
	f.failEnvPatch = http.StatusForbidden
	result, err := DeployDashboardMain(c)
	if err != nil || result.Success || result.ErrorCode != "partial_failure" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	f.failEnvPatch = 0
	if result, err = DeployPRImage(c, 123); err != nil || !result.Success {
		t.Fatalf("retry=%+v err=%v", result, err)
	}
	f.failPlatformPatch = http.StatusForbidden
	envPatches := len(f.envPatches)
	result, err = RevertDashboardImage(c)
	if err != nil || result.Success || f.operator.Metadata.Annotations[dashdev.SessionAnnotation] == "" {
		t.Fatalf("failed trigger=%+v err=%v", result, err)
	}
	for _, want := range []string{"oc annotate platforms.config.opendatahub.io " + fixturePlatformName + " " + dashdev.ReconcileRequestedAnnotation + "=", "--overwrite", dashdev.ReconcileRequestedAnnotation + "-"} {
		if !strings.Contains(result.Message, want) {
			t.Fatalf("message %q lacks %q", result.Message, want)
		}
	}
	if len(f.envPatches) != envPatches || len(f.changedEnv()) == 0 {
		t.Fatal("revert wrote the values itself")
	}
	f.failPlatformPatch = 0
	if result, err = RevertDashboardImage(c); err != nil || !result.Success || len(f.changedEnv()) != 0 || !f.owned() {
		t.Fatalf("recovery=%+v err=%v", result, err)
	}
}

func TestDashboardRefusesUnknownOwnershipAndOverridesOutsideTheTool(t *testing.T) {
	for _, tc := range []string{"legacy-pause", "opted-out-outside", "no-owner", "dsc-owner", "unowned-host", "invalid-session", "platform-deleting", "platform-gone", "dashboard-deleting"} {
		t.Run(tc, func(t *testing.T) {
			mockDashboardRegistry(t, nil)
			f, c := newDashboardDevFixture(t)
			switch tc {
			case "legacy-pause":
				zero := 0
				f.operator.Spec.Replicas = &zero
			case "opted-out-outside":
				f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] = "false"
			case "no-owner":
				f.operator.Metadata.OwnerReferences = nil
				f.operator.Metadata.Annotations[dashdev.ManagedAnnotation] = "false"
			case "dsc-owner":
				f.operator.Metadata.OwnerReferences[0].APIVersion = "datasciencecluster.opendatahub.io/v2"
				f.operator.Metadata.OwnerReferences[0].Kind = "DataScienceCluster"
			case "unowned-host":
				d := f.workloads[dashdev.DeploymentName]
				d.Metadata.OwnerReferences = nil
				f.workloads[dashdev.DeploymentName] = d
			case "invalid-session":
				f.operator.Metadata.Annotations[dashdev.SessionAnnotation] = `{"operatorUID":"old-operator","replicas":1}`
			case "platform-deleting":
				f.platform["metadata"].(map[string]any)["deletionTimestamp"] = "2026-11-26T10:00:00Z"
			case "platform-gone":
				f.platform["metadata"].(map[string]any)["uid"] = "another-platform"
			case "dashboard-deleting":
				f.dashboardDeleting = true
			}
			result, err := DeployDashboardMain(c)
			if err != nil || result.Success || result.ErrorCode != "prerequisites" || len(f.writes) > 0 {
				t.Fatalf("result=%+v err=%v writes=%v", result, err, f.writes)
			}
		})
	}
}

// A not-Ready Dashboard CR after the rollout is reported, with Revert.
func TestDashboardDeployReportsANotReadyDashboard(t *testing.T) {
	mockDashboardRegistry(t, nil)
	f, c := newDashboardDevFixture(t)
	f.dashboardNotReady = true
	result, err := DeployDashboardMain(c)
	if err != nil || result.Success || result.ErrorCode != "not_ready" || !strings.Contains(result.Message, "Ready=False") || !strings.Contains(result.Message, "Revert to default") {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

// A rollout that never happens ends at the bound with what is missing, and
// a caller that cancels stops the wait.
func TestDashboardDeployWaitsByObservation(t *testing.T) {
	mockDashboardRegistry(t, nil)
	f, c := newDashboardDevFixture(t)
	f.noRollout = true
	start := kube.Clock().Now()
	result, err := DeployDashboardMain(c)
	if err != nil || result.Success || result.ErrorCode != "not_ready" || !strings.Contains(result.Message, fixtureOperatorName) {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if elapsed := kube.Clock().Since(start); elapsed < time.Minute {
		t.Fatalf("gave up after %v, before the bound", elapsed)
	}
}
