package cluster

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/catalog"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/diagnostics"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/envkit"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/gitops"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/operator"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/registry"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/serving"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

const observedDigest = "sha256:2f0a5c1d9e8b7a6f5e4d3c2b1a0f9e8d7c6b5a4f3e2d1c0b9a8f7e6d5c4b3a29"

// observedRobotRejection is the kubelet's waiting message of the catalog pod
// on a ROSA Classic cluster (2026-11-27) whose openshift-config/pull-secret
// held an old token of the robot: CRI-O's containers/image error around
// Quay's answer, digest and tag filled in.
const observedRobotRejection = "[unable to pull image or OCI artifact: pull image err: initializing source docker://quay.io/rhoai/rhoai-fbc-fragment:rhoai-3.4@" + observedDigest + ": " +
	"unable to retrieve auth token: invalid username/password: unauthorized: Could not find robot with username: rhoai+testops_rhoai_readonly_bot and supplied password.; " +
	"artifact err: get manifest: build image source: reading manifest " + observedDigest + " in quay.io/rhoai/rhoai-fbc-fragment: unauthorized: access to the requested resource is not authorized]"

const (
	observedRobot = "rhoai+testops_rhoai_readonly_bot"
	loginLead     = "The cluster's nodes could not log in to quay.io/rhoai: Quay rejected robot " + observedRobot + " for the nodes' pull."
	savedAccepted = " The token saved in the updater's setup was accepted by Quay when the setup last checked it, at "
	checkEntry    = " Check the quay.io/rhoai entry in the nodes' pull secret, openshift-config/pull-secret: click Check that the nodes can pull, and if it fails, update the entry with "
	managedFix    = "the command under Pull secret in the cluster setup (Status page). " + rhoai.NodeRolloutWait
	selfFix       = "Add to the nodes' pull secret under Pull secret in the cluster setup (Status page), or with the command there. " + rhoai.NodeRolloutWait
)

// syntheticKeyID has the shape of an access key ID, built at run time so no
// key-shaped literal is in the source.
var syntheticKeyID = "AK" + "IA" + strings.Repeat("Z", 16)

// signedBlobURL is a registry blob redirect with a presigned query, as a
// kubelet message can quote it; synthetic.
var signedBlobURL = "https" + "://cdn01.quay.io/quayio-production-s3/sha256/2f/" + observedDigest[7:] +
	"?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=" + syntheticKeyID + "%2F20261127%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20261127T172200Z&X-Amz-Expires=600&X-Amz-SignedHeaders=host&X-Amz-Signature=0123456789abcdef"

// signedURLParts are what must never reach a response, a log or an event.
// "Signature=", not "Signature": SignatureValidationFailed is a reason that
// may be shown.
var signedURLParts = []string{"cdn01.quay.io", "X-Amz", syntheticKeyID, "0123456789abcdef", "Signature="}

// catalogPodsWaiting is a catalog pod list whose container waits with
// ErrImagePull and message; pod names the pod (none when absent).
func catalogPodsWaiting(t *testing.T, message string, pod ...string) string {
	t.Helper()
	item := map[string]any{"status": map[string]any{"containerStatuses": []any{
		map[string]any{"state": map[string]any{"waiting": map[string]any{"reason": "ErrImagePull", "message": message}}},
	}}}
	if len(pod) > 0 {
		item["metadata"] = map[string]any{"name": pod[0]}
	}
	body, err := json.Marshal(map[string]any{"items": []any{item}})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// redHatManaged makes the fake's cluster ROSA Classic or OpenShift
// Dedicated: Red Hat SRE's managed-cluster webhooks are installed.
func redHatManaged(f *fakeOLM) {
	f.topology = "HighlyAvailable"
	f.intercept = func(_ *fakeOLM, w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/apis/admissionregistration.k8s.io/v1/validatingwebhookconfigurations" {
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(managedWebhooks.body))
		return true
	}
}

// secretRequests counts the fake's requests for Secrets.
func secretRequests(f *fakeOLM) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.requests {
		if strings.Contains(r.Path, "/secrets") {
			n++
		}
	}
	return n
}

func TestQuayLoginRejected(t *testing.T) {
	quaySource := "initializing source docker://quay.io/rhoai/rhoai-fbc-fragment:rhoai-3.6@" + observedDigest + ": "
	mirrorFailed := "unable to retrieve auth token: invalid username/password: unauthorized: Could not find robot with username: mirror+bot and supplied password."
	for _, tc := range []struct {
		name, message, robot string
		rejected             bool
	}{
		{"the observed robot rejection", observedRobotRejection, observedRobot, true},
		{"containers/image wording without Quay's robot text", quaySource + "unable to retrieve auth token: invalid username/password: unauthorized: Invalid Username or Password", "", true},
		{"a mirror's rejected login, the quay source's missing manifest", "initializing source docker://registry.redhat.io/rhoai/odh-rhel9@" + observedDigest +
			": (Mirrors also failed: [mirror.example.com/rhoai/odh-rhel9@" + observedDigest + ": " + mirrorFailed + "]): quay.io/rhoai/odh-rhel9@" + observedDigest + ": reading manifest: manifest unknown", "", false},
		{"a mirror's rejected login, then the quay source's", "initializing source docker://registry.redhat.io/rhoai/odh-rhel9@" + observedDigest +
			": (Mirrors also failed: [mirror.example.com/rhoai/odh-rhel9@" + observedDigest + ": " + mirrorFailed + "]): quay.io/rhoai/odh-rhel9@" + observedDigest +
			": unable to retrieve auth token: invalid username/password: unauthorized: Could not find robot with username: " + observedRobot + " and supplied password.", observedRobot, true},
		{"a mirror path that holds quay.io/rhoai", "initializing source docker://mirror.example.com/quay.io/rhoai/x:1: " + mirrorFailed, "", false},
		{"the robot text after another clause", "reading manifest rhoai-3.6 in quay.io/rhoai/rhoai-fbc-fragment: Could not find robot with username: org+bot and supplied password.", "", false},
		{"no access, no rejected login", "reading manifest rhoai-3.6 in quay.io/rhoai/rhoai-fbc-fragment: unauthorized: access to the requested resource is not authorized", "", false},
		{"a missing image", "reading manifest rhoai-9.9 in quay.io/rhoai/rhoai-fbc-fragment: manifest unknown", "", false},
		{"another registry", "initializing source docker://registry.example.com/team/image:1: unable to retrieve auth token: invalid username/password: unauthorized", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			robot, rejected := rhoai.QuayLoginRejected(tc.message)
			if robot != tc.robot || rejected != tc.rejected {
				t.Fatalf("got (%q, %v), want (%q, %v)", robot, rejected, tc.robot, tc.rejected)
			}
		})
	}
}

func TestNodeLoginRejected(t *testing.T) {
	at := time.Date(2026, 11, 27, 17, 5, 0, 0, time.FixedZone("EST", -5*3600))
	accepted := rhoai.SavedLogin{Known: true, Accepted: true, At: at}
	for _, tc := range []struct {
		name, robot, controlPlane string
		saved                     rhoai.SavedLogin
		want                      string
	}{
		{"ROSA Classic, saved token accepted", observedRobot, rhoai.ControlPlaneManaged, accepted,
			loginLead + savedAccepted + "2026-11-27 22:05 UTC." + checkEntry + managedFix},
		{"self-managed, saved token accepted", observedRobot, rhoai.ControlPlaneSelfManaged, accepted,
			loginLead + savedAccepted + "2026-11-27 22:05 UTC." + checkEntry + selfFix},
		{"ROSA Classic, no verdict", observedRobot, rhoai.ControlPlaneManaged, rhoai.SavedLogin{}, loginLead + checkEntry + managedFix},
		{"saved token rejected too", observedRobot, rhoai.ControlPlaneManaged, rhoai.SavedLogin{Known: true, At: at},
			loginLead + " The token saved in the updater's setup was rejected by Quay too when the setup last checked it, at 2026-11-27 22:05 UTC: replace it under Pull secret in the cluster setup (Status page) first." + checkEntry + managedFix},
		{"hosted control plane", observedRobot, rhoai.ControlPlaneHosted, accepted, loginLead + savedAccepted + "2026-11-27 22:05 UTC."},
		{"control plane not known", observedRobot, "", rhoai.SavedLogin{}, loginLead},
		{"no robot named", "", rhoai.ControlPlaneHosted, rhoai.SavedLogin{}, "The cluster's nodes could not log in to quay.io/rhoai: Quay rejected the nodes' login for the pull."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := rhoai.NodeLoginRejected(tc.robot, tc.controlPlane, tc.saved); got != tc.want {
				t.Fatalf("got  %q\nwant %q", got, tc.want)
			}
		})
	}
}

// Update on the observed cluster: the plain explanation comes first, then
// the message as before, with the kubelet's answer reduced to its kind.
// Update's own pull secret check recorded Quay's verdict on the saved
// token, which the lead quotes.
func TestUpdateStream_NodeLoginRejectedLeads(t *testing.T) {
	for _, tc := range []struct {
		name    string
		setup   func(f *fakeOLM)
		fix     string
		details string
	}{
		{"ROSA Classic (observed)", redHatManaged, checkEntry + managedFix, "This cluster is run by Red Hat (ROSA Classic or OpenShift Dedicated)"},
		{"self-managed", func(f *fakeOLM) { f.topology = "HighlyAvailable" }, checkEntry + selfFix, "This cluster is self-managed"},
		{"hosted control plane", func(f *fakeOLM) { f.topology = "External" }, "", "(Setup step 1)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeOLM(t).installed("rhods-operator.3.6.0", nil)
			tc.setup(f)
			f.verifyState = "TRANSIENT_FAILURE"
			f.gitOpsPods = false // the pod list below, not one that follows the image
			f.catalogPods = catalogPodsWaiting(t, observedRobotRejection)
			result, err := operator.UpdateStream(f.client(context.Background()), testNightlyImage, func(UpdateStepEvent) {})
			if err != nil || result.Success || result.ErrorCode != "catalog_image_pull" {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			lead, rest, ok := strings.Cut(result.Message, " UTC.")
			details := "Replacement catalog validation failed: the catalog image " + testNightlyImage + " cannot be pulled (ErrImagePull: unauthorized). "
			if !ok || !strings.HasPrefix(lead, loginLead+savedAccepted) || !strings.HasPrefix(rest, tc.fix+" "+details) ||
				!strings.Contains(rest, tc.details) || !strings.HasSuffix(result.Message, "Nothing was changed.") {
				t.Fatalf("message %q", result.Message)
			}
			// The console form hint and the wait after a fix once each; none on a hosted control plane.
			for _, s := range []string{rhoai.ConsoleFormHint, rhoai.NodeRolloutWait} {
				if n, want := strings.Count(result.Message, s), map[bool]int{true: 0, false: 1}[tc.name == "hosted control plane"]; n != want {
					t.Fatalf("%q %d times, want %d: %q", s, n, want, result.Message)
				}
			}
			if strings.Contains(result.Message, "invalid username/password") || strings.Contains(result.Message, "user:pass") {
				t.Fatalf("message quotes the kubelet or holds a credential: %q", result.Message)
			}
		})
	}
}

// A pull that fails for another reason keeps its message as it was.
func TestUpdateStream_OtherPullFailureHasNoLoginLead(t *testing.T) {
	f := newFakeOLM(t).installed("rhods-operator.3.6.0", nil)
	redHatManaged(f)
	f.verifyState = "TRANSIENT_FAILURE"
	f.gitOpsPods = false
	f.catalogPods = catalogPodsWaiting(t, "reading manifest rhoai-3.6 in quay.io/rhoai/rhoai-fbc-fragment: unauthorized: access to the requested resource is not authorized")
	result, err := operator.UpdateStream(f.client(context.Background()), testNightlyImage, func(UpdateStepEvent) {})
	if err != nil || result.ErrorCode != "catalog_image_pull" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if !strings.HasPrefix(result.Message, "Replacement catalog validation failed: the catalog image ") || strings.Contains(result.Message, "could not log in") {
		t.Fatalf("message %q", result.Message)
	}
}

// Check that the nodes can pull says the same. It quotes Quay's verdict on
// the saved token only when the setup's check recorded one, and wording
// the error reads no Secret (and does not call Quay).
func TestCheckNodePull_NodeLoginRejected(t *testing.T) {
	for _, tc := range []struct {
		name  string
		seed  func(t *testing.T, c *Client)
		saved string // "" = no sentence
	}{
		{"no verdict recorded", func(*testing.T, *Client) {}, ""},
		{"the setup's check accepted the token", func(t *testing.T, c *Client) {
			if _, err := registry.PullSecret(c); err != nil {
				t.Fatal(err)
			}
		}, savedAccepted},
		{"the setup's check rejected the token", func(t *testing.T, c *Client) {
			restore := registry.SetVerifyQuayCredentialsForTest(func(string) error {
				return &registry.QuayAuthError{StatusCode: 401, Body: "unauthorized"}
			})
			defer restore()
			if _, err := registry.PullSecret(c); err != nil {
				t.Fatal(err)
			}
		}, " The token saved in the updater's setup was rejected by Quay too"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeOLM(t)
			redHatManaged(f)
			c := f.client(context.Background())
			tc.seed(t, c)
			verifies := 0
			t.Cleanup(registry.SetVerifyQuayCredentialsForTest(func(string) error { verifies++; return nil }))
			secretsBefore := secretRequests(f)
			f.verifyState = "TRANSIENT_FAILURE"
			f.gitOpsPods = false
			f.catalogPods = catalogPodsWaiting(t, observedRobotRejection, "rhoai-catalog-dev-verify-abc12")
			result, err := CheckNodePull(c, nodeCheckImage)
			if err != nil || result.Success || result.ErrorCode != "catalog_image_pull" {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if n := secretRequests(f) - secretsBefore; n != 0 || verifies != 0 {
				t.Fatalf("wording the error read %d Secrets and asked Quay %d times", n, verifies)
			}
			if !strings.HasPrefix(result.Message, loginLead+tc.saved) || (tc.saved == "" && !strings.HasPrefix(result.Message, loginLead+checkEntry)) {
				t.Fatalf("message %q", result.Message)
			}
			// The check's own pull can get the old answer while the kubelet keeps the old login.
			if !strings.Contains(result.Message, rhoai.NodeRolloutWait+" This check can still get the old answer during those minutes. ") ||
				strings.Count(result.Message, rhoai.NodeRolloutWait) != 1 ||
				!strings.Contains(result.Message, "cannot be pulled (ErrImagePull: unauthorized; the kubelet's full answer: oc get events -n "+rhoai.CatalogNS+" --field-selector involvedObject.name=rhoai-catalog-dev-verify-abc12)") {
				t.Fatalf("message %q", result.Message)
			}
			verificationCatalogWrites(t, f)
		})
	}
}

// A kubelet message can quote a registry redirect with a presigned query:
// neither the URL nor its credential parameters reach Update's or the
// check's message, logs or step events, nor the Diagnostics output.
func TestPullFailure_SignedURLNeverSurfaces(t *testing.T) {
	pullErr := observedRobotRejection[:len(observedRobotRejection)-1] + "; blob err: Get \"" + signedBlobURL + "\": dial tcp: i/o timeout]"
	// Since Kubernetes 1.32 the kubelet's back-off message ends with the
	// previous pull error (pkg/kubelet/images/image_manager.go).
	for _, shape := range []struct{ name, reason, message string }{
		{"ErrImagePull", "ErrImagePull", pullErr},
		{"ImagePullBackOff since Kubernetes 1.32", "ImagePullBackOff", "Back-off pulling image \"" + testNightlyImage + "\": " + pullErr},
	} {
		t.Run(shape.name, func(t *testing.T) {
			signedURLNeverSurfaces(t, shape.reason, shape.message)
		})
	}
}

func signedURLNeverSurfaces(t *testing.T, reason, message string) {
	podsWaiting := func(pod string) string {
		return strings.Replace(catalogPodsWaiting(t, message, pod), `"ErrImagePull"`, jsonString(reason), 1)
	}
	assertClean := func(t *testing.T, what string, texts ...string) {
		t.Helper()
		for _, text := range texts {
			for _, part := range signedURLParts {
				if strings.Contains(text, part) {
					t.Fatalf("%s holds %q: %s", what, part, text)
				}
			}
		}
	}
	t.Run("Update", func(t *testing.T) {
		f := newFakeOLM(t).installed("rhods-operator.3.6.0", nil)
		redHatManaged(f)
		f.verifyState = "TRANSIENT_FAILURE"
		f.gitOpsPods = false
		f.catalogPods = podsWaiting("rhoai-catalog-dev-verify-abc12")
		var events []string
		result, err := operator.UpdateStream(f.client(context.Background()), testNightlyImage, func(e UpdateStepEvent) { events = append(events, e.Message, e.Detail) })
		if err != nil || result.ErrorCode != "catalog_image_pull" || !strings.HasPrefix(result.Message, loginLead) {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		assertClean(t, "Update", append(append([]string{result.Message}, result.Logs...), events...)...)
	})
	t.Run("Check that the nodes can pull", func(t *testing.T) {
		f := newFakeOLM(t)
		f.topology = "HighlyAvailable"
		f.verifyState = "TRANSIENT_FAILURE"
		f.gitOpsPods = false
		f.catalogPods = podsWaiting("rhoai-catalog-dev-verify-abc12")
		result, err := CheckNodePull(f.client(context.Background()), nodeCheckImage)
		if err != nil || result.ErrorCode != "catalog_image_pull" {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		assertClean(t, "the check", append([]string{result.Message}, result.Logs...)...)
	})
	t.Run("Diagnostics", func(t *testing.T) {
		responses := buildAllHealthyResponses()
		paths := diagnosticPaths()
		responses[infrastructurePath] = mockResponse{body: `{"status":{"controlPlaneTopology":"HighlyAvailable"}}`}
		responses[paths["catalogSource"]] = mockResponse{body: failingNightlyCatalog}
		responses["/api/v1/namespaces/"+rhoai.CatalogNS+"/pods"] = mockResponse{body: podsWaiting("rhoai-catalog-dev-abcde")}
		c, cleanup := newMockClient(responses)
		defer cleanup()
		out, err := json.Marshal(diagnostics.CheckPullSecretHealth(c))
		if err != nil || !strings.Contains(string(out), "node-pull-login-rejected") {
			t.Fatalf("out %s err %v", out, err)
		}
		assertClean(t, "Diagnostics", string(out))
	})
}

// The older pull paths follow the same rule: Diagnostics' image-pull
// problems of RHOAI pods, a model's pull progress (its pod and its newest
// event) and a workload's state show the reason, the image, the kind and
// the describe command, never the kubelet's message.
func TestPullFailure_SignedURLNeverSurfacesInOtherPaths(t *testing.T) {
	message := "initializing source docker://quay.io/rhoai/odh-rhel9@" + observedDigest + ": reading blob: Get \"" + signedBlobURL + "\": unauthorized: authentication required"
	assertClean := func(t *testing.T, what string, texts ...string) {
		t.Helper()
		for _, text := range texts {
			for _, part := range signedURLParts {
				if strings.Contains(text, part) {
					t.Fatalf("%s holds %q: %s", what, part, text)
				}
			}
		}
	}
	t.Run("Diagnostics pod issue", func(t *testing.T) {
		f, c := newFakeAPI(t)
		pod := makePod(rhoai.SubNS, "rhods-operator", "75bd6cd964", "abcde", time.Hour, waiting("manager", "ErrImagePull", message, 0))
		status(pod)["containerStatuses"].([]any)[0].(map[string]any)["image"] = "registry.redhat.io/rhoai/odh-rhel9@" + observedDigest
		pod["metadata"].(map[string]any)["creationTimestamp"] = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
		f.obj("/api/v1/namespaces/"+rhoai.SubNS+"/pods", map[string]any{"items": []any{pod}})
		out := diagnostics.CheckOperatorPods(c)
		raw, _ := json.Marshal(out)
		assertClean(t, "the problem", string(raw))
		if len(out.Problems) != 1 {
			t.Fatalf("out %+v", out)
		}
		p := out.Problems[0]
		evidence := strings.Join(p.Evidence, "\n")
		if p.TechnicalCmd != "oc describe pod rhods-operator-75bd6cd964-abcde -n "+rhoai.SubNS ||
			!strings.Contains(evidence, "ErrImagePull, image registry.redhat.io/rhoai/odh-rhel9@"+observedDigest) || !strings.Contains(evidence, ": unauthorized") {
			t.Fatalf("problem %+v", p)
		}
	})
	t.Run("model pull", func(t *testing.T) {
		var p serving.ModelPod
		body := `{"metadata":{"name":"qwen-kserve-abc","namespace":"proj"},"status":{"containerStatuses":[{"name":"main","image":"quay.io/rhoai/odh-rhel9@` + observedDigest + `","state":{"waiting":{"reason":"ErrImagePull","message":` + jsonString(message) + `}}}]}}`
		if err := json.Unmarshal([]byte(body), &p); err != nil {
			t.Fatal(err)
		}
		got := serving.DescribeModelPods([]serving.ModelPod{p}, &serving.ModelEvent{Reason: "Failed", Message: "Failed to pull image \"quay.io/rhoai/odh-rhel9\": " + message})
		assertClean(t, "the model's progress", got.Message, got.Problem, got.PullFailure)
		if got.PullFailure != "the image of container main (the model's runtime) cannot be pulled (ErrImagePull: unauthorized; the full answer: oc describe pod qwen-kserve-abc -n proj)" {
			t.Fatalf("got %+v", got.PullFailure)
		}
		// The newest event, a kubelet's Failed pull, gives its kind only.
		got = serving.DescribeModelPods(nil, &serving.ModelEvent{Reason: "Failed", Message: "Failed to pull image \"quay.io/rhoai/odh-rhel9\": " + message})
		assertClean(t, "the model's progress", got.Message)
		if got.Message != "Waiting for KServe to create the model's pod (Failed: unauthorized)" {
			t.Fatalf("got %q", got.Message)
		}
		// A manifest unknown answer keeps its kind (the mirror-wait logic reads the message).
		missing := strings.Replace(body, jsonString(message), jsonString("reading manifest sha256:1 in quay.io/rhoai/odh-rhel9: manifest unknown; "+signedBlobURL), 1)
		if err := json.Unmarshal([]byte(missing), &p); err != nil {
			t.Fatal(err)
		}
		got = serving.DescribeModelPods([]serving.ModelPod{p}, nil)
		assertClean(t, "the model's progress", got.Message, got.Problem, got.PullFailure)
		if !got.ImageMissing || !strings.Contains(got.Problem, "does not exist in the registry (ErrImagePull: manifest unknown; the full answer: oc describe pod qwen-kserve-abc -n proj)") {
			t.Fatalf("got %+v / %q", got.ImageMissing, got.Problem)
		}
	})
	t.Run("workload state", func(t *testing.T) {
		var state types.ResourceState
		envkit.ApplyPodIssue(&state, envkit.PodIssue{Reason: "ImagePullBackOff", Message: message, Pod: "wb-0", Namespace: "proj"})
		assertClean(t, "the state", state.Message)
		if state.Message != "ImagePullBackOff: unauthorized; the full answer: oc describe pod wb-0 -n proj" {
			t.Fatalf("message %q", state.Message)
		}
	})
}

// Since Kubernetes 1.32 the kubelet's back-off message ends with the
// previous pull error (pkg/kubelet/images/image_manager.go: "Back-off
// pulling image %q: <error>"): every path shows the back-off and the
// image, and the error's kind only.
func TestPullFailure_SignedURLNeverSurfacesInTheBackOff(t *testing.T) {
	image := "quay.io/rhoai/odh-rhel9@" + observedDigest
	backOff := "Back-off pulling image \"" + image + "\""
	message := backOff + ": initializing source docker://" + image + ": reading blob: Get \"" + signedBlobURL + "\": unauthorized: authentication required"
	assertClean := func(t *testing.T, what string, texts ...string) {
		t.Helper()
		for _, text := range texts {
			for _, part := range signedURLParts {
				if strings.Contains(text, part) {
					t.Fatalf("%s holds %q: %s", what, part, text)
				}
			}
		}
	}
	t.Run("the detail", func(t *testing.T) {
		for _, tc := range []struct{ message, want string }{
			{message, backOff + ": unauthorized"},
			{backOff, backOff}, // before Kubernetes 1.32
			{backOff + ": (Mirrors also failed: [mirror.example.com/rhoai/odh-rhel9: " + signedBlobURL + "]): quay.io/rhoai/odh-rhel9: manifest unknown", backOff + ": manifest unknown, mirrors also failed"},
			{"Back-off pulling image \"" + signedBlobURL, "pull error"}, // no closing quote: the kind only
		} {
			got := rhoai.PullDetail("ImagePullBackOff", tc.message)
			assertClean(t, "the detail", got)
			if got != tc.want {
				t.Errorf("PullDetail(%q) = %q, want %q", tc.message, got, tc.want)
			}
		}
	})
	t.Run("Diagnostics pod issue", func(t *testing.T) {
		f, c := newFakeAPI(t)
		pod := makePod(rhoai.SubNS, "rhods-operator", "75bd6cd964", "abcde", time.Hour, waiting("manager", "ImagePullBackOff", message, 0))
		pod["metadata"].(map[string]any)["creationTimestamp"] = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
		f.obj("/api/v1/namespaces/"+rhoai.SubNS+"/pods", map[string]any{"items": []any{pod}})
		out := diagnostics.CheckOperatorPods(c)
		raw, _ := json.Marshal(out)
		assertClean(t, "the problem", string(raw))
		if len(out.Problems) != 1 || !strings.Contains(strings.Join(out.Problems[0].Evidence, "\n"), ": "+backOff+": unauthorized") {
			t.Fatalf("out %+v", out)
		}
	})
	t.Run("model pull", func(t *testing.T) {
		var p serving.ModelPod
		body := `{"metadata":{"name":"qwen-kserve-abc","namespace":"proj"},"status":{"containerStatuses":[{"name":"main","image":"` + image + `","state":{"waiting":{"reason":"ImagePullBackOff","message":` + jsonString(message) + `}}}]}}`
		if err := json.Unmarshal([]byte(body), &p); err != nil {
			t.Fatal(err)
		}
		got := serving.DescribeModelPods([]serving.ModelPod{p}, nil)
		assertClean(t, "the model's progress", got.Message, got.Problem, got.PullFailure)
		if got.PullFailure != "the image of container main (the model's runtime) cannot be pulled (ImagePullBackOff: "+backOff+": unauthorized; the full answer: oc describe pod qwen-kserve-abc -n proj)" {
			t.Fatalf("got %+v", got.PullFailure)
		}
	})
	t.Run("workload state", func(t *testing.T) {
		var state types.ResourceState
		envkit.ApplyPodIssue(&state, envkit.PodIssue{Reason: "ImagePullBackOff", Message: message, Pod: "wb-0", Namespace: "proj"})
		assertClean(t, "the state", state.Message)
		if state.Message != "ImagePullBackOff: "+backOff+": unauthorized; the full answer: oc describe pod wb-0 -n proj" {
			t.Fatalf("message %q", state.Message)
		}
	})
	t.Run("catalog check", func(t *testing.T) {
		got := catalog.PodPull{Reason: "ImagePullBackOff", Message: message, Pod: "rhoai-catalog-dev-verify-abc12"}.Summary()
		assertClean(t, "the summary", got)
		if !strings.HasPrefix(got, "ImagePullBackOff: "+backOff+": unauthorized; ") {
			t.Fatalf("summary %q", got)
		}
	})
}

// The gitops profile reads no Secret and not the control plane: its
// explanation names no pull secret and says nothing of a saved token.
func TestLiveCatalogTarget_GitOpsProfileNodeLoginRejected(t *testing.T) {
	f := newFakeOLM(t).installed("rhods-operator.3.6.0", nil)
	f.catalog["spec"].(map[string]any)["image"] = testNightlyImage
	f.gitOpsPods = false
	f.catalogPods = catalogPodsWaiting(t, observedRobotRejection)
	var logs []string
	_, err := gitops.LiveCatalogTarget(f.client(context.Background()), testNightlyImage, "", "Argo CD application rhoai", func(UpdateStepEvent) {}, &logs)
	if !catalog.IsImagePullError(err) {
		t.Fatalf("err %v", err)
	}
	msg := catalog.WithPullFailureLead(err, err.Error())
	if !strings.HasPrefix(msg, loginLead+" The catalog image ") || !strings.Contains(msg, "which Git or ACM manage here") {
		t.Fatalf("message %q", msg)
	}
	for _, r := range f.requests {
		if r.Path == infrastructurePath || strings.Contains(r.Path, "/secrets/") {
			t.Fatalf("the gitops profile read %s", r.Path)
		}
	}
}

// failingNightlyCatalog is the nightly CatalogSource on a quay.io/rhoai
// image, not READY.
const failingNightlyCatalog = `{"metadata":{"name":"` + rhoai.CatalogName + `"},"spec":{"image":"quay.io/rhoai/rhoai-fbc-fragment:rhoai-3.4@sha256:abc"},"status":{"connectionState":{"lastObservedState":"TRANSIENT_FAILURE"}}}`

// The Diagnostics "Pull secret" check reads the failing nightly catalog's
// pod: when Quay rejected the nodes' login, it says so in the same words,
// with the verdict on the saved token its own check just recorded, and
// structured evidence (never the kubelet's message). Any other pull
// failure keeps the check's "not known" problem.
func TestDiagnostics_PullSecretNodeLoginRejected(t *testing.T) {
	for _, tc := range []struct {
		name     string
		webhooks string // validating webhook configurations
		pod      string // the catalog pod's waiting message
		wantID   string
		want     string
		fix      string
	}{
		{"ROSA Classic, robot rejected", managedWebhooks.body, observedRobotRejection, "node-pull-login-rejected", loginLead + savedAccepted, checkEntry + "the command under Pull secret in the cluster setup (Status page). Red Hat runs this cluster"},
		{"self-managed, robot rejected", buildEmptyWebhookList(), observedRobotRejection, "node-pull-login-rejected", loginLead + savedAccepted, checkEntry + "Add to the nodes' pull secret under Pull secret in the cluster setup (Status page), or with the command there. This cluster is self-managed"},
		{"self-managed, no access", buildEmptyWebhookList(), "reading manifest rhoai-3.4 in quay.io/rhoai/rhoai-fbc-fragment: unauthorized: access to the requested resource is not authorized", "node-pull-secret-unchecked",
			"This cluster is self-managed", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			responses := buildAllHealthyResponses()
			paths := diagnosticPaths()
			responses[infrastructurePath] = mockResponse{body: `{"status":{"controlPlaneTopology":"HighlyAvailable"}}`}
			responses[paths["vwh"]] = mockResponse{body: tc.webhooks}
			responses[paths["catalogSource"]] = mockResponse{body: failingNightlyCatalog}
			responses["/api/v1/namespaces/"+rhoai.CatalogNS+"/pods"] = mockResponse{body: catalogPodsWaiting(t, tc.pod, "rhoai-catalog-dev-abcde")}
			c, cleanup := newMockClient(responses)
			defer cleanup()
			out := diagnostics.CheckPullSecretHealth(c)
			if len(out.Problems) != 1 {
				t.Fatalf("out %+v", out)
			}
			p := out.Problems[0]
			if p.ID != tc.wantID || !strings.HasPrefix(p.Description, tc.want) || !strings.Contains(p.Description, tc.fix) ||
				p.TechnicalCmd != rhoai.NodePullSecretCommand || !strings.Contains(p.Fix, "Check that the nodes can pull") {
				t.Fatalf("problem %+v", p)
			}
			if !strings.Contains(p.Fix, rhoai.ConsoleFormHint) || strings.Contains(p.Description, rhoai.ConsoleFormHint) ||
				!strings.HasSuffix(p.Fix, rhoai.NodeRolloutWait) || strings.Contains(p.Description, rhoai.NodeRolloutWait) {
				t.Fatalf("the console form hint and the wait belong in the fix, once: %+v", p)
			}
			if tc.wantID != "node-pull-login-rejected" {
				return
			}
			evidence := strings.Join(p.Evidence, "\n")
			if out.Check.Status != "fail" || p.Severity != "critical" ||
				!strings.Contains(evidence, "Catalog pod rhoai-catalog-dev-abcde: ErrImagePull (unauthorized) pulling quay.io/rhoai/rhoai-fbc-fragment:rhoai-3.4@sha256:abc") ||
				!strings.Contains(evidence, "Quay rejected robot "+observedRobot) ||
				!strings.Contains(evidence, "oc describe pod rhoai-catalog-dev-abcde -n "+rhoai.CatalogNS) ||
				strings.Contains(evidence, "invalid username/password") {
				t.Fatalf("out %+v", out)
			}
		})
	}
}

// An operator pod whose node Quay refused to log in: the problem says so
// first (no pull secret named: the pod's node and the control plane are
// not read there).
func TestOperatorPods_NodeLoginRejectedLeads(t *testing.T) {
	f, c := newFakeAPI(t)
	pod := makePod(rhoai.SubNS, "rhods-operator", "75bd6cd964", "abcde", time.Hour, waiting("manager", "ErrImagePull", observedRobotRejection, 0))
	pod["metadata"].(map[string]any)["creationTimestamp"] = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	f.obj("/api/v1/namespaces/"+rhoai.SubNS+"/pods", map[string]any{"items": []any{pod}})
	out := diagnostics.CheckOperatorPods(c)
	if len(out.Problems) != 1 || out.Problems[0].Description != loginLead+" The node cannot pull the container image. The evidence names the kind of error; the command below shows the registry's full answer." {
		t.Fatalf("out = %+v", out)
	}
}
