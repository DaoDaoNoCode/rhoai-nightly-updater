package api

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// testSAToken is the ServiceAccount's token in dev mode (setupDevMode).
const testSAToken = "test-cluster-token"

// fakeAPIServer is a fake API server for a handler's real reads: answer
// gets the token that asks and the path (without its query); a status of
// 0 is a 404.
func fakeAPIServer(t *testing.T, answer func(token, path string) (int, string)) {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code, body := answer(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), r.URL.Path)
		if code == 0 {
			code, body = http.StatusNotFound, `{"kind":"Status","status":"Failure","reason":"NotFound","code":404}`
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	host, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "https://"))
	t.Setenv("KUBERNETES_SERVICE_HOST", host)
	t.Setenv("KUBERNETES_SERVICE_PORT", port)
	t.Cleanup(cluster.SetTransportForTest(srv.Client().Transport.(*http.Transport)))
}

// forbiddenStatus is a 403 Status whose message is msg.
func forbiddenStatus(msg string) string {
	b, _ := json.Marshal(map[string]any{"kind": "Status", "status": "Failure", "reason": "Forbidden", "code": 403, "message": msg})
	return string(b)
}

// The Environment status of a user's project, through the real handler
// and reads: a model whose image pull waits on a cluster mirror the node
// has not tried, on a node that joined minutes ago, is told in fixed
// words. The mirror object, its registries and the node, which only the
// ServiceAccount read, are not named.
func TestResourcesStatusForAUserNamesNoMirrorNorNode(t *testing.T) {
	setupDevMode(t)
	setAdmin(t)
	now := time.Now().UTC()
	at := func(ago time.Duration) string { return now.Add(-ago).Format(time.RFC3339) }
	const image = "registry.redhat.io/rhaii/vllm-cpu-rhel9@sha256:978a7c7b"
	const missing = "initializing source docker://" + image + ": reading manifest sha256:978a7c7b in registry.redhat.io/rhaii/vllm-cpu-rhel9: manifest unknown"
	fakeAPIServer(t, func(token, path string) (int, string) {
		user, sa := token == "user:carol", token == testSAToken
		switch {
		case user && path == "/apis/project.openshift.io/v1/projects":
			return 200, `{"items":[{"metadata":{"name":"proj","uid":"uid-proj"},"status":{"phase":"Active"}}]}`
		case user && path == "/apis/serving.kserve.io/v1alpha2/namespaces/proj/llminferenceservices":
			return 200, `{"items":[{"metadata":{"name":"qwen35-0-8b","namespace":"proj","uid":"uid-m"},"status":{"conditions":[{"type":"Ready","status":"False","reason":"NotReady"}]}}]}`
		case user && path == "/api/v1/namespaces/proj/pods":
			return 200, `{"items":[{"metadata":{"name":"qwen35-0-8b-kserve-abc","labels":{"app.kubernetes.io/name":"qwen35-0-8b","app.kubernetes.io/component":"llminferenceservice-workload"}},
				"spec":{"nodeName":"node-a","containers":[{"name":"main","image":"` + image + `"}]},
				"status":{"startTime":"` + at(2*time.Minute) + `","initContainerStatuses":[{"name":"storage-initializer","state":{"terminated":{"reason":"Completed","finishedAt":"` + at(time.Minute) + `"}}}],
				"containerStatuses":[{"name":"main","image":"` + image + `","state":{"waiting":{"reason":"ImagePullBackOff","message":"` + missing + `"}}}]}}]}`
		case sa && path == "/apis/config.openshift.io/v1/imagedigestmirrorsets":
			return 200, `{"items":[{"metadata":{"name":"rhaii-stage-mirror","creationTimestamp":"` + at(3*time.Minute) + `"},"spec":{"imageDigestMirrors":[{"source":"registry.redhat.io/rhaii","mirrors":["registry.stage.redhat.io/rhaii"]}]}}]}`
		case sa && path == "/api/v1/nodes":
			return 200, `{"items":[{"metadata":{"name":"node-a","creationTimestamp":"` + at(4*time.Minute) + `"}}]}`
		}
		return 0, ""
	})
	w := httptest.NewRecorder()
	HandleResourcesStatus(w, getAs(t, "/api/resources/status?project=proj", "user:carol"))
	var st types.ProjectStatus
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &st) != nil || len(st.Models) != 1 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	msg := st.Models[0].Message
	if !strings.Contains(msg, "A cluster image mirror, set up a few minutes ago, covers this image") || !strings.Contains(msg, "The model's node joined the cluster a few minutes ago") {
		t.Fatalf("not the mirror wait: %q", msg)
	}
	for _, word := range []string{"rhaii-stage-mirror", "ImageDigestMirrorSet", "registry.stage.redhat.io", "node-a"} {
		if strings.Contains(w.Body.String(), word) {
			t.Errorf("a user is told %q: %q", word, msg)
		}
	}
}

// The model registry status, through the real handler and reads: a user
// who is not a cluster-admin gets the ServiceAccount's failed record read
// by its status only, and a component that is off in fixed words (not the
// DataScienceCluster's name); a cluster-admin gets both in full.
func TestModelRegistryStatusPerRole(t *testing.T) {
	const saText = `SENTINEL configmaps "rhoai-nightly-updater-snapshot" is forbidden: User "system:serviceaccount:ns:sa" cannot get`
	for _, tc := range []struct {
		name, state, want string
	}{
		{"record unreadable", "Managed", saText},
		{"component off", "Removed", "SENTINEL-dsc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupDevMode(t)
			setAdmin(t)
			dsc := `{"items":[{"metadata":{"name":"SENTINEL-dsc"},"spec":{"components":{"modelregistry":{"managementState":"` + tc.state + `","registriesNamespace":"rhoai-model-registries"}}}}]}`
			if tc.state == "Removed" {
				dsc = strings.Replace(dsc, `,"registriesNamespace":"rhoai-model-registries"`, "", 1)
			}
			fakeAPIServer(t, func(token, path string) (int, string) {
				sa := token == testSAToken
				switch {
				case sa && strings.HasPrefix(path, "/apis/datasciencecluster.opendatahub.io/") && strings.HasSuffix(path, "/datascienceclusters"):
					return 200, dsc
				case !sa && strings.HasSuffix(path, "/namespaces/rhoai-model-registries/modelregistries/nightly-registry"):
					return 200, `{"metadata":{"name":"nightly-registry","namespace":"rhoai-model-registries","uid":"uid-r"}}`
				case sa && strings.HasSuffix(path, "/configmaps/rhoai-nightly-updater-snapshot"):
					return 403, forbiddenStatus(saText)
				}
				return 0, ""
			})
			for _, who := range []string{"user:carol", "user:admin"} {
				w := httptest.NewRecorder()
				HandleModelRegistryStatus(w, getAs(t, "/api/resources/model-registry", who))
				var st types.ModelRegistryStatus
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &st) != nil {
					t.Fatalf("%s: %d %s", who, w.Code, w.Body.String())
				}
				text := st.Message
				if st.Blocked != nil {
					text += " " + st.Blocked.Reason + " " + st.Blocked.DSC
				}
				if strings.TrimSpace(text) == "" {
					t.Fatalf("%s: nothing said: %s", who, w.Body.String())
				}
				shown := strings.Contains(w.Body.String(), "SENTINEL")
				if shown != (who == "user:admin") {
					t.Errorf("%s: shown %v: %s", who, shown, w.Body.String())
				}
				if who == "user:carol" && (strings.Contains(text, "system:serviceaccount") || strings.Contains(text, "rhoai-nightly-updater-snapshot")) {
					t.Errorf("a user is told the ServiceAccount's words: %q", text)
				}
			}
		})
	}
}

// A component that is off refuses a project action in the gate's words,
// the same in the capabilities: a user who is not a cluster-admin is not
// told the DataScienceCluster's name (an SA read); a cluster-admin is.
func TestComponentOffNamesTheDSCToClusterAdminsOnly(t *testing.T) {
	for _, role := range []string{roleEditor, roleClusterAdmin} {
		t.Run(role, func(t *testing.T) {
			newProjectGateEnv(t, role)
			projectFeatureBlock = cluster.ProjectFeatureBlock
			fakeAPIServer(t, func(token, path string) (int, string) {
				switch {
				case strings.HasPrefix(path, "/apis/datasciencecluster.opendatahub.io/") && strings.HasSuffix(path, "/datascienceclusters"):
					return 200, `{"items":[{"metadata":{"name":"SENTINEL-dsc"},"spec":{"components":{"workbenches":{"managementState":"Removed"}}}}]}`
				case strings.HasPrefix(path, "/api/v1/namespaces/") && strings.Count(path, "/") == 4:
					return 200, `{"metadata":{"name":"team-a","uid":"uid-team-a","labels":{"opendatahub.io/dashboard":"true"}},"status":{"phase":"Active"}}`
				}
				return 0, ""
			})
			w, caps := getCapabilities(t, "team-a")
			cp, ok := caps.Actions["workbench.setup"]
			if w.Code != http.StatusOK || !ok || cp.Allowed || cp.Code != "prerequisites" {
				t.Fatalf("capabilities: %d %+v", w.Code, cp)
			}
			if named := strings.Contains(cp.Reason, "SENTINEL-dsc"); named != (role == roleClusterAdmin) {
				t.Errorf("the DataScienceCluster named %v: %q", named, cp.Reason)
			}
		})
	}
}
