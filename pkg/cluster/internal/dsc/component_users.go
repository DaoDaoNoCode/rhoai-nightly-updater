package dsc

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/mlflow"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/serving"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/storage"
)

// ComponentUsers names what on the cluster still uses a component (objects
// being deleted do not count). A read that fails is returned: the caller
// keeps the component on (fail closed).
func ComponentUsers(c *kube.Client, key string) ([]string, error) {
	users, err := componentUsers(c, key)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, u := range users {
		if !u.deleting {
			out = append(out, u.text)
		}
	}
	return out, nil
}

// RemovalUsers names what keeps a component from being set to Removed:
// what ComponentUsers names, and what holds its module CR's finalizer
// (componentUser.holdsModule) even while it is being deleted, as the module
// waits for it until it is gone. A read that fails is returned (fail
// closed).
func RemovalUsers(c *kube.Client, key string) ([]string, error) {
	users, err := componentUsers(c, key)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, u := range users {
		switch {
		case u.stuck:
			out = append(out, u.text+" "+stuckNote)
		case u.holdsModule && u.deleting:
			out = append(out, u.text+" (being deleted)")
		case !u.deleting:
			out = append(out, u.text)
		}
	}
	return out, nil
}

// componentUser is one object on the cluster that uses a component.
type componentUser struct {
	text     string
	deleting bool
	// holdsModule: the component's module operator keeps the finalizer of
	// its module CR while this object exists, so removing the module (set
	// to Removed, or torn down by a hard reset) hangs until it is gone.
	// An object being deleted holds it too until it is gone.
	holdsModule bool
	// stuck: a ModelExpressServer being deleted that still has the
	// auth-delegator finalizer (stuckNote).
	stuck bool
}

// stuckNote words a ModelExpressServer that is being deleted but keeps
// its finalizer, which the module waits for.
const stuckNote = "(stuck terminating: its " + modelExpressFinalizer + " finalizer is still set, which the ModelExpress operator removes)"

// moduleHoldHint says what to do about users that hold a component's
// module (componentUser.holdsModule).
var moduleHoldHint = map[string]string{
	"mlflowoperator": "delete MLflow first (Environment page)",
	"kserve":         "delete those models first",
}

// holdText words a user that holds a module for a removal block.
func (u componentUser) holdText() string {
	if u.stuck {
		return u.text + " " + stuckNote
	}
	if u.deleting {
		return u.text + " (being deleted; wait until it is gone)"
	}
	return u.text
}

// holdReason is the block of a component whose module the users holds hold.
func holdReason(component string, holds []string) string {
	hint := moduleHoldHint[component]
	if component == "kserve" {
		servers := 0
		for _, h := range holds {
			if strings.HasPrefix(h, modelExpressKind+" ") {
				servers++
			}
		}
		switch {
		case servers == len(holds):
			hint = "delete those ModelExpressServers first"
		case servers > 0:
			hint = "delete those models and ModelExpressServers first"
		}
	}
	return fmt.Sprintf("in use by %s, so its removal would hang; %s", strings.Join(holds, ", "), hint)
}

// moduleHoldBlocker is why component's module CR could not finish
// deleting now: what holds its finalizer (componentUser.holdsModule), or a
// read that failed (fail closed). "" when nothing holds it, or when the
// tool knows nothing that holds this component's module.
func moduleHoldBlocker(c *kube.Client, component string) string {
	if moduleHoldHint[component] == "" {
		return ""
	}
	users, err := componentUsers(c, component)
	if err != nil {
		return fmt.Sprintf("could not check what still uses %s: %v.%s", component, err, kube.TemplateHint(err))
	}
	var holds []string
	for _, u := range users {
		if u.holdsModule {
			holds = append(holds, u.holdText())
		}
	}
	if len(holds) == 0 {
		return ""
	}
	return holdReason(component, holds)
}

// llmISvcAPIServed says, from discovery (readable by every authenticated
// user), whether serving.kserve.io/v1alpha2 serves llminferenceservices: a
// 404 on the collection means "not installed" only when discovery agrees.
func llmISvcAPIServed(c *kube.Client) (bool, error) {
	body, found, err := c.GetOptional("/apis/serving.kserve.io/v1alpha2")
	if err != nil || !found {
		return false, err
	}
	var doc struct {
		Resources []struct {
			Name string `json:"name"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return false, fmt.Errorf("parse serving.kserve.io/v1alpha2 discovery: %w", err)
	}
	for _, r := range doc.Resources {
		if r.Name == "llminferenceservices" {
			return true, nil
		}
	}
	return false, nil
}

// The ModelExpressServers the Kserve module's teardown waits for.
// Evidence, red-hat-data-services/kserve rhoai-3.7-ea.1 (e6033523):
// kserve-module/pkg/kservemodule/reconciler.go:195-211, Reconcile of a
// Kserve CR being deleted keeps its finalizer (Degraded, DeletionBlocked)
// while any component's removalBlockers names something, for every
// component whatever its managementState; modelexpress.go:13-38,
// modelExpressRemovalBlockers lists every ModelExpressServer
// (modelexpress.opendatahub.io/v1alpha1, namespaced:
// prefetched-manifests-rhoai/modelexpress/crd) and names each one that
// carries the modelexpress.opendatahub.io/auth-delegator finalizer, being
// deleted or not; an API that is not served (NoMatch) names none.
const (
	modelExpressGroup     = "modelexpress.opendatahub.io"
	modelExpressKind      = "ModelExpressServer"
	modelExpressFinalizer = "modelexpress.opendatahub.io/auth-delegator"
)

// mesMeta is the part of a ModelExpressServer the holder check decodes:
// its name, namespace, deletionTimestamp and finalizers, and
// spec.security.mode. Nothing else (no other spec field, no labels,
// annotations or managedFields): the spec can hold a Redis URL with
// credentials, and a client-side applied object's
// kubectl.kubernetes.io/last-applied-configuration annotation carries the
// whole spec. The list is read with the signed-in admin's token, and this
// decode drops the rest of each object right after the read.
type mesMeta struct {
	Name              string   `json:"name"`
	Namespace         string   `json:"namespace"`
	DeletionTimestamp string   `json:"deletionTimestamp"`
	Finalizers        []string `json:"finalizers"`
	// SecurityMode is spec.security.mode (decoded from mesItem).
	SecurityMode string `json:"-"`
}

// mesItem is one list item as decoded: metadata and spec.security.mode
// only. CRD modelexpressservers.modelexpress.opendatahub.io
// (red-hat-data-services/kserve rhoai-3.7 d0ff8ca1,
// kserve-module/prefetched-manifests-rhoai/modelexpress/crd, lines
// 1360-1399): spec.security.mode, enum disabled | enforce, default
// disabled.
type mesItem struct {
	Metadata mesMeta `json:"metadata"`
	Spec     struct {
		Security *struct {
			Mode string `json:"mode"`
		} `json:"security"`
	} `json:"spec"`
}

// mesSignInEnded is a read the API server refused because the signed-in
// user's token is no longer accepted (401). Its text says that the holder
// check could not complete and to sign in again: not the generic "the
// operation stopped", as Diagnostics goes on. It unwraps to the API error,
// so a change still reports sign_in_ended.
type mesSignInEnded struct{ err error }

func (e mesSignInEnded) Error() string {
	return "the check for ModelExpressServers that hold kserve could not complete: your OpenShift sign-in is no longer accepted (it expired or was revoked); log out of the updater, log in again and retry"
}
func (e mesSignInEnded) Unwrap() error { return e.err }

// mesReadError is a failed read of the ModelExpressServer check. Its text
// names what failed and only the HTTP status or category
// (kube.FactReadProblem), never the API server's message, which the plan
// and the change show as is (a 403's message names the user). It unwraps
// to the API error for classification (TemplateHint, error codes).
type mesReadError struct {
	msg string
	err error
}

func (e mesReadError) Error() string { return e.msg }
func (e mesReadError) Unwrap() error { return e.err }

// mesReadErr wraps a failed read of the ModelExpressServer check.
func mesReadErr(err error, format string, args ...any) error {
	var ke *kube.K8sError
	if errors.As(err, &ke) && ke.User && ke.Status == 401 {
		return mesSignInEnded{err: err}
	}
	return mesReadError{msg: fmt.Sprintf(format, args...) + " (" + kube.FactReadProblem(err) + ")", err: err}
}

// listModelExpressServers lists every ModelExpressServer's metadata at the
// versions discovery serves. Call it with the signed-in user's client
// only (componentUsers): the ServiceAccount is granted no read of them, so
// a leaked ServiceAccount token reads no spec. A group discovery does not serve has none (nil, nil).
// A list that answers 404 at a served version counts as "not there" only
// when that version's discovery document is read and does not list
// modelexpressservers; when every served version is confirmed so, there
// are none. A discovery or list that fails, an unusable version, or a 404
// at a version that advertises the resource (or whose document cannot be
// read) is an error (fail closed).
func listModelExpressServers(c *kube.Client) ([]mesMeta, error) {
	body, found, err := c.GetOptional("/apis/" + modelExpressGroup)
	switch {
	case err != nil:
		return nil, mesReadErr(err, "list ModelExpressServers: discovery of %s failed", modelExpressGroup)
	case !found:
		return nil, nil
	}
	versions := rhoai.ParseGroupVersions(body)
	if len(versions) == 0 {
		return nil, fmt.Errorf("list ModelExpressServers: discovery of %s names no version", modelExpressGroup)
	}
	for _, v := range versions {
		if !rhoai.KubeVersionPattern.MatchString(v) {
			return nil, fmt.Errorf("list ModelExpressServers: discovery of %s names an unusable version", modelExpressGroup)
		}
		var list struct {
			Kind  string      `json:"kind"`
			Items *[]*mesItem `json:"items"`
		}
		err := c.GetInto(rhoai.ClusterPath(modelExpressGroup+"/"+v, "modelexpressservers", ""), &list)
		switch {
		case kube.IsK8sNotFound(err):
			if absent, derr := modelExpressServersAbsentAt(c, v); derr != nil {
				return nil, derr
			} else if !absent {
				return nil, fmt.Errorf("list ModelExpressServers: %s/%s answered 404 although discovery lists modelexpressservers", modelExpressGroup, v)
			}
			continue
		case kube.IsDecodeError(err):
			return nil, fmt.Errorf("parse ModelExpressServers: %w", err)
		case err != nil:
			return nil, mesReadErr(err, "list ModelExpressServers")
		case len(list.Kind) <= len("List") || !strings.HasSuffix(list.Kind, "List"):
			return nil, errors.New("parse ModelExpressServers: the answer is not a list")
		case list.Items == nil:
			return nil, errors.New("parse ModelExpressServers: the answer has no items")
		}
		out := make([]mesMeta, 0, len(*list.Items))
		for _, it := range *list.Items {
			// A namespaced object always has both; an item without them
			// (or null) is not one the check can judge.
			if it == nil || it.Metadata.Name == "" || it.Metadata.Namespace == "" {
				return nil, errors.New("parse ModelExpressServers: an item has no name or namespace")
			}
			m := it.Metadata
			if it.Spec.Security != nil {
				m.SecurityMode = it.Spec.Security.Mode
			}
			out = append(out, m)
		}
		return out, nil
	}
	// Every served version's discovery confirms it has no such resource.
	return nil, nil
}

// modelExpressServersAbsentAt reads the discovery document of one served
// version (readable by every authenticated user): absent is true when it
// does not list modelexpressservers. A document that cannot be read or
// parsed is an error, as is a 404 for a version the group document lists.
func modelExpressServersAbsentAt(c *kube.Client, version string) (bool, error) {
	path := "/apis/" + modelExpressGroup + "/" + version
	body, found, err := c.GetOptional(path)
	switch {
	case err != nil:
		return false, mesReadErr(err, "list ModelExpressServers: the collection answered 404 and discovery of %s failed", path)
	case !found:
		return false, fmt.Errorf("list ModelExpressServers: the collection answered 404 and discovery of %s cannot tell whether it is served", path)
	}
	// Absence counts only from a well-formed APIResourceList for exactly
	// this group/version whose entries all have names; anything else
	// cannot show that the resource is not served.
	var doc struct {
		Kind         string `json:"kind"`
		APIVersion   string `json:"apiVersion"`
		GroupVersion string `json:"groupVersion"`
		Resources    *[]struct {
			Name string `json:"name"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(body, &doc); err != nil || doc.Kind != "APIResourceList" || doc.APIVersion != "v1" || doc.GroupVersion != modelExpressGroup+"/"+version || doc.Resources == nil {
		return false, fmt.Errorf("list ModelExpressServers: the collection answered 404 and discovery of %s is not this version's resource list", path)
	}
	for _, r := range *doc.Resources {
		switch r.Name {
		case "":
			return false, fmt.Errorf("list ModelExpressServers: the collection answered 404 and discovery of %s has a resource without a name", path)
		case "modelexpressservers":
			return false, nil
		}
	}
	return true, nil
}

// itemsList is a list answer whose items must be present: an answer without
// them is not an empty list (it would read as "nothing uses it").
type itemsList struct {
	Items *[]struct {
		Metadata kube.ObjectMeta `json:"metadata"`
	} `json:"items"`
}

func parseItems(body []byte, what string) ([]kube.ObjectMeta, error) {
	var list itemsList
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("parse %s: %w", what, err)
	}
	if list.Items == nil {
		return nil, fmt.Errorf("parse %s: the answer has no items", what)
	}
	out := make([]kube.ObjectMeta, 0, len(*list.Items))
	for _, it := range *list.Items {
		out = append(out, it.Metadata)
	}
	return out, nil
}

// componentUsers lists what uses a component, objects being deleted
// included (marked), sorted by text.
func componentUsers(c *kube.Client, key string) ([]componentUser, error) {
	var out []componentUser
	add := func(meta kube.ObjectMeta, kind string, holdsModule bool) {
		out = append(out, componentUser{text: fmt.Sprintf("%s %s/%s", kind, meta.Namespace, meta.Name), deleting: meta.DeletionTimestamp != "", holdsModule: holdsModule})
	}
	switch key {
	case "aipipelines", "datasciencepipelines":
		dspas, err := storage.ListDSPAs(c, "")
		if errors.Is(err, storage.ErrDSPACRDMissing) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		for _, d := range dspas {
			add(d.Meta, "pipeline server", false)
		}
	case "mlflowoperator":
		// A get of the MLflow CR named mlflow, not a list: the
		// ServiceAccount may get that one and list none
		// (deploy/template.yaml), and a list would be a new RBAC request.
		// The get sees every MLflow there can be: the CRD is cluster-scoped
		// and admits no other name (red-hat-data-services/mlflow-operator
		// api/v1/mlflow_types.go, rhoai-3.4 to rhoai-3.7 and main:
		// +kubebuilder:resource:scope=Cluster and the XValidation rule
		// self.metadata.name == 'mlflow').
		cr, err := mlflow.ReadCR(c)
		if kube.IsK8sNotFound(err) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read the MLflow CR: %w", err)
		}
		// The MLflowOperator CR's finalizer waits until no MLflow CR exists
		// (mlflow-operator internal/controller/mlflowoperator_controller.go:
		// it lists every MLflow, being deleted or not, and keeps the
		// finalizer while the list is not empty).
		out = append(out, componentUser{text: "MLflow " + cr.Metadata.Name, deleting: cr.Metadata.DeletionTimestamp != "", holdsModule: true})
	case "kserve":
		models, err := serving.ListLLMInferenceServices(c)
		if errors.Is(err, serving.ErrLLMISvcAPIMissing) {
			// A 404 on the collection: not installed only when discovery
			// does not serve it either (fail closed).
			served, derr := llmISvcAPIServed(c)
			switch {
			case derr != nil:
				return nil, fmt.Errorf("list LLMInferenceServices: the collection answered 404 and discovery failed: %w", derr)
			case served:
				return nil, errors.New("list LLMInferenceServices: the collection answered 404 although discovery serves it")
			}
			err = nil
		}
		if err != nil {
			return nil, err
		}
		// Every LLMInferenceService holds the Kserve module CR's finalizer
		// (kserve-module.opendatahub.io/finalizer). Evidence, the kserve
		// repository (red-hat-data-services rhoai-3.7 d0ff8ca, opendatahub-io
		// master ddb1c88): kserve-module/pkg/kservemodule/reconciler.go
		// Reconcile keeps the finalizer, with Degraded=True reason
		// DeletionBlocked, while cleanupLLMISVCConfigsOnDelete
		// (llmisvcconfig_cleanup.go) finds a well-known
		// LLMInferenceServiceConfig of the applications namespace (annotation
		// serving.kserve.io/well-known-config) that status.referencedBy shows
		// in use; and pkg/controller/v1alpha2/llmisvc/llmisvcconfig_controller.go
		// referencingServices counts a well-known default config in the
		// KServe namespace as referenced by every LLMInferenceService in the
		// cluster, being deleted or not. Seen live on RHOAI 3.7.0-ea.1
		// (2026-11-27): one LLMInferenceService kept Kserve default-kserve
		// deleting for the whole hard reset. The tool counts the
		// LLMInferenceServices themselves, which it already lists, rather
		// than the configs' status. The same Reconcile also waits for
		// ModelExpressServers (listModelExpressServers).
		for _, m := range models {
			add(m.Metadata, "LLMInferenceService", true)
		}
		// A ModelExpressServer holds the module exactly when it carries
		// the auth-delegator finalizer, running or being deleted (stuck),
		// as the module checks (modelexpress.go:33-37). The ModelExpress
		// operator sets that finalizer only on a server whose
		// spec.security.mode is enforce (the CRD default is disabled):
		// red-hat-data-services/modelexpress rhoai-3.7
		// operator/src/rbac.rs:62-69 renders the auth-delegator binding
		// only then, and controller.rs:337-357 sets the finalizer with the
		// binding and removes it without one. A running server whose
		// spec.security.mode is enforce counts before the operator has
		// added the finalizer too (it is about to), so a removal does not
		// race that reconcile. Any other server without the finalizer, and
		// one being deleted without it, does not hold the module.
		// Read with the signed-in cluster-admin's own token only (the
		// plan's withAdminRead, Diagnostics and every change carry it); with
		// none the check cannot tell, and blocks.
		u := c.SignedInUser()
		if u == nil {
			return nil, errors.New("ModelExpressServers are read with your own sign-in, and this request has none, so the tool cannot tell whether one holds kserve")
		}
		servers, err := listModelExpressServers(u)
		if err != nil {
			return nil, err
		}
		for _, m := range servers {
			deleting := m.DeletionTimestamp != ""
			finalizer := slices.Contains(m.Finalizers, modelExpressFinalizer)
			if !finalizer && (deleting || m.SecurityMode != "enforce") {
				continue
			}
			out = append(out, componentUser{text: modelExpressKind + " " + m.Namespace + "/" + m.Name, deleting: deleting, stuck: deleting, holdsModule: true})
		}
		body, found, err := c.GetOptional(rhoai.ClusterPath("serving.kserve.io/v1beta1", "inferenceservices", ""))
		if err != nil {
			return nil, fmt.Errorf("list InferenceServices: %w", err)
		}
		if found {
			metas, err := parseItems(body, "InferenceServices")
			if err != nil {
				return nil, err
			}
			for _, m := range metas {
				add(m, "InferenceService", false)
			}
		}
	case "ogx", "llamastackoperator", "dashboard":
		// The playground's servers (the dashboard serves their gen-ai API).
		read, err := rhoai.ListServed(c, "ogx.io", "/apis/ogx.io/%s/ogxservers", nil, []string{"v1beta1"})
		if err != nil {
			return nil, fmt.Errorf("list OGXServers: %w", err)
		}
		if read.Body != nil {
			metas, err := parseItems(read.Body, "OGXServers")
			if err != nil {
				return nil, err
			}
			for _, m := range metas {
				add(m, "playground server", false)
			}
		}
	default:
		return nil, fmt.Errorf("component %s is not one this tool turns on", key)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].text < out[j].text })
	return out, nil
}
