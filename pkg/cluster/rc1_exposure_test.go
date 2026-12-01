package cluster

import (
	"net/http"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/features"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/storage"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// testSnapshotForbidden is the ServiceAccount's refusal of this tool's
// records: it names the ServiceAccount, its namespace and the ConfigMap.
const testSnapshotForbidden = `SENTINEL configmaps "rhoai-nightly-updater-snapshot" is forbidden: User "system:serviceaccount:rhoai-nightly-updater:rhoai-nightly-updater" cannot get`

// runPlaygroundAs runs req with the user's token, this tool's records
// written with the ServiceAccount's client (e.c); a project user's when
// projectUser. It returns the result and every step's words.
func runPlaygroundAs(t *testing.T, e *playgroundEnv, req types.PlaygroundRequest, projectUser bool) (*types.OperationResponse, string) {
	t.Helper()
	c := e.userPlaygroundClient("user-token")
	c.SetBookkeeping(e.c)
	if projectUser {
		c.SetProjectUser("uid-proj")
	}
	words := []string{}
	res, err := RunPlayground(c, req, func(s UpdateStepEvent) { words = append(words, s.Message) })
	if err != nil {
		t.Fatal(err)
	}
	return res, strings.Join(append(words, res.Message), "\n")
}

// A playground Set up whose check cannot read this tool's records (the
// ServiceAccount's read), on a project that has a playground: a project
// user gets the read's status only; a cluster-admin the full text.
func TestPlayground_AProjectUserIsNotToldTheRecordReadError(t *testing.T) {
	for _, projectUser := range []bool{true, false} {
		e := newPlaygroundEnv(t)
		e.g.servers["proj"] = &features.GenAIServer{Name: "lsd-genai-playground", Phase: "Ready"}
		e.k8s.fail["GET "+testRecordPath] = http.StatusForbidden
		e.k8s.failMessage["GET "+testRecordPath] = testSnapshotForbidden
		res, words := runPlaygroundAs(t, e, setup(), projectUser)
		if res.Success || !strings.Contains(words, "Cannot tell whether the playground in proj is this tool's") {
			t.Fatalf("project user %v: %+v\n%s", projectUser, res, words)
		}
		if hidden := !strings.Contains(words, "system:serviceaccount"); hidden != projectUser {
			t.Errorf("project user %v: the ServiceAccount's words hidden %v:\n%s", projectUser, hidden, words)
		}
		if projectUser && (strings.Contains(words, "rhoai-nightly-updater-snapshot") || !strings.Contains(words, "HTTP 403")) {
			t.Errorf("a project user's words:\n%s", words)
		}
	}
}

// A playground Set up whose record of the request cannot be written: the
// hint to re-apply the template (make upgrade) is for a cluster-admin; a
// project user is not given it, nor the ServiceAccount's words.
func TestPlayground_TheTemplateHintIsForClusterAdmins(t *testing.T) {
	for _, projectUser := range []bool{true, false} {
		e := newPlaygroundEnv(t)
		for _, k := range []string{"PATCH " + testRecordPath, "PUT " + testRecordPath, "POST " + strings.TrimSuffix(testRecordPath, "/rhoai-nightly-updater-snapshot")} {
			e.k8s.fail[k] = http.StatusForbidden
			e.k8s.failMessage[k] = testSnapshotForbidden
		}
		res, words := runPlaygroundAs(t, e, setup(), projectUser)
		if res.Success || !strings.Contains(words, "Cannot record the request") {
			t.Fatalf("project user %v: %+v\n%s", projectUser, res, words)
		}
		if hinted := strings.Contains(words, "make upgrade"); hinted == projectUser {
			t.Errorf("project user %v: hinted %v:\n%s", projectUser, hinted, words)
		}
		if projectUser && strings.Contains(words, "system:serviceaccount") {
			t.Errorf("a project user's words:\n%s", words)
		}
	}
}

// A component that is off stops a project user's playground Set up in
// fixed words: not the DataScienceCluster's name (an SA read).
func TestPlayground_AComponentOffNamesNoDSCToAProjectUser(t *testing.T) {
	for _, projectUser := range []bool{true, false} {
		e := newPlaygroundEnv(t)
		e.k8s.putJSON("/apis/datasciencecluster.opendatahub.io/v2/datascienceclusters/default-dsc", `{"metadata":{"name":"default-dsc"},"spec":{"components":{"ogx":{"managementState":"Removed"}}}}`)
		res, words := runPlaygroundAs(t, e, setup(), projectUser)
		if res.Success || res.ErrorCode != "component_off" {
			t.Fatalf("project user %v: %+v", projectUser, res)
		}
		if named := strings.Contains(words, "default-dsc"); named == projectUser {
			t.Errorf("project user %v: the DataScienceCluster named %v:\n%s", projectUser, named, words)
		}
	}
}

// Gateway authentication is ready only while Connectivity Link's operator
// runs (its CSV Succeeded) and its Kuadrant CR is Ready, as the MaaS
// status reads them: an operator still installing or failed, or a
// Kuadrant that is not Ready, is waited for, and a setup through the
// gateway is refused. A model reached inside the cluster keeps its token
// authentication (the AuthPolicy API is there).
func TestModelsGatewayAuth_RunningAndReadyOnly(t *testing.T) {
	const kuadrant = "/apis/kuadrant.io/v1beta1/namespaces/kuadrant-system/kuadrants/kuadrant"
	for name, tc := range map[string]struct {
		change func(mc *modelsCluster)
		want   string
	}{
		"operator installing": {func(mc *modelsCluster) { mc.f.putJSON(testRHCLCSV, `{"status":{"phase":"Installing"}}`) }, "Red Hat Connectivity Link is not running yet (its operator is Installing)"},
		"operator failed":     {func(mc *modelsCluster) { mc.f.putJSON(testRHCLCSV, `{"status":{"phase":"Failed"}}`) }, "Red Hat Connectivity Link is not running yet (its operator is Failed)"},
		"kuadrant not ready": {func(mc *modelsCluster) {
			mc.f.putJSON(kuadrant, `{"status":{"conditions":[{"type":"Ready","status":"False","reason":"MissingDependency","message":"Gateway API provider not found"}]}}`)
		}, "its Kuadrant CR is not Ready yet (MissingDependency: Gateway API provider not found)"},
		"controller without an available replica": {func(mc *modelsCluster) {
			mc.f.deleteObject(testRHCLCSV)
			mc.f.putJSON("/apis/apps/v1/namespaces/kuadrant-system/deployments/kuadrant-operator-controller-manager", `{"spec":{"replicas":0},"status":{}}`)
		}, "Kuadrant's operator (Deployment kuadrant-operator-controller-manager, not installed from OperatorHub) has no available replica"},
	} {
		t.Run(name, func(t *testing.T) {
			mc := newModelsCluster(t)
			if res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Gateway: true}); !res.Success {
				t.Fatalf("gateway: %+v", res)
			}
			tc.change(mc)
			if ex := exposures(t, mc, ""); ex.AuthReady {
				t.Error("authentication reads as ready")
			}
			res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Project: "proj"})
			if res.Success || res.ErrorCode != "prerequisites" || !strings.Contains(res.Message, tc.want) {
				t.Fatalf("setup through the gateway: %+v", res)
			}
			if mc.f.has(testModelPath) {
				t.Fatal("a model was created")
			}
			mc.readyAfter = 0
			if res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Project: "proj", Exposure: "internal"}); !res.Success {
				t.Fatalf("inside the cluster: %+v", res)
			}
			if ann, _ := mc.f.get(testModelPath)["metadata"].(map[string]any)["annotations"].(map[string]any); ann["security.opendatahub.io/enable-auth"] == "false" {
				t.Errorf("token authentication turned off: %v", ann)
			}
		})
	}
}

// The project S3 storage's fence: a NetworkPolicy that cannot be read is
// not a checked fence, so the storage does not read as Ready without a
// note (fail closed).
func TestProjectStorageFenceUnreadableIsNotVerified(t *testing.T) {
	f, u := newProjectStorageEnv(t)
	if res := runPS(t, u, types.ProjectStorageRequest{Project: "proj", Action: "setup"}); !res.Success {
		t.Fatalf("%+v", res)
	}
	f.failAs[fakeUserToken+" GET "+psPolicies+"/"+storage.ProjectS3NetworkPolicy] = http.StatusForbidden
	st := GetProjectStorageStatus(u, "proj")
	if !st.NetworkPolicyUnverified || !strings.Contains(st.NetworkPolicyProblem, "not verified") || !strings.Contains(st.NetworkPolicyProblem, "your OpenShift account may not read it") {
		t.Fatalf("an unreadable fence: %+v", st)
	}
	f.failAs[fakeUserToken+" GET "+psPolicies+"/"+storage.ProjectS3NetworkPolicy] = http.StatusServiceUnavailable
	if st := GetProjectStorageStatus(u, "proj"); !st.NetworkPolicyUnverified || !strings.Contains(st.NetworkPolicyProblem, "not verified") || !strings.Contains(st.NetworkPolicyProblem, "HTTP 503") {
		t.Fatalf("an unreadable fence: %+v", st)
	}
}
