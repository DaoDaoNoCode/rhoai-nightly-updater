package dsc

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"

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

// componentUser is one object on the cluster that uses a component.
type componentUser struct {
	text     string
	deleting bool
	// holdsModule: the component's module operator keeps the finalizer of
	// its module CR while this object exists, so removing the module (set
	// to Removed, or torn down by a hard reset) hangs until it is gone.
	// An object being deleted holds it too until it is gone.
	holdsModule bool
}

// moduleHoldHint says what to do about users that hold a component's
// module (componentUser.holdsModule).
var moduleHoldHint = map[string]string{
	"mlflowoperator": "delete MLflow first (Environment page)",
	"kserve":         "delete those models first",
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
		if err != nil && !errors.Is(err, serving.ErrLLMISvcAPIMissing) {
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
		// ModelExpressServers that carry its auth-delegator finalizer,
		// which this tool does not read.
		for _, m := range models {
			add(m.Metadata, "LLMInferenceService", true)
		}
		body, found, err := c.GetOptional(rhoai.ClusterPath("serving.kserve.io/v1beta1", "inferenceservices", ""))
		if err != nil {
			return nil, fmt.Errorf("list InferenceServices: %w", err)
		}
		if found {
			var list struct {
				Items []struct {
					Metadata kube.ObjectMeta `json:"metadata"`
				} `json:"items"`
			}
			if err := json.Unmarshal(body, &list); err != nil {
				return nil, fmt.Errorf("parse InferenceServices: %w", err)
			}
			for _, it := range list.Items {
				add(it.Metadata, "InferenceService", false)
			}
		}
	case "ogx", "llamastackoperator", "dashboard":
		// The playground's servers (the dashboard serves their gen-ai API).
		read, err := rhoai.ListServed(c, "ogx.io", "/apis/ogx.io/%s/ogxservers", nil, []string{"v1beta1"})
		if err != nil {
			return nil, fmt.Errorf("list OGXServers: %w", err)
		}
		if read.Body != nil {
			var list struct {
				Items []struct {
					Metadata kube.ObjectMeta `json:"metadata"`
				} `json:"items"`
			}
			if err := json.Unmarshal(read.Body, &list); err != nil {
				return nil, fmt.Errorf("parse OGXServers: %w", err)
			}
			for _, it := range list.Items {
				add(it.Metadata, "playground server", false)
			}
		}
	default:
		return nil, fmt.Errorf("component %s is not one this tool turns on", key)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].text < out[j].text })
	return out, nil
}
