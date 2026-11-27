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
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/gitops"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/operator"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/registry"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
)

// observedRobotRejection is the kubelet's waiting message of the catalog pod
// on a ROSA Classic cluster (2026-11-27) whose openshift-config/pull-secret
// held an old token of the robot: CRI-O's containers/image error around
// Quay's answer, digest and tag filled in.
const observedRobotRejection = "[unable to pull image or OCI artifact: pull image err: initializing source docker://quay.io/rhoai/rhoai-fbc-fragment:rhoai-3.4@sha256:2f0a5c1d9e8b7a6f5e4d3c2b1a0f9e8d7c6b5a4f3e2d1c0b9a8f7e6d5c4b3a29: " +
	"unable to retrieve auth token: invalid username/password: unauthorized: Could not find robot with username: rhoai+testops_rhoai_readonly_bot and supplied password.; " +
	"artifact err: get manifest: build image source: reading manifest sha256:2f0a5c1d9e8b7a6f5e4d3c2b1a0f9e8d7c6b5a4f3e2d1c0b9a8f7e6d5c4b3a29 in quay.io/rhoai/rhoai-fbc-fragment: unauthorized: access to the requested resource is not authorized]"

const (
	observedRobot = "rhoai+testops_rhoai_readonly_bot"
	loginLead     = "The cluster's nodes could not log in to quay.io/rhoai: Quay rejected the login of robot " + observedRobot + " in the nodes' pull secret"
	savedWorks    = "The updater's own saved token works, so the nodes' copy is out of date or wrong: update the quay.io/rhoai entry with "
)

// catalogPodsWaiting is a catalog pod list whose container waits with
// ErrImagePull and message.
func catalogPodsWaiting(t *testing.T, message string) string {
	t.Helper()
	body, err := json.Marshal(map[string]any{"items": []any{map[string]any{"status": map[string]any{"containerStatuses": []any{
		map[string]any{"state": map[string]any{"waiting": map[string]any{"reason": "ErrImagePull", "message": message}}},
	}}}}})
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

func TestQuayLoginRejected(t *testing.T) {
	for _, tc := range []struct {
		name, detail, robot string
		rejected            bool
	}{
		{"the observed robot rejection", observedRobotRejection, observedRobot, true},
		{"containers/image wording without Quay's robot text", "initializing source docker://quay.io/rhoai/rhoai-fbc-fragment:rhoai-3.6: unable to retrieve auth token: invalid username/password: unauthorized: Invalid Username or Password", "", true},
		{"Quay's robot text alone", "reading manifest rhoai-3.6 in quay.io/rhoai/rhoai-fbc-fragment: Could not find robot with username: org.name+ci_bot and supplied password.", "org.name+ci_bot", true},
		{"no access, no rejected login", "reading manifest rhoai-3.6 in quay.io/rhoai/rhoai-fbc-fragment: unauthorized: access to the requested resource is not authorized", "", false},
		{"a missing image", "reading manifest rhoai-9.9 in quay.io/rhoai/rhoai-fbc-fragment: manifest unknown", "", false},
		{"another registry", "initializing source docker://registry.example.com/team/image:1: unable to retrieve auth token: invalid username/password: unauthorized", "", false},
		{"a short message without the image", "unauthorized: access to the requested resource is not authorized", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			robot, rejected := rhoai.QuayLoginRejected(tc.detail)
			if robot != tc.robot || rejected != tc.rejected {
				t.Fatalf("got (%q, %v), want (%q, %v)", robot, rejected, tc.robot, tc.rejected)
			}
		})
	}
}

func TestNodeLoginRejected(t *testing.T) {
	const clusterSecret = " (openshift-config/pull-secret)."
	for _, tc := range []struct {
		name, robot, controlPlane string
		savedWorks                bool
		want                      string
	}{
		{"ROSA Classic, saved token works", observedRobot, rhoai.ControlPlaneManaged, true,
			loginLead + clusterSecret + " " + savedWorks + "the command under Pull secret in the cluster setup (Status page), then click Check that the nodes can pull. " + rhoai.NodeRolloutWait},
		{"self-managed, saved token works", observedRobot, rhoai.ControlPlaneSelfManaged, true,
			loginLead + clusterSecret + " " + savedWorks + "Add to the nodes' pull secret under Pull secret in the cluster setup (Status page), or with the command there, then click Check that the nodes can pull. " + rhoai.NodeRolloutWait},
		{"ROSA Classic, saved token not known to work", observedRobot, rhoai.ControlPlaneManaged, false, loginLead + clusterSecret},
		{"hosted control plane", observedRobot, rhoai.ControlPlaneHosted, true, loginLead + "."},
		{"control plane not known", observedRobot, "", true, loginLead + "."},
		{"no robot named", "", rhoai.ControlPlaneSelfManaged, false, "The cluster's nodes could not log in to quay.io/rhoai: Quay rejected the login in the nodes' pull secret" + clusterSecret},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := rhoai.NodeLoginRejected(tc.robot, tc.controlPlane, tc.savedWorks); got != tc.want {
				t.Fatalf("got  %q\nwant %q", got, tc.want)
			}
		})
	}
}

// Update on the observed cluster: the plain explanation comes first, then
// the full message as before.
func TestUpdateStream_NodeLoginRejectedLeads(t *testing.T) {
	for _, tc := range []struct {
		name    string
		setup   func(f *fakeOLM)
		want    string
		details string
	}{
		{"ROSA Classic (observed)", redHatManaged,
			loginLead + " (openshift-config/pull-secret). " + savedWorks + "the command under Pull secret in the cluster setup (Status page), then click Check that the nodes can pull. " + rhoai.NodeRolloutWait,
			"This cluster is run by Red Hat (ROSA Classic or OpenShift Dedicated)"},
		{"self-managed", func(f *fakeOLM) { f.topology = "HighlyAvailable" },
			loginLead + " (openshift-config/pull-secret). " + savedWorks + "Add to the nodes' pull secret under Pull secret in the cluster setup (Status page), or with the command there, then click Check that the nodes can pull. " + rhoai.NodeRolloutWait,
			"This cluster is self-managed"},
		{"hosted control plane", func(f *fakeOLM) { f.topology = "External" }, loginLead + ".", "(Setup step 1)"},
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
			details := "Replacement catalog validation failed: the catalog image " + testNightlyImage + " cannot be pulled (ErrImagePull: " + observedRobotRejection + "). "
			if !strings.HasPrefix(result.Message, tc.want+" "+details) || !strings.Contains(result.Message, tc.details) ||
				!strings.HasSuffix(result.Message, "Nothing was changed.") {
				t.Fatalf("message %q", result.Message)
			}
			// The console form hint and the wait after a fix once each; none on a hosted control plane.
			for _, s := range []string{rhoai.ConsoleFormHint, rhoai.NodeRolloutWait} {
				if n, want := strings.Count(result.Message, s), map[bool]int{true: 0, false: 1}[tc.name == "hosted control plane"]; n != want {
					t.Fatalf("%q %d times, want %d: %q", s, n, want, result.Message)
				}
			}
			if strings.Contains(strings.ToLower(result.Message), "pass:") || strings.Contains(result.Message, "user:pass") {
				t.Fatalf("message holds a credential: %q", result.Message)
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

// Check that the nodes can pull says the same; when Quay does not accept
// the updater's own token either, it does not claim that it works.
func TestCheckNodePull_NodeLoginRejected(t *testing.T) {
	for _, tc := range []struct {
		name       string
		savedValid bool
		want       string
	}{
		{"saved token works", true, loginLead + " (openshift-config/pull-secret). " + savedWorks},
		{"saved token rejected too", false, loginLead + " (openshift-config/pull-secret). The catalog image "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.savedValid {
				t.Cleanup(registry.SetVerifyQuayCredentialsForTest(func(string) error {
					return &registry.QuayAuthError{StatusCode: 401, Body: "unauthorized"}
				}))
			}
			f := newFakeOLM(t)
			redHatManaged(f)
			f.verifyState = "TRANSIENT_FAILURE"
			f.gitOpsPods = false
			f.catalogPods = catalogPodsWaiting(t, observedRobotRejection)
			result, err := CheckNodePull(f.client(context.Background()), nodeCheckImage)
			if err != nil || result.Success || result.ErrorCode != "catalog_image_pull" {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			// The check's own pull can get the old answer while the kubelet keeps the old login.
			if !strings.Contains(result.Message, rhoai.NodeRolloutWait+" This check can still get the old answer during those minutes. ") ||
				strings.Count(result.Message, rhoai.NodeRolloutWait) != 1 {
				t.Fatalf("message %q", result.Message)
			}
			if !strings.HasPrefix(result.Message, tc.want) || !strings.Contains(result.Message, "cannot be pulled (ErrImagePull: "+observedRobotRejection+")") ||
				strings.Contains(result.Message, "saved token works") != tc.savedValid {
				t.Fatalf("message %q", result.Message)
			}
			verificationCatalogWrites(t, f)
		})
	}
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
	if !strings.HasPrefix(msg, loginLead+". The catalog image ") || !strings.Contains(msg, "which Git or ACM manage here") {
		t.Fatalf("message %q", msg)
	}
	for _, r := range f.requests {
		if r.Path == infrastructurePath || strings.Contains(r.Path, "/secrets/") {
			t.Fatalf("the gitops profile read %s", r.Path)
		}
	}
}

// The Diagnostics "Pull secret" check reads the failing nightly catalog's
// pod: when Quay rejected the nodes' login, it says so in the same words.
// Any other pull failure keeps the check's "not known" problem.
func TestDiagnostics_PullSecretNodeLoginRejected(t *testing.T) {
	failing := `{"metadata":{"name":"` + rhoai.CatalogName + `"},"spec":{"image":"quay.io/rhoai/rhoai-fbc-fragment:rhoai-3.4@sha256:abc"},"status":{"connectionState":{"lastObservedState":"TRANSIENT_FAILURE"}}}`
	for _, tc := range []struct {
		name     string
		webhooks string // validating webhook configurations
		pod      string // the catalog pod's waiting message
		wantID   string
		want     string
	}{
		{"ROSA Classic, robot rejected", managedWebhooks.body, observedRobotRejection, "node-pull-login-rejected",
			loginLead + " (openshift-config/pull-secret). " + savedWorks + "the command under Pull secret in the cluster setup (Status page), then click Check that the nodes can pull. Red Hat runs this cluster"},
		{"self-managed, robot rejected", buildEmptyWebhookList(), observedRobotRejection, "node-pull-login-rejected",
			loginLead + " (openshift-config/pull-secret). " + savedWorks + "Add to the nodes' pull secret under Pull secret in the cluster setup (Status page), or with the command there, then click Check that the nodes can pull. This cluster is self-managed"},
		{"self-managed, no access", buildEmptyWebhookList(), "reading manifest rhoai-3.4 in quay.io/rhoai/rhoai-fbc-fragment: unauthorized: access to the requested resource is not authorized", "node-pull-secret-unchecked",
			"This cluster is self-managed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			responses := buildAllHealthyResponses()
			paths := diagnosticPaths()
			responses[infrastructurePath] = mockResponse{body: `{"status":{"controlPlaneTopology":"HighlyAvailable"}}`}
			responses[paths["vwh"]] = mockResponse{body: tc.webhooks}
			responses[paths["catalogSource"]] = mockResponse{body: failing}
			responses["/api/v1/namespaces/"+rhoai.CatalogNS+"/pods"] = mockResponse{body: catalogPodsWaiting(t, tc.pod)}
			c, cleanup := newMockClient(responses)
			defer cleanup()
			out := diagnostics.CheckPullSecretHealth(c)
			if len(out.Problems) != 1 {
				t.Fatalf("out %+v", out)
			}
			p := out.Problems[0]
			if p.ID != tc.wantID || !strings.HasPrefix(p.Description, tc.want) || p.TechnicalCmd != rhoai.NodePullSecretCommand ||
				!strings.Contains(p.Fix, "Check that the nodes can pull") {
				t.Fatalf("problem %+v", p)
			}
			if !strings.Contains(p.Fix, rhoai.ConsoleFormHint) || strings.Contains(p.Description, rhoai.ConsoleFormHint) ||
				!strings.HasSuffix(p.Fix, rhoai.NodeRolloutWait) || strings.Contains(p.Description, rhoai.NodeRolloutWait) {
				t.Fatalf("the console form hint and the wait belong in the fix, once: %+v", p)
			}
			if tc.wantID == "node-pull-login-rejected" && (out.Check.Status != "fail" || p.Severity != "critical" ||
				!strings.Contains(strings.Join(p.Evidence, "\n"), "Could not find robot with username: "+observedRobot)) {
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
	if len(out.Problems) != 1 || out.Problems[0].Description != loginLead+". The node cannot pull the container image. The message below is the registry's answer." {
		t.Fatalf("out = %+v", out)
	}
}
