package serving

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/envkit"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/record"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// Models: a small CPU model served by KServe's LLMInferenceService in a
// data science project, shaped as the RHOAI 3.6 dashboard's deployment
// wizard writes one (odh-dashboard packages/llmd-serving deploy.ts,
// model.ts), so the dashboard lists it and its Gen AI playground can use
// it. Nothing release-specific is in this file: the CPU preset is found
// through the controller's LLM_INFERENCE_SERVICE_CONFIG_PREFIX, its image
// through the preset, and the released image through Red Hat's catalog.
//
// The gateway's AuthPolicy accepts any token whose user may "get" the
// model. Each model also gets the dashboard's token authentication (a
// ServiceAccount that may get only it, and its token; models_token.go), so
// the dashboard lists a token and its Edit keeps authentication on.
const (
	llmisvcAPIVersion      = "serving.kserve.io/v1alpha2"
	llmisvcGroup           = "serving.kserve.io"
	llmisvcControllerName  = "llmisvc-controller-manager"
	llmisvcConfigPrefixEnv = "LLM_INFERENCE_SERVICE_CONFIG_PREFIX"
	// cpuPresetSuffix follows the prefix in the CPU preset's name
	// (<prefix>config-llm-template-cpu; kserve config/overlays/odh/accelerators).
	cpuPresetSuffix = "config-llm-template-cpu"
	// The image annotations record which image a model runs when this tool
	// set one (no annotation: the preset's own).
	ModelImageSourceAnnotation  = "rhoai-nightly-updater/runtime-image-source"
	ModelImageVersionAnnotation = "rhoai-nightly-updater/runtime-image-version"
	LLMDependenciesCondition    = "KserveLLMInferenceServiceDependencies"
	// modelPodComponent is the label KServe puts on a model's workload pods
	// (with app.kubernetes.io/name=<model>); the dashboard selects them so.
	modelPodComponent = "llminferenceservice-workload"
)

var (
	// modelReadyTimeout bounds the wait for a new model: 188 s measured
	// cold on m5.4xlarge (image pull, model download, vLLM start). The
	// workload's own startupProbe gives up after 10 minutes.
	modelReadyTimeout = 10 * time.Minute
	modelPoll         = 5 * time.Second
	// modelDeleteTimeout bounds the wait for KServe's finalizer, which
	// deletes the model's Deployment, Service and HTTPRoute.
	modelDeleteTimeout = 2 * time.Minute
	modelDeletePoll    = 2 * time.Second
)

var ErrLLMISvcAPIMissing = errors.New("the LLMInferenceService API (serving.kserve.io) is not installed")

// CatalogModel is a model the Models feature sets up: what it is, and the
// resources it needs on CPU. CatalogModel.Args is VLLM_ADDITIONAL_ARGS.
type CatalogModel struct {
	types.CatalogModel
	// Threads is OMP_NUM_THREADS, the CPU count.
	Threads string
	// KVCacheGiB is VLLM_CPU_KVCACHE_SPACE: vLLM on CPU reserves this
	// much memory for its KV cache when it starts, whatever the load.
	KVCacheGiB string
	// EphemeralStorage is the main container's ephemeral-storage request,
	// about 1.5 times DownloadSize: with KServe's default model volume the
	// storage-initializer downloads into an emptyDir on the node's disk
	// (models_storage.go).
	EphemeralStorage string
}

// The catalog's model types.
const (
	ModelTypeChat      = "chat"
	ModelTypeEmbedding = "embedding"
)

// ModelCatalog: small models that run on CPU, ungated on Hugging Face,
// Apache-2.0, safetensors weights and no custom code, each pinned to a
// commit in KServe's hf://<org>/<repo>:<revision> form (kserve rhoai-3.6
// python/storage/kserve_storage/kserve_storage.py _download_hf:
// model_part.partition(":") gives snapshot_download its revision). The
// order is the page's: the models offered first, qwen35-0-8b the default
// (an empty Model in a new request), then the retired ones.
//
// A retired model (Retired) is no longer offered: no new setup, recipe
// run or project model action takes it (OfferedModelName). It stays in the
// catalog with exactly what it was set up with, because models of it are
// still on clusters: status, check, publish and unpublish, teardown, Clean
// up, the MaaS prune job, the playground and Diagnostics act on them as
// before (KnownModelName), and the publish check compares a model's spec with
// its entry. Records written by 5.0.0-alpha.4 or earlier name no model where they meant
// the default of their time, LegacyDefaultModel (LegacyEntry).
//
// Every model's arguments go to vLLM through VLLM_ADDITIONAL_ARGS, which
// the CPU preset expands inside eval "exec vllm serve ... ${VLLM_ADDITIONAL_ARGS} ..."
// (kserve rhoai-3.6 config/llmisvcconfig/config-llm-template.yaml), so
// shell quoting in them is honoured: Qwen3's JSON is one argument. No
// argument holds a space, quoted or not: the dashboard's Edit splits
// VLLM_ADDITIONAL_ARGS on spaces and writes the parts back joined by one
// (odh-dashboard rhoai-3.6 packages/llmd-serving/src/deployments/model.ts
// extractRuntimeArgs L147-159), and would list a spaced JSON as two.
//
// Every chat model ends its arguments with --enable-force-include-usage,
// so vLLM reports token usage in every response, streamed ones too. MaaS
// counts tokens from that usage: without the flag a streamed chat counts 0
// and token limits never trigger (models-as-a-service rhoai-3.6
// docs/content/configuration-and-management/quota-and-access-configuration.md
// "Model server must include usage data", which says to append it to
// VLLM_ADDITIONAL_ARGS; install/model-setup.md). It is set at setup, not
// at publish, because changing the env restarts the model. vLLM has the
// flag at v0.18.0 and v0.24.0 (vllm entrypoints/openai/cli_args.py
// FrontendArgs.enable_force_include_usage), and the CPU presets' images
// run a vLLM at least that new. The embedding models
// have none: an embeddings response is never streamed and always holds
// its usage (the same doc).
//
// Qwen3.5 (the qwen35 entries) needs vLLM 0.17 or later for its
// architecture (Qwen3_5ForConditionalGeneration) and, on CPU, Red Hat AI
// Inference 3.5.0 or later, whose release notes list Qwen 3.5 on CPU as
// fixed. Each checkpoint has a vision encoder; --language-model-only
// leaves it out. Its native context is 262144 tokens, more than the KV
// cache below holds, so vLLM would refuse to start without
// --max-model-len. Tool calls are Qwen3.5's XML form, parser qwen3_coder
// (the model cards). The cards say thinking is off by default in 0.8B and
// 2B and on in 4B, but with --reasoning-parser qwen3 the 2B model's whole
// answer came back in reasoning, content null (live, RHOAI 3.7.0-ea.1), so
// 2B and 4B both turn it off with --default-chat-template-kwargs, as Qwen3
// 1.7B did; a request turns it on with chat_template_kwargs
// {"enable_thinking": true}. The 0.8B model has no reasoning parser and
// answers in content. The 0.8B model can
// call tools, but its card rates it low there (BFCL-V4 25.3 against 43.6
// for 2B), so its entry does not offer tool calling (ToolCalling) and its
// use case says so; 2B is the tool-calling model.
//
// Memory (requests and limits below, in one place), measured live on
// RHOAI 3.6 with vLLM CPU 0.24 on 2026-11-18: the main container's memory
// (oc adm top pod --containers), idle after start with the KV cache
// already reserved. SmolLM2 3364Mi, Qwen2.5 5625Mi, Qwen3 11590Mi,
// Granite embedding 2375Mi. Each request is 0.5-0.7 GiB above that, each
// limit 1.7-2.7 GiB above it, for load. Qwen2.5 under load: 7.6 GiB with
// the preset's 4 GiB KV cache (cgroup memory.peak 7.73 GiB over four
// parallel 600-token chats), 5.8 GiB with the 2 GiB cache it has, which
// still holds over 100k tokens for it (24 layers x 2 KV heads x 64 x 2 x 2
// bytes = 12 KiB per token). SmolLM2, Qwen2.5 and Granite fit the
// dashboard's default hardware profile (up to 4 CPUs and 8 GiB on 3.6);
// Qwen3 fits none.
//
// The Qwen3.5 and Granite R2 sizes are PROVISIONAL: from a first live run
// on RHOAI 3.7.0-ea.1 (released vLLM CPU image, m5.4xlarge workers,
// 2026-11-30) with the threads and KV cache below, and re-measured at
// these sizes, which ran without restarts. Idle after start: Qwen3.5 0.8B
// 7.7 GiB, 2B 10.8 GiB, 4B 20.0 GiB, Granite R2 2.5 GiB. With an 8Gi limit
// the 0.8B model (and 2B at 14Gi) did not start: it found less memory free
// than its KV cache ("Available memory on node 0 (1.95/8.0 GiB) on kv
// cache allocation is less than requested memory for kv (2.0 GiB)").
// Granite R2 fits the dashboard's default hardware profile; the Qwen3.5
// models fit none, the 0.8B one included. Ready 210-492 s after the apply
// (0.8B), 257-477 s (2B), 479 s (4B, first download), 423 s (Granite R2),
// all within modelReadyTimeout; about 24 tokens took 5.9 s (0.8B), 8.4 s
// (2B) and 19.7 s (4B).
//
// DownloadSize is what the storage-initializer fetches at the pinned
// commit with storageIgnorePatterns applied (Hugging Face API file sizes).
var ModelCatalog = []CatalogModel{
	{
		Name: "smollm2-135m-instruct", DisplayName: "SmolLM2 135M Instruct (CPU)", URI: "hf://HuggingFaceTB/SmolLM2-135M-Instruct:12fd25f77366fa6b3b4b768ec3050bf629380bac",
		CPU: "2", MemoryRequest: "4Gi", Memory: "5Gi", Type: ModelTypeChat, UseCase: "Chat (smoke test)", DownloadSize: "270 MB",
		Description: "A very small chat model, for checking that model serving works. From Hugging Face (HuggingFaceTB/SmolLM2-135M-Instruct), served by vLLM on CPU. Set up by rhoai-nightly-updater.",
		Args:        "--max-model-len 4096 --enable-force-include-usage",
		Threads:     "2", KVCacheGiB: "1", EphemeralStorage: "400M",
	},
	{
		Name: "qwen35-0-8b", DisplayName: "Qwen3.5 0.8B (CPU)", URI: "hf://Qwen/Qwen3.5-0.8B:2fc06364715b967f1860aea9cf38778875588b17",
		CPU: "4", MemoryRequest: "8Gi", Memory: "10Gi", Type: ModelTypeChat, UseCase: "Chat, Basic tool calling", DownloadSize: "1.8 GB", Default: true,
		Description: "A small chat model. It can call tools, though not reliably: for tool calling and MCP, use Qwen3.5 2B. From Hugging Face (Qwen/Qwen3.5-0.8B), served by vLLM on CPU. Set up by rhoai-nightly-updater.",
		Args:        "--language-model-only --max-model-len 8192 --enable-auto-tool-choice --tool-call-parser qwen3_coder --enable-force-include-usage",
		Threads:     "4", KVCacheGiB: "2", EphemeralStorage: "2.7G",
	},
	{
		// Thinking is off (the user's choice, as for Qwen3 1.7B); a request
		// turns it on with chat_template_kwargs {"enable_thinking": true}.
		Name: "qwen35-2b", DisplayName: "Qwen3.5 2B (CPU, tool calling)", URI: "hf://Qwen/Qwen3.5-2B:15852e8c16360a2fea060d615a32b45270f8a8fc",
		CPU: "4", MemoryRequest: "14Gi", Memory: "16Gi", Type: ModelTypeChat, ToolCalling: true, UseCase: "Chat, Tool calling, Reasoning", DownloadSize: "4.6 GB",
		Description: "A chat model that can call tools, for tool calling and MCP; its reasoning (thinking) is off unless a request turns it on. From Hugging Face (Qwen/Qwen3.5-2B), served by vLLM on CPU. Set up by rhoai-nightly-updater.",
		Args:        `--language-model-only --max-model-len 8192 --enable-auto-tool-choice --tool-call-parser qwen3_coder --reasoning-parser qwen3 --default-chat-template-kwargs '{"enable_thinking":false}' --enable-force-include-usage`,
		Threads:     "4", KVCacheGiB: "2", EphemeralStorage: "6.9G",
	},
	{
		// It thinks by default, so thinking is turned off (the user's
		// choice, as for Qwen3 1.7B); a request turns it on with
		// chat_template_kwargs {"enable_thinking": true}.
		Name: "qwen35-4b", DisplayName: "Qwen3.5 4B (CPU, tool calling)", URI: "hf://Qwen/Qwen3.5-4B:851bf6e806efd8d0a36b00ddf55e13ccb7b8cd0a",
		CPU: "4", MemoryRequest: "20Gi", Memory: "24Gi", Type: ModelTypeChat, ToolCalling: true, UseCase: "Chat, Tool calling, Reasoning", DownloadSize: "9.3 GB",
		Description: "A larger chat model that calls tools more reliably than Qwen3.5 2B, for workers with room for it; its reasoning (thinking) is off unless a request turns it on. From Hugging Face (Qwen/Qwen3.5-4B), served by vLLM on CPU. Set up by rhoai-nightly-updater.",
		Args:        `--language-model-only --max-model-len 8192 --enable-auto-tool-choice --tool-call-parser qwen3_coder --reasoning-parser qwen3 --default-chat-template-kwargs '{"enable_thinking":false}' --enable-force-include-usage`,
		Threads:     "4", KVCacheGiB: "2", EphemeralStorage: "14G",
	},
	{
		// A ModernBertModel, which vLLM serves as an embedding model with
		// the pooling runner; 8192 positions. The same 768 dimensions as
		// granite-embedding-125m-english, but other vectors: data embedded
		// with that model is embedded again.
		Name: "granite-embedding-english-r2", DisplayName: "Granite Embedding English R2 (CPU)", URI: "hf://ibm-granite/granite-embedding-english-r2:47ea694b257b703fee9253d75c2b1f2985180498",
		CPU: "2", MemoryRequest: "3Gi", Memory: "5Gi", Type: ModelTypeEmbedding, EmbeddingDimension: 768, UseCase: "Embeddings, Semantic search", DownloadSize: "300 MB",
		Description: "An English embedding model (768 dimensions, texts of up to 8192 tokens) for semantic search. From Hugging Face (ibm-granite/granite-embedding-english-r2), served by vLLM on CPU. Set up by rhoai-nightly-updater.",
		Args:        "--runner pooling --max-model-len 8192",
		Threads:     "2", KVCacheGiB: "2", EphemeralStorage: "450M",
	},
	// Retired in 5.0.0: exactly as they were set up, for the models of
	// them still on clusters.
	{
		Name: "qwen25-05b-instruct", DisplayName: "Qwen2.5 0.5B Instruct (CPU)", URI: "hf://Qwen/Qwen2.5-0.5B-Instruct:7ae557604adf67be50417f59c2c2f167def9a775",
		CPU: "4", MemoryRequest: "6Gi", Memory: "8Gi", Type: ModelTypeChat, UseCase: "Chat", DownloadSize: "1.0 GB", Retired: true,
		Description: "A small chat model. From Hugging Face (Qwen/Qwen2.5-0.5B-Instruct), served by vLLM on CPU. Set up by rhoai-nightly-updater.",
		Args:        "--max-model-len 4096 --enable-force-include-usage",
		Threads:     "4", KVCacheGiB: "2", EphemeralStorage: "1.5G",
	},
	{
		// Thinking is off by default (the user's choice); a request turns
		// it on with chat_template_kwargs {"enable_thinking": true}.
		Name: "qwen3-1-7b", DisplayName: "Qwen3 1.7B (CPU, tool calling)", URI: "hf://Qwen/Qwen3-1.7B:70d244cc86ccca08cf5af4e1e306ecf908b1ad5e",
		CPU: "4", MemoryRequest: "12Gi", Memory: "14Gi", Type: ModelTypeChat, ToolCalling: true, UseCase: "Chat, Tool calling, Reasoning", DownloadSize: "4.1 GB", Retired: true,
		Description: "A chat model that can call tools; its reasoning (thinking) is off unless a request turns it on. From Hugging Face (Qwen/Qwen3-1.7B), served by vLLM on CPU. Set up by rhoai-nightly-updater.",
		Args:        `--max-model-len 4096 --enable-auto-tool-choice --tool-call-parser hermes --reasoning-parser qwen3 --default-chat-template-kwargs '{"enable_thinking":false}' --enable-force-include-usage`,
		Threads:     "4", KVCacheGiB: "2", EphemeralStorage: "6.2G",
	},
	{
		// A RobertaModel, which vLLM serves as an embedding model with the
		// pooling runner (vLLM 0.24 removed --task); 512 positions.
		Name: "granite-embedding-125m-english", DisplayName: "Granite Embedding 125M English (CPU)", URI: "hf://ibm-granite/granite-embedding-125m-english:4ab61ffd423be45cd932b21a7c696063d82bf45f",
		CPU: "2", MemoryRequest: "3Gi", Memory: "4Gi", Type: ModelTypeEmbedding, EmbeddingDimension: 768, UseCase: "Embeddings, Semantic search", DownloadSize: "250 MB", Retired: true,
		Description: "An English embedding model (768 dimensions) for semantic search. From Hugging Face (ibm-granite/granite-embedding-125m-english), served by vLLM on CPU. Set up by rhoai-nightly-updater.",
		Args:        "--runner pooling --max-model-len 512",
		Threads:     "2", KVCacheGiB: "1", EphemeralStorage: "375M",
	},
}

// storageIgnorePatterns (STORAGE_IGNORE_PATTERNS on the storage-initializer)
// leaves out the repository files vLLM does not load: ONNX exports and
// PyTorch .bin/.pt files (SmolLM2 has 1.7 GB of onnx/, Granite a
// model.onnx and a pytorch_model.bin next to its safetensors). KServe
// rhoai-3.6 reads it as a JSON list (kserve_storage.py
// _parse_patterns_from_env) and merges a user's storage-initializer env
// into the one it generates (pkg/controller/v1alpha2/llmisvc
// workload_storage.go attachStorageInitializer; tested by "should merge
// user-provided env vars into storage-initializer for hf:// URI").
const storageIgnorePatterns = `["onnx/*","*.onnx","*.bin","*.pt"]`

// LegacyDefaultModel is the catalog's default up to 5.0.0-alpha.4: what a record
// written then means by no model (LegacyEntry).
const LegacyDefaultModel = "qwen25-05b-instruct"

// CatalogEntry is the catalog model of that name, retired or not; "" is
// the default of a new request.
func CatalogEntry(name string) (CatalogModel, bool) {
	for _, m := range ModelCatalog {
		if m.Name == name || (name == "" && m.Default) {
			return m, true
		}
	}
	return CatalogModel{}, false
}

// LegacyEntry is CatalogEntry for a name read from a record written by
// 5.0.0-alpha.4 or earlier (the MaaS record's project-only entries, a recipe run's recipe):
// there "" is LegacyDefaultModel, the default when it was written.
func LegacyEntry(name string) (CatalogModel, bool) {
	if name == "" {
		name = LegacyDefaultModel
	}
	return CatalogEntry(name)
}

// KnownModelName reports whether name is a catalog model, retired or not
// ("" is the default): what acts on a model that may be set up already
// (status, check, teardown, publish, the playground) takes it.
func KnownModelName(name string) bool {
	_, ok := CatalogEntry(name)
	return ok
}

// OfferedModelName reports whether a new setup may take name: a catalog
// model that is not retired ("" is the default).
func OfferedModelName(name string) bool {
	entry, ok := CatalogEntry(name)
	return ok && !entry.Retired
}

// RetiredModelName reports whether name is a retired catalog model.
func RetiredModelName(name string) bool {
	entry, ok := CatalogEntry(name)
	return ok && entry.Retired
}

// RetiredModelRefusal says why a new setup of retired model name is
// refused, and what still works.
func RetiredModelRefusal(name string) string {
	entry, _ := CatalogEntry(name)
	return fmt.Sprintf("%s (%s) was retired from this tool's model catalog, so it is not set up where this tool has no model of it. Choose another model. A model of it that this tool set up can still be used, set up again on the Models tab, published and deleted.", kube.FirstNonEmpty(entry.DisplayName, name), name)
}

// ModelRequiredRefusal: a request that deletes, publishes, unpublishes or
// checks a model names it. Before 5.0.0 no model meant the default of then, which
// is not today's default, so an old client's request would act on another
// model than it meant.
const ModelRequiredRefusal = "name the model (model): a request that deletes, publishes, unpublishes or checks a model must say which one"

// ToolModelPath returns the path of a catalog model in project; only the
// catalog's names, written out so the RBAC rules (resourceNames) can be
// checked against them (rbac_coverage_test.go).
func ToolModelPath(project, name string) (string, bool) {
	switch name {
	case "smollm2-135m-instruct":
		return rhoai.NamespacedPath("serving.kserve.io/v1alpha2", "llminferenceservices", project, "smollm2-135m-instruct"), true
	case "qwen35-0-8b":
		return rhoai.NamespacedPath("serving.kserve.io/v1alpha2", "llminferenceservices", project, "qwen35-0-8b"), true
	case "qwen35-2b":
		return rhoai.NamespacedPath("serving.kserve.io/v1alpha2", "llminferenceservices", project, "qwen35-2b"), true
	case "qwen35-4b":
		return rhoai.NamespacedPath("serving.kserve.io/v1alpha2", "llminferenceservices", project, "qwen35-4b"), true
	case "granite-embedding-english-r2":
		return rhoai.NamespacedPath("serving.kserve.io/v1alpha2", "llminferenceservices", project, "granite-embedding-english-r2"), true
	case "qwen25-05b-instruct":
		return rhoai.NamespacedPath("serving.kserve.io/v1alpha2", "llminferenceservices", project, "qwen25-05b-instruct"), true
	case "qwen3-1-7b":
		return rhoai.NamespacedPath("serving.kserve.io/v1alpha2", "llminferenceservices", project, "qwen3-1-7b"), true
	case "granite-embedding-125m-english":
		return rhoai.NamespacedPath("serving.kserve.io/v1alpha2", "llminferenceservices", project, "granite-embedding-125m-english"), true
	}
	return "", false
}

type LLMISvcObject struct {
	Metadata kube.ObjectMeta `json:"metadata"`
	Spec     struct {
		Model struct {
			URI  string `json:"uri"`
			Name string `json:"name"`
		} `json:"model"`
		Router *struct {
			// Route is spec.router.route: present ({}), KServe makes an
			// HTTPRoute; absent, the model is cluster-internal only.
			Route   *json.RawMessage `json:"route"`
			Gateway *struct {
				Refs []struct {
					Name      string `json:"name"`
					Namespace string `json:"namespace"`
				} `json:"refs"`
			} `json:"gateway"`
		} `json:"router"`
		Template *struct {
			Containers []struct {
				Name  string `json:"name"`
				Image string `json:"image"`
				Env   []struct {
					Name  string `json:"name"`
					Value string `json:"value"`
				} `json:"env"`
			} `json:"containers"`
		} `json:"template"`
	} `json:"spec"`
	Status struct {
		URL       string `json:"url"`
		Addresses []struct {
			URL string `json:"url"`
		} `json:"addresses"`
		ObservedGeneration int64            `json:"observedGeneration"`
		Conditions         []kube.Condition `json:"conditions"`
	} `json:"status"`
}

// routesThroughInferenceGateway: spec.router.gateway is {} and KServe's
// default gateway (def) is the inference gateway, or it refers to the
// inference gateway. With the default unknown, {} counts: teardown then
// refuses, which is the safe side.
func (m LLMISvcObject) routesThroughInferenceGateway(def KServeGateway) bool {
	if m.Spec.Router == nil || m.Spec.Router.Gateway == nil {
		return false
	}
	if len(m.Spec.Router.Gateway.Refs) == 0 {
		return def.isInferenceGateway()
	}
	for _, ref := range m.Spec.Router.Gateway.Refs {
		ns := kube.FirstNonEmpty(ref.Namespace, m.Metadata.Namespace)
		if ref.Name == inferenceGatewayName && ns == inferenceGatewayNamespace {
			return true
		}
	}
	return false
}

// usageFlag makes vLLM report token usage in streamed responses, which
// MaaS counts (models.go, ModelCatalog).
const usageFlag = "--enable-force-include-usage"

// lacksUsageFlag: the main container's VLLM_ADDITIONAL_ARGS does not carry
// usageFlag (a chat model set up before every chat model had it).
func (m LLMISvcObject) lacksUsageFlag() bool {
	return !slices.Contains(strings.Fields(m.vllmArgs()), usageFlag)
}

// vllmArgs is the main container's VLLM_ADDITIONAL_ARGS: the vLLM options
// the model runs with ("" when it has none).
func (m LLMISvcObject) vllmArgs() string {
	if m.Spec.Template == nil {
		return ""
	}
	for _, c := range m.Spec.Template.Containers {
		if c.Name != "main" {
			continue
		}
		for _, e := range c.Env {
			if e.Name == "VLLM_ADDITIONAL_ARGS" {
				return e.Value
			}
		}
	}
	return ""
}

func (m LLMISvcObject) mainImage() string {
	if m.Spec.Template == nil {
		return ""
	}
	for _, c := range m.Spec.Template.Containers {
		if c.Name == "main" {
			return c.Image
		}
	}
	return ""
}

func ListLLMInferenceServices(c *kube.Client) ([]LLMISvcObject, error) {
	var list struct {
		Items *[]LLMISvcObject `json:"items"`
	}
	found, err := c.GetIntoOptional(rhoai.ClusterPath("serving.kserve.io/v1alpha2", "llminferenceservices", ""), &list)
	if err != nil {
		if kube.IsDecodeError(err) {
			return nil, fmt.Errorf("parse LLMInferenceServices: %w", err)
		}
		return nil, fmt.Errorf("list LLMInferenceServices: %w", err)
	}
	if !found {
		return nil, ErrLLMISvcAPIMissing
	}
	// An answer without items is not an empty list: callers would read it
	// as "no model" (fail closed).
	if list.Items == nil {
		return nil, errors.New("parse LLMInferenceServices: the answer has no items")
	}
	return *list.Items, nil
}

func ReadToolModel(c *kube.Client, project, name string) (LLMISvcObject, bool, error) {
	path, ok := ToolModelPath(project, name)
	if !ok {
		return LLMISvcObject{}, false, fmt.Errorf("%s is not a model of this tool's catalog", name)
	}
	var m LLMISvcObject
	found, err := c.GetIntoOptional(path, &m)
	if err != nil {
		if kube.IsDecodeError(err) {
			return LLMISvcObject{}, false, fmt.Errorf("parse LLMInferenceService %s/%s: %w", project, name, err)
		}
		return LLMISvcObject{}, false, err
	}
	if !found {
		return LLMISvcObject{}, false, nil
	}
	return m, true, nil
}

// ListProjectModels lists the LLMInferenceServices of project with c, this
// tool's and any other. A cluster without the API has none.
func ListProjectModels(c *kube.Client, project string) ([]LLMISvcObject, error) {
	var list struct {
		Items []LLMISvcObject `json:"items"`
	}
	found, err := c.GetIntoOptional(rhoai.NamespacedPath("serving.kserve.io/v1alpha2", "llminferenceservices", project, ""), &list)
	if err != nil {
		if kube.IsDecodeError(err) {
			return nil, fmt.Errorf("parse the LLMInferenceServices of %s: %w", project, err)
		}
		return nil, fmt.Errorf("list the LLMInferenceServices of %s: %w", project, err)
	}
	if !found {
		return nil, nil
	}
	return list.Items, nil
}

func modelPodSelector(name string) string {
	return "app.kubernetes.io/name=" + name + ",app.kubernetes.io/component=" + modelPodComponent
}

// ManifestUnknown reports an image pull that failed because the registry
// does not have the image (a nightly build's preset image is not
// published), as opposed to a credential or network problem. A pull through
// an image mirror names every source it tried: registry.redhat.io answers
// "manifest unknown" for an image that exists only in the quay.io/rhoai
// mirror, so when any source refused the credentials the image may well
// exist and the node only lacks the pull secret (a node that just joined
// gets it a few minutes later on ROSA HCP, seen live); that is a pull
// failure to wait on, not a missing image.
func ManifestUnknown(msg string) bool {
	m := strings.ToLower(msg)
	if !strings.Contains(m, "manifest unknown") && !strings.Contains(m, "manifest_unknown") {
		return false
	}
	for _, refused := range []string{"unauthorized", "not authorized", "authentication required", "denied"} {
		if strings.Contains(m, refused) {
			return false
		}
	}
	return true
}

// manifestUnknownMentioned: some source of the pull answered that the image
// does not exist, though another may have refused the credentials (which
// ManifestUnknown waits on). Once that pull has failed for the whole grace
// window, the image may be missing after all, so the released image is
// offered again, worded as a possibility.
func manifestUnknownMentioned(msg string) bool {
	m := strings.ToLower(msg)
	return strings.Contains(m, "manifest unknown") || strings.Contains(m, "manifest_unknown")
}

// olderThan: the object was created more than d ago (false when its
// creation time cannot be read).
func olderThan(meta kube.ObjectMeta, d time.Duration) bool {
	t, err := time.Parse(time.RFC3339, meta.CreationTimestamp)
	return err == nil && time.Since(t) > d
}

// ModelState reports one model. inspect reads its pods when it is not
// ready. rec is the tool's record of its models (nil: it could not be
// read, so no model counts as the tool's).
//
// mirrors is the status request's mirror rules, read at most once for all
// its models (nil: read for this model alone, when needed).
func ModelState(c *kube.Client, m LLMISvcObject, inspect bool, rec ModelsRecord, mirrors *MirrorRules) types.ModelState {
	s := types.ModelState{Deployed: true, Namespace: m.Metadata.Namespace, Name: m.Metadata.Name}
	s.ManagedByTool = rec.Owns(m.Metadata)
	if s.ManagedByTool {
		args := m.vllmArgs()
		s.VLLMArgs = &args
	}
	if s.ManagedByTool && rec[ModelRecordKey(m.Metadata.Namespace, m.Metadata.Name)].TokenSecretUID != "" {
		s.TokenSecret, s.TokenServiceAccount = tokenSecretName(m.Metadata.Name), tokenSAName(m.Metadata.Name)
	}
	s.TokenAuthOff = m.Metadata.Annotations[EnableAuthAnnot] == "false"
	s.Terminating = m.Metadata.Terminating()
	s.DisplayName = m.Metadata.Annotations["openshift.io/display-name"]
	if m.Status.URL != "" {
		if kube.SnippetURL(m.Status.URL) {
			s.URL = m.Status.URL
		} else {
			s.Warning = kube.UnsafeAddressWarning("model address")
		}
	}
	s.MaaSPublished = ModelHasMaaSRef(m)
	s.CurrentImage = m.mainImage()
	s.ImageKind = kube.FirstNonEmpty(m.Metadata.Annotations[ModelImageSourceAnnotation], "preset")
	s.ImageVersion = m.Metadata.Annotations[ModelImageVersionAnnotation]
	if name := m.Metadata.Annotations[HardwareProfileNameAnnotation]; name != "" {
		s.HardwareProfile = m.Metadata.Annotations[HardwareProfileNamespaceAnnotation] + "/" + name
	}
	switch {
	case rec == nil:
		s.TeardownBlockedReason = "This tool's record of the models it created cannot be read, so it does not change or delete this one."
	case !s.ManagedByTool:
		s.TeardownBlockedReason = "This model was not created by this tool (for example in the dashboard), so the tool does not change or delete it."
	}
	ready, hasReady := kube.FindCondition(m.Status.Conditions, "Ready")
	presets, hasPresets := kube.FindCondition(m.Status.Conditions, "PresetsCombined")
	switch {
	case s.Terminating:
		s.Message = "Terminating"
		return s
	case hasReady && ready.Status == "True":
		s.Ready = true
		s.Message = "Running"
		return s
	case hasPresets && presets.Status == "False":
		s.Message = kube.FirstNonEmpty(kube.TruncateText(presets.Message, 300), presets.Reason, "Its preset cannot be resolved")
		s.WaitingReason = kube.FirstNonEmpty(presets.Reason, "PresetsCombined")
		s.TerminalError = true
		return s
	case hasReady:
		s.Message = kube.FirstNonEmpty(kube.TruncateText(ready.Message, 300), ready.Reason, "Not ready")
	case s.ManagedByTool:
		s.Message = "Starting"
	default:
		s.Message = "Reports no Ready condition"
		s.HealthUnknown = true
	}
	if inspect {
		if mirrors == nil {
			mirrors = &MirrorRules{}
		}
		modelPodsState(c, &s, m, mirrors)
	}
	return s
}

// MirrorRules is the cluster's mirror rules, read at most once (through
// the facts client: a project user may not list them) by whoever needs
// them first: the models of one status request, or one model wait.
type MirrorRules struct {
	read  bool
	rules []pullMirror
	err   error
}

// get reads the rules on the first call; a failed read is logged once and
// kept (no rule is taken as read).
func (r *MirrorRules) get(c *kube.Client) ([]pullMirror, error) {
	if !r.read {
		r.read = true
		if r.rules, r.err = readMirrorRules(c.Facts()); r.err != nil {
			r.rules = nil
			kube.LogFactReadFailure("cannot read the image mirrors for a model's failing pull", "image mirrors", r.err)
		}
	}
	return r.rules, r.err
}

// modelMirrorWait is the window and note of a failing pull answered
// "manifest unknown" that a mirror of the cluster covers and the node
// (named by the pull's pod) has not tried, as the model wait gives it: the
// longer of the node's window (modelNodePullGrace) and the mirror's
// (pullMirrorGrace). ok is false when there is no such mirror, when the
// pull's message does not show which sources the node tried, or when the
// mirror rules cannot be read: then the image is missing.
func modelMirrorWait(c *kube.Client, mirrors *MirrorRules, image, msg, node string) (grace time.Duration, note string, ok bool) {
	if image == "" {
		return 0, "", false
	}
	rules, err := mirrors.get(c)
	if err != nil {
		return 0, "", false
	}
	untried, conclusive := untriedPullMirrors(pullMirrorsServing(rules, image), msg)
	if !conclusive || len(untried) == 0 {
		return 0, "", false
	}
	grace, note = pullMirrorGrace(untried, c.ProjectUser())
	nodeGrace, nodeNote := modelNodePullGrace(c, node)
	return max(grace, nodeGrace), note + nodeNote, true
}

// modelNodePullGrace is modelPullGrace for the node of a model's pod, read
// with the facts client (a project user may not read nodes); a project
// user gets the reason, not the node.
func modelNodePullGrace(c *kube.Client, node string) (time.Duration, string) {
	grace, note := modelPullGrace(c.Facts(), node)
	if c.ProjectUser() && note != "" {
		note = " The model's node joined the cluster a few minutes ago: a new node can get its pull credentials a few minutes after it joins."
	}
	return grace, note
}

// modelMirrorCheck is what to check about a pull waited on for a mirror.
const modelMirrorCheck = " Check that the mirror configuration has reached the nodes and that the mirror has the image."

// modelPodsState reads why the model's pods are not ready into its state,
// as the setup's wait judges them (waitModelReady). Only the pods of the
// current revision count (modelWorkload.current): during a change, an old
// pod's failure is not the current image's. When the model's workload
// cannot be read, every pod counts, but no pod's failure is taken as the
// current image's (no replacement image is offered).
//
// A pull answered "manifest unknown" that a mirror of the cluster covers,
// and that the node has not tried, is waited on (the mirror configuration
// may not have reached the node yet) for the wait's window, counted from
// the pod's own times (envkit.PodView.PullStart): it is left out of the
// ranking, so another pod's or container's issue still shows, and with
// none the model reads as still pulling. Past that window it is a failing
// pull again, and on the runtime's preset image the released image is
// offered, as the setup's wait does once its window ends.
func modelPodsState(c *kube.Client, s *types.ModelState, m LLMISvcObject, mirrors *MirrorRules) {
	ns, name := m.Metadata.Namespace, m.Metadata.Name
	var keep func(envkit.PodView) bool
	current := false
	if w, err := readModelWorkload(c, ns, name); err == nil {
		current = true
		keep = func(p envkit.PodView) bool { return w.currentMain(p.Images["main"]) }
	}
	type waited struct {
		issue envkit.PodIssue
		grace time.Duration
		note  string
	}
	var pulling *waited
	expired := map[string]waited{}
	waiting := func(p envkit.PodView, issue envkit.PodIssue) bool {
		if !ManifestUnknown(issue.Message) {
			return false
		}
		grace, note, ok := modelMirrorWait(c, mirrors, issue.Image, issue.Message, p.Node)
		if !ok {
			return false
		}
		if !p.PullStart.IsZero() && kube.Clock().Since(p.PullStart) >= grace {
			expired[issue.Container+"\x00"+issue.Image] = waited{issue, grace, note}
			return false
		}
		if pulling == nil {
			pulling = &waited{issue, grace, note}
		}
		return true
	}
	issue, err := envkit.InspectPodsBy(c, ns, modelPodSelector(name), keep, waiting)
	if err != nil {
		return
	}
	envkit.ApplyPodIssue(&s.ResourceState, issue)
	switch {
	case issue.Reason == "ErrImagePull" || issue.Reason == "ImagePullBackOff":
		w, past := expired[issue.Container+"\x00"+issue.Image]
		modelPullState(s, m, issue, current, past, w.grace, w.note)
	case issue.Reason == "" && pulling != nil:
		// Not terminal: the node keeps retrying, and pulls through the
		// mirror once it has it. No pod reason is shown, so that the state
		// reads as one still starting.
		s.WaitingReason, s.TerminalError = "", false
		s.Message = fmt.Sprintf("Pulling the image of %s: the registry answered that it does not exist, and a cluster mirror covers it that may not have reached the node yet.%s%s", modelContainerWords(pulling.issue.Container, pulling.issue.Init), pulling.note, modelMirrorCheck)
	}
}

// modelPullState judges the failing image pull the model's state shows.
// The failing container is named with its role. A missing image of the
// runtime (container main) on the preset's image is the preset's missing
// image, which the newest released image replaces, when the pull is the
// current revision's (current). A missing image of another container is
// not: the model's image choice does not change it. pastMirrorWait: the
// pull was waited on for a mirror the node has not tried, for grace, and
// that window has ended: as the setup's wait then, the image may be
// missing.
func modelPullState(s *types.ModelState, m LLMISvcObject, issue envkit.PodIssue, current, pastMirrorWait bool, grace time.Duration, note string) {
	presetRuntime := current && modelRuntimeContainer(issue.Container, issue.Init) && s.ImageKind == "preset"
	if issue.Container != "" {
		if pastMirrorWait {
			s.Message = fmt.Sprintf("The image of %s cannot be pulled, for %s: %s.%s%s", modelContainerWords(issue.Container, issue.Init), ClockText(grace), s.Message, note, modelMirrorCheck)
		} else {
			s.Message = "The image of " + modelContainerWords(issue.Container, issue.Init) + " cannot be pulled: " + s.Message
		}
	}
	switch {
	case !presetRuntime:
	case pastMirrorWait:
		s.PresetImageMissing, s.PresetImageUncertain = true, true
		s.TerminalError = true
	case ManifestUnknown(issue.Message):
		s.PresetImageMissing = true
		s.TerminalError = true
	case manifestUnknownMentioned(issue.Message) && olderThan(m.Metadata, ModelImagePullGraceYoungNode):
		// Past the longest grace window a setup waits on.
		s.PresetImageMissing, s.PresetImageUncertain = true, true
	}
}

// ModelItems are the catalog's models in the visible projects.
//
// mirrors is the status request's mirror rules (ModelState).
func ModelItems(c *kube.Client, models []LLMISvcObject, visible map[string]bool, rec ModelsRecord, mirrors *MirrorRules) []types.ModelState {
	var out []types.ModelState
	def, _ := readKServeGateway(c)
	auth := map[string]string{}
	// The MaaS record, read once for the first model of this tool: which
	// models were set up through MaaS only (unreadable: none is said to be).
	var maas *MaaSRecord
	maasErr := false
	for _, m := range models {
		if !visible[m.Metadata.Namespace] {
			continue
		}
		if _, ok := ToolModelPath(m.Metadata.Namespace, m.Metadata.Name); !ok {
			continue
		}
		s := ModelState(c, m, true, rec, mirrors)
		AddModelRouting(c, &s, m, def, auth)
		if s.ManagedByTool {
			if maas == nil {
				r, err := ReadMaaSRecord(c)
				if err != nil {
					slog.Debug("cannot read the MaaS record for the models", "error", err)
					maasErr = true
				}
				maas = &r
			}
			if !maasErr {
				refs, ok := maas.RouteBefore(m.Metadata.Namespace, m.Metadata.Name, m.Metadata.UID, modelGatewayRefsOf(m))
				s.MaaSOnlySetup = ok && refs.NoRoute
				// Delete model refuses a model published on the MaaS tab
				// (TeardownModels); one set up through MaaS only is
				// unpublished by the teardown itself. Only a publication the
				// record lists and the model's routing shows is certain
				// here; any other case is left to the teardown's own check.
				if s.MaaSPublished && !s.MaaSOnlySetup && maas.IsPublished(m.Metadata.Namespace, m.Metadata.Name) {
					s.TeardownBlockedReason = maasPublishedDeleteReason(m.Metadata.Namespace, m.Metadata.Name)
				}
			}
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// KServeComponent is the DataScienceCluster component that serves models.
var KServeComponent = envkit.FeatureComponent{Feature: "Model serving (KServe)", Keys: []string{"kserve"}}

// KServeStartingWords: KServe's dependency check has not run yet.
const KServeStartingWords = "KServe is still starting: it has not finished checking what LLMInferenceServices need. Try again in a few minutes."

// DependencyCheckStarting: the DataScienceCluster condition typ (one of
// KServe's dependency checks) says that the KServe module has not reported
// it yet, not that something is missing. RHOAI's operator sets it False
// with reason AwaitingReadiness ("Submodule is enabled (Managed) but the
// module operator has not reported its status yet") while the module's own
// condition is missing (opendatahub-operator modules_controller_actions.go,
// mirrorSubmoduleConditions); the message is matched too.
func DependencyCheckStarting(dsc map[string]any, typ string) bool {
	status, _ := dsc["status"].(map[string]any)
	conds, _ := status["conditions"].([]any)
	for _, raw := range conds {
		cond, _ := raw.(map[string]any)
		if t, _ := cond["type"].(string); t != typ {
			continue
		}
		reason, _ := cond["reason"].(string)
		msg, _ := cond["message"].(string)
		return reason == "AwaitingReadiness" || strings.Contains(strings.ToLower(msg), "has not reported its status yet")
	}
	return false
}

// llmDependencies reads the DataScienceCluster condition that says whether
// LLMInferenceService's dependencies are met: "True", "False" or "" (not
// reported: unknown), with its message.
func llmDependencies(dsc map[string]any) (string, string) {
	status, _ := dsc["status"].(map[string]any)
	conds, _ := status["conditions"].([]any)
	for _, raw := range conds {
		cond, _ := raw.(map[string]any)
		if t, _ := cond["type"].(string); t != LLMDependenciesCondition {
			continue
		}
		s, _ := cond["status"].(string)
		msg, _ := cond["message"].(string)
		if s != "True" && s != "False" {
			s = ""
		}
		return s, msg
	}
	return "", ""
}

// cpuPreset is the CPU preset as found at run time. err is the read
// error behind a problem, when a read failed (its text may be the API
// server's; a project user's setup says only its status).
type cpuPreset struct {
	name, image, problem string
	err                  error
	// notReady: the preset reports Ready=False; problem quotes its
	// condition, which only a cluster-admin is shown.
	notReady bool
}

// discoverCPUPreset finds the CPU preset: the controller's config prefix
// (Deployment llmisvc-controller-manager, env
// LLM_INFERENCE_SERVICE_CONFIG_PREFIX, "v3-6-0-kserve-" on RHOAI 3.6)
// followed by config-llm-template-cpu, in the applications namespace, and
// its main container's image. An unknown applications namespace is a
// problem: the preset cannot be found then.
func discoverCPUPreset(c *kube.Client) cpuPreset {
	ns, err := rhoai.AppsNamespace(c)
	if err != nil {
		return cpuPreset{problem: fmt.Sprintf("Cannot tell which namespace RHOAI's applications (KServe's controller and presets) run in: %v.", err), err: err}
	}
	body, exists, err := c.GetOptional(rhoai.NamespacedPath("apps/v1", "deployments", ns, "llmisvc-controller-manager"))
	if err != nil {
		return cpuPreset{problem: fmt.Sprintf("Cannot read Deployment %s/%s: %v.%s", ns, llmisvcControllerName, err, kube.TemplateHint(err)), err: err}
	}
	if !exists {
		return cpuPreset{problem: fmt.Sprintf("KServe's LLMInferenceService controller (Deployment %s in %s) is not there: LLM serving is not installed.", llmisvcControllerName, ns)}
	}
	var dep struct {
		Spec struct {
			Template struct {
				Spec struct {
					Containers []struct {
						Env []struct {
							Name  string `json:"name"`
							Value string `json:"value"`
						} `json:"env"`
					} `json:"containers"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(body, &dep); err != nil {
		return cpuPreset{problem: fmt.Sprintf("Cannot parse Deployment %s/%s: %v.", ns, llmisvcControllerName, err)}
	}
	prefix, found := "", false
	for _, ctr := range dep.Spec.Template.Spec.Containers {
		for _, e := range ctr.Env {
			if e.Name == llmisvcConfigPrefixEnv {
				prefix, found = e.Value, true
			}
		}
	}
	if !found {
		return cpuPreset{problem: fmt.Sprintf("Deployment %s/%s sets no %s, so the CPU preset's name is unknown on this release.", ns, llmisvcControllerName, llmisvcConfigPrefixEnv)}
	}
	name := prefix + cpuPresetSuffix
	body, exists, err = c.GetOptional(rhoai.NamespacedPath("serving.kserve.io/v1alpha2", "llminferenceserviceconfigs", ns, name))
	if err != nil {
		return cpuPreset{name: name, problem: fmt.Sprintf("Cannot read the CPU preset %s/%s: %v.%s", ns, name, err, kube.TemplateHint(err)), err: err}
	}
	if !exists {
		return cpuPreset{name: name, problem: fmt.Sprintf("This RHOAI release has no CPU preset: LLMInferenceServiceConfig %s does not exist in %s.", name, ns)}
	}
	var cfg struct {
		Spec struct {
			Template *struct {
				Containers []struct {
					Name  string `json:"name"`
					Image string `json:"image"`
				} `json:"containers"`
			} `json:"template"`
		} `json:"spec"`
		Status struct {
			Conditions []kube.Condition `json:"conditions"`
		} `json:"status"`
	}
	if err := json.Unmarshal(body, &cfg); err != nil {
		return cpuPreset{name: name, problem: fmt.Sprintf("Cannot parse the CPU preset %s/%s: %v.", ns, name, err)}
	}
	if cond, ok := kube.FindCondition(cfg.Status.Conditions, "Ready"); ok && cond.Status == "False" {
		return cpuPreset{name: name, problem: fmt.Sprintf("The CPU preset %s/%s is not ready: %s.", ns, name, kube.FirstNonEmpty(cond.Message, cond.Reason)), notReady: true}
	}
	p := cpuPreset{name: name}
	if cfg.Spec.Template != nil {
		for _, ctr := range cfg.Spec.Template.Containers {
			if ctr.Name == "main" {
				p.image = ctr.Image
			}
		}
	}
	return p
}

// ModelManifest is the LLMInferenceService setup applies.
//
// published: the model is published to MaaS, which took it out of Gen AI
// studio's AI assets (maas_genai.go), so the genai label and annotation
// are left out until Unpublish puts them back.
//
// exp is how the model is reached (models_exposure.go): its spec.router,
// and token authentication turned off for an internal-only model while
// Connectivity Link is missing.
func ModelManifest(project string, entry CatalogModel, preset string, img ImagePlan, hw HardwareProfile, published, ephemeral bool, exp ExposurePlan) map[string]any {
	annotations := map[string]any{
		// The dashboard's llmd deploy wizard writes these three
		// (odh-dashboard rhoai-3.6 packages/llmd-serving deploy.ts
		// assembleLLMInferenceService: model-type "generative" on every
		// LLMInferenceService, embedding ones too). Its gen-ai BFF reads the
		// display name, description and use case (token_k8s_client.go
		// extract*FromLLMInferenceService).
		"openshift.io/display-name": entry.DisplayName,
		"openshift.io/description":  entry.Description,
		"opendatahub.io/model-type": "generative",
		// With the genai-asset label: listed under the dashboard's AI
		// assets, so its Gen AI playground offers the model (as the
		// wizard's applyModelAvailabilityData sets them).
		"opendatahub.io/genai-use-case": entry.UseCase,
	}
	main := map[string]any{
		"name": "main",
		"env": []any{
			map[string]any{"name": "OMP_NUM_THREADS", "value": entry.Threads},
			map[string]any{"name": "VLLM_CPU_KVCACHE_SPACE", "value": entry.KVCacheGiB},
			map[string]any{"name": "VLLM_ADDITIONAL_ARGS", "value": entry.Args},
		},
		"resources": map[string]any{
			"requests": map[string]any{"cpu": entry.CPU, "memory": entry.MemoryRequest},
			"limits":   map[string]any{"cpu": entry.CPU, "memory": entry.Memory},
		},
	}
	if ephemeral && entry.EphemeralStorage != "" {
		// The download's emptyDir is on the node's disk (models_storage.go):
		// a request, no limit, so the scheduler counts it and nothing is
		// evicted for it.
		main["resources"].(map[string]any)["requests"].(map[string]any)["ephemeral-storage"] = entry.EphemeralStorage
	}
	if hw.Name != "" {
		// As the dashboard's deploy wizard records the profile
		// (applyHardwareProfileConfig): its Deployments page then names it.
		annotations[HardwareProfileNameAnnotation] = hw.Name
		annotations[HardwareProfileNamespaceAnnotation] = hw.Namespace
		annotations[HardwareProfileVersionAnnotation] = hw.ResourceVersion
	}
	if img.Image != "" {
		main["image"] = img.Image
		annotations[ModelImageSourceAnnotation] = img.Kind
		if img.Version != "" {
			annotations[ModelImageVersionAnnotation] = img.Version
		}
	}
	labels := map[string]any{
		kube.ManagedByLabelKey:     kube.ManagedByLabelValue,
		"opendatahub.io/dashboard": "true",
		genAIAssetLabel:            "true",
	}
	if published {
		delete(labels, genAIAssetLabel)
		delete(annotations, GenAIUseCaseAnnotation)
	}
	if exp.authOff {
		annotations[EnableAuthAnnot] = "false"
	}
	spec := map[string]any{
		"baseRefs": []any{map[string]any{"name": preset}},
		// spec.model.name is the model's resource name: the dashboard's
		// playground proxy finds a model by it (deploy.ts), so an
		// HF-style name would make the playground answer 404. It is also
		// the name vLLM serves: a request whose "model" is anything else
		// (the display name, the Hugging Face id) answers 404 NotFoundError.
		"model":    map[string]any{"uri": entry.URI, "name": entry.Name},
		"replicas": 1,
		"template": map[string]any{
			"containers": []any{main},
			// Only env: KServe generates the rest of its storage-initializer.
			"initContainers": []any{map[string]any{
				"name": "storage-initializer",
				"env":  []any{map[string]any{"name": "STORAGE_IGNORE_PATTERNS", "value": storageIgnorePatterns}},
			}},
		},
	}
	if router := exp.router(); router != nil {
		spec["router"] = router
	}
	return map[string]any{
		"apiVersion": llmisvcAPIVersion,
		"kind":       "LLMInferenceService",
		"metadata": map[string]any{
			"name":        entry.Name,
			"namespace":   project,
			"labels":      labels,
			"annotations": annotations,
		},
		"spec": spec,
	}
}

// ProjectNamespace reads a project for a model: it must exist, not be
// going away, and be a data science project (the dashboard lists models
// only there). It returns a refusal, or "".
func ProjectNamespace(c *kube.Client, project string) (map[string]string, string, string) {
	var ns struct {
		Metadata kube.ObjectMeta `json:"metadata"`
		Status   struct {
			Phase string `json:"phase"`
		} `json:"status"`
	}
	found, err := c.GetIntoOptional("/api/v1/namespaces/"+project, &ns)
	if err != nil {
		if kube.IsDecodeError(err) {
			return nil, fmt.Sprintf("Cannot parse project %s: %v.", project, err), "internal"
		}
		return nil, fmt.Sprintf("Cannot read project %s: %v.", project, err), kube.ErrorCodeFromK8sErr(err)
	}
	if !found {
		return nil, fmt.Sprintf("Project %s does not exist. Choose a data science project, or create one in the dashboard.", project), "validation"
	}
	if ns.Metadata.Terminating() || ns.Status.Phase == "Terminating" {
		return nil, fmt.Sprintf("Project %s is being deleted.", project), "terminating"
	}
	if ns.Metadata.Labels["opendatahub.io/dashboard"] != "true" {
		return nil, fmt.Sprintf("Namespace %s is not a data science project (it lacks the label opendatahub.io/dashboard=true), so the dashboard would not show a model there. Choose a data science project.", project), "validation"
	}
	return ns.Metadata.Labels, "", ""
}

// modelsRun is one streamed Models operation.
type modelsRun struct {
	c        *kube.Client
	emit     func(types.UpdateStepEvent)
	logs     []string
	activity string
	target   string
}

func (m *modelsRun) step(id, status, msg string) {
	m.logs = append(m.logs, msg)
	if m.emit != nil {
		m.emit(types.UpdateStepEvent{Step: id, Status: status, Message: msg})
	}
}

// innerSteps streams the steps of an operation run inside this one (a MaaS
// publish or unpublish) as this one's step id, without logging them: the
// inner run's own Logs, appended once it ends, hold them and its other
// lines. Its failure is not streamed; the caller fails step id with it.
func (m *modelsRun) innerSteps(id string) func(types.UpdateStepEvent) {
	return func(e types.UpdateStepEvent) {
		if e.Status != "failed" && m.emit != nil {
			m.emit(types.UpdateStepEvent{Step: id, Status: "running", Message: e.Message})
		}
	}
}

func (m *modelsRun) fail(id, msg, code, activity string) (*types.OperationResponse, error) {
	if m.emit != nil {
		m.emit(types.UpdateStepEvent{Step: id, Status: "failed", Message: msg, ErrorCode: code})
	}
	m.logs = append(m.logs, msg)
	slog.Warn("models operation stopped", "step", id, "reason", activity, "user", kube.GetUser(m.c))
	record.Action(m.c, m.activity, fmt.Sprintf("%s (%s)", m.target, activity), false)
	return &types.OperationResponse{Success: false, Message: msg, Logs: m.logs, ErrorCode: code}, nil
}

// ValidateModelsRequest returns why req cannot run, or "".
func ValidateModelsRequest(req types.ModelsRequest) string {
	switch req.Action {
	case "setup", "teardown":
	case "allow", "disallow":
		if req.Project == "" || req.Gateway || req.ReleasedImage || req.Exposure != "" || req.GatewayRef != "" || req.Model != "" {
			return req.Action + " takes a project only"
		}
		if !ProjectNameRegex.MatchString(req.Project) {
			return "a valid project is required"
		}
		return ""
	case "check":
		if req.Project == "" || req.Gateway || req.ReleasedImage || req.Exposure != "" || req.GatewayRef != "" {
			return "check takes a project and a model only"
		}
		if req.Model == "" {
			return ModelRequiredRefusal
		}
		if !KnownModelName(req.Model) {
			return "unknown model"
		}
		return ""
	default:
		return "action must be setup, teardown, allow, disallow or check"
	}
	if !req.Gateway && req.Project == "" {
		return "nothing to do: name the gateway, a project, or both"
	}
	if req.Project != "" && !KnownModelName(req.Model) {
		return "unknown model"
	}
	if req.Action == "teardown" && req.Project != "" && req.Model == "" {
		return ModelRequiredRefusal
	}
	if req.ReleasedImage && (req.Action != "setup" || req.Project == "") {
		return "releasedImage needs a model setup"
	}
	if !ValidExposure(req.Exposure) {
		return "exposure must be default-gateway, maas, gateway or internal"
	}
	if req.Exposure != "" && (req.Action != "setup" || req.Project == "") {
		return "exposure needs a model setup"
	}
	if (req.Exposure == ExposureGateway) != (req.GatewayRef != "") {
		return "gatewayRef goes with exposure gateway, as namespace/name"
	}
	if req.GatewayRef != "" {
		ns, name, ok := strings.Cut(req.GatewayRef, "/")
		if !ok || !ProjectNameRegex.MatchString(ns) || !gatewayNameRegex.MatchString(name) {
			return "gatewayRef must be namespace/name"
		}
	}
	if req.Gateway && req.Exposure != "" && req.Exposure != ExposureDefault {
		return "the inference gateway set up with a model is its default route: set it up on its own for another exposure"
	}
	return ""
}

// modelChanges counts the model operations that ended (set up, deleted,
// refused or failed: any of them may have changed a model). Reads cached
// for a while that show models, such as the playground's status (the
// models it offers), key on it, so the first read after a model operation
// ends is fresh.
var modelChanges atomic.Int64

// ModelChanges is the number of model operations that have ended.
func ModelChanges() int64 { return modelChanges.Load() }

// RunModels sets up or deletes the inference gateway and a model, as one
// operation with a streamed step per part: setup "check", "gateway",
// "gateway-ready", "model", "model-ready", "publish" (a model reached
// through MaaS), "callable" (the gateway steps only with Gateway, the
// model steps only with a Project); teardown "unpublish" (a model set up
// through MaaS only), "model", then "gateway";
// check "callable". Setup checks everything it writes, and dry-runs every
// write, before it writes anything.
func RunModels(c *kube.Client, req types.ModelsRequest, onStep func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
	defer modelChanges.Add(1)
	var parts []string
	if req.Action == "allow" || req.Action == "disallow" {
		parts = append(parts, fmt.Sprintf("project %s on the inference gateway", req.Project))
	} else if req.Project != "" {
		entry, _ := CatalogEntry(req.Model)
		parts = append(parts, fmt.Sprintf("model %s in %s", kube.FirstNonEmpty(entry.Name, req.Model), req.Project))
	}
	if req.Gateway {
		parts = append(parts, "inference gateway")
	}
	m := &modelsRun{c: c, emit: onStep, activity: req.Action + "-models", target: strings.Join(parts, ", ")}
	if problem := ValidateModelsRequest(req); problem != "" {
		return m.fail("check", problem, "validation", "invalid request")
	}
	var res *types.OperationResponse
	var err error
	switch req.Action {
	case "teardown":
		// Its check that the model is not published reads the MaaS record,
		// which the drop of gone publications corrects (a MaaSModelRef
		// deleted outside the tool): the drop runs first, and the result
		// names what it changed.
		logs, note := dropGoneFirst(c)
		m.logs = append(m.logs, logs...)
		res, err = m.teardown(req)
		if err == nil && res != nil && note != "" {
			res.Message = strings.TrimSpace(res.Message + " " + note)
		}
		return res, err
	case "check":
		// Changes nothing, so it drops nothing either.
		return m.check(req)
	case "disallow":
		res, err = m.disallow(req.Project)
	case "allow":
		res, err = m.allow(req.Project)
	default:
		res, err = m.setup(req)
	}
	if err != nil || res == nil || !res.Success {
		return res, err
	}
	// After a change that succeeded, never before or after a refusal,
	// which says nothing was changed: projects this tool added to the
	// gateway's list that were deleted since go off it (disallow does it
	// itself), and MaaS publications that are gone are
	// dropped (maas_prune.go). After, not before: the action read and
	// wrote the MaaS record it checked, so the drop reads it fresh.
	if req.Action == "allow" || req.Action == "setup" {
		if note := releaseGoneGatewayProjects(c); note != "" {
			res.Message = strings.TrimSpace(res.Message + note)
		}
	}
	res.Logs = append(res.Logs, ReleaseGoneMaaSProjects(c)...)
	return res, nil
}

// check is "Check again": the "Can it be called?" check of the tool's
// model, on step "callable".
func (m *modelsRun) check(req types.ModelsRequest) (*types.OperationResponse, error) {
	c := m.c
	entry, _ := CatalogEntry(req.Model)
	m.step("callable", "running", fmt.Sprintf("Calling %s in %s once", entry.Name, req.Project))
	model, found, err := ReadToolModel(c, req.Project, entry.Name)
	if err != nil {
		return m.fail("callable", fmt.Sprintf("Cannot read %s in %s: %v.", entry.Name, req.Project, err), kube.ErrorCodeFromK8sErr(err), "model read failed")
	}
	rec, err := ReadModelsRecord(c)
	if err != nil {
		return m.fail("callable", err.Error(), kube.ErrorCodeFromK8sErr(err), "record read failed")
	}
	switch {
	case !found:
		return m.fail("callable", fmt.Sprintf("Project %s has no %s.", req.Project, entry.Name), "validation", "no model")
	case !rec.Owns(model.Metadata):
		return m.fail("callable", fmt.Sprintf("%s in %s was not created by this tool, so this tool has no token of the model's own to call it with.", entry.Name, req.Project), "not_managed", "model foreign")
	}
	if cond, ok := kube.FindCondition(model.Status.Conditions, "Ready"); !ok || cond.Status != "True" {
		return m.fail("callable", fmt.Sprintf("%s in %s is not ready yet; check once it is.", entry.Name, req.Project), "not_ready", "model not ready")
	}
	return m.callable(req.Project, entry.Name, rec)
}

// callable runs the check and reports it on step "callable": a model that
// does not answer fails the operation (it stays set up).
func (m *modelsRun) callable(project, name string, rec ModelsRecord) (*types.OperationResponse, error) {
	check := checkModelCall(m.c, project, name, rec, func(line string) { m.step("callable", "running", line) })
	switch {
	case check.OK:
		m.step("callable", "success", check.Message)
	case check.Result == "not-checked":
		m.step("callable", "success", check.Message)
	default:
		return m.fail("callable", callFailureWords("The model is set up", check), "not_callable", "model not callable ("+check.Result+")")
	}
	record.Action(m.c, m.activity, m.target, true)
	return &types.OperationResponse{Success: true, Message: check.Message, Logs: m.logs}, nil
}

// allow adds project to the projects this tool's inference gateway allows
// (steps "check", "gateway"), for a model someone else deployed there (the
// dashboard). Only the Gateway is written. Someone else's gateway is
// never changed: the refusal gives RHOAI's documented step.
func (m *modelsRun) allow(project string) (*types.OperationResponse, error) {
	c := m.c
	m.step("check", "running", fmt.Sprintf("Checking the inference gateway and project %s", project))
	if _, msg, code := ProjectNamespace(c, project); msg != "" {
		return m.fail("check", msg+" Nothing was changed.", code, "project check failed")
	}
	gw, found, err := readInferenceGateway(c)
	switch {
	case err != nil:
		return m.fail("check", fmt.Sprintf("Cannot read the inference gateway: %v. Nothing was changed.%s", err, kube.TemplateHint(err)), kube.ErrorCodeFromK8sErr(err), "gateway read failed")
	case !found:
		return m.fail("check", "The inference gateway is not set up. Setting up a model sets it up, with the model's project on its list. Nothing was changed.", "prerequisites", "no gateway")
	case !gatewayOwned(gw.Metadata):
		return m.fail("check", foreignGatewayRefusal(project), "not_managed", "foreign gateway")
	}
	plan, msg, code := planGatewayAllow(c, project)
	if msg != "" {
		return m.fail("check", msg, code, "gateway check failed")
	}
	if plan == nil {
		m.step("check", "success", "Checked.")
		m.step("gateway", "success", fmt.Sprintf("The inference gateway already allows %s.", project))
		return &types.OperationResponse{Success: true, Message: fmt.Sprintf("The inference gateway already allows %s.", project), Logs: m.logs}, nil
	}
	if plan.foreign {
		return m.fail("check", foreignGatewayRefusal(project), "not_managed", "foreign gateway")
	}
	if msg, code, _ := applyInferenceGateway(c, plan, true, func(string) {}); msg != "" {
		return m.fail("check", msg, code, "gateway dry run failed")
	}
	m.step("check", "success", "The gateway is this tool's; the project exists.")
	m.step("gateway", "running", fmt.Sprintf("Adding %s to the projects the inference gateway allows", project))
	if err := recordGatewayProject(c, project); err != nil {
		return m.fail("gateway", err.Error()+" "+plan.moved.Text(), kube.ErrorCodeFromK8sErr(err), "record write failed")
	}
	written, msg, code := writeInferenceGateway(c, plan, func(line string) { m.step("gateway", "running", line) })
	if msg != "" {
		return m.fail("gateway", msg, code, "gateway list failed")
	}
	done := fmt.Sprintf("The inference gateway now allows %s; models there attach to it. Projects it allows: %s.", project, strings.Join(written.names, ", "))
	m.step("gateway", "success", done)
	slog.Info("models allow", "project", project, "user", kube.GetUser(c))
	record.Action(c, m.activity, m.target, true)
	return &types.OperationResponse{Success: true, Message: done, Logs: m.logs}, nil
}

func (m *modelsRun) teardown(req types.ModelsRequest) (*types.OperationResponse, error) {
	var done []string
	if req.Project != "" {
		entry, _ := CatalogEntry(req.Model)
		unpublished, r, err := m.unpublishMaaSOnly(req.Project, entry.Name)
		if r != nil || err != nil {
			return r, err
		}
		if unpublished {
			// The final message says what the operation changed: the
			// unpublish too, also when the delete fails after it.
			done = append(done, "Unpublished from MaaS first.")
		}
		m.step("model", "running", fmt.Sprintf("Deleting %s in %s", entry.Name, req.Project))
		res, _ := TeardownModels(m.c, req.Project, entry.Name)
		m.logs = append(m.logs, res.Logs...)
		if !res.Success {
			if m.emit != nil {
				m.emit(types.UpdateStepEvent{Step: "model", Status: "failed", Message: res.Message, ErrorCode: res.ErrorCode})
			}
			msg := res.Message
			if len(done) > 0 {
				msg = strings.Join(done, " ") + " " + msg
			}
			return &types.OperationResponse{Success: false, Message: msg, Logs: m.logs, ErrorCode: res.ErrorCode}, nil
		}
		m.step("model", "success", res.Message)
		done = append(done, res.Message)
	}
	if req.Gateway {
		m.step("gateway", "running", "Deleting the inference gateway")
		res, _ := TeardownInferenceGateway(m.c, req.Project != "")
		m.logs = append(m.logs, res.Logs...)
		if !res.Success {
			if m.emit != nil {
				m.emit(types.UpdateStepEvent{Step: "gateway", Status: "failed", Message: res.Message, ErrorCode: res.ErrorCode})
			}
			msg := res.Message
			if len(done) > 0 {
				msg = strings.Join(done, " ") + " " + msg
			}
			return &types.OperationResponse{Success: false, Message: msg, Logs: m.logs, ErrorCode: res.ErrorCode}, nil
		}
		m.step("gateway", "success", res.Message)
		done = append(done, res.Message)
	}
	return &types.OperationResponse{Success: true, Message: strings.Join(done, " "), Logs: m.logs}, nil
}

// unpublishMaaSOnly is the teardown's step "unpublish" for a model set up
// to be reached through MaaS only, or published with no route before
// (maasOnlySetup): deleting it unpublishes it first, with the MaaS tab's
// own unpublish, in the same operation. Any other published model is left
// to TeardownModels, which refuses it. Fail closed: a check or an
// unpublish that does not succeed stops the teardown before the model is
// deleted. unpublished: the unpublish succeeded and changed something
// (not when it found the model no longer published).
func (m *modelsRun) unpublishMaaSOnly(project, name string) (bool, *types.OperationResponse, error) {
	only, err := maasOnlySetup(m.c, project, name)
	if err != nil {
		r, err := m.fail("unpublish", fmt.Sprintf("Cannot check whether %s in %s is published to MaaS; nothing was deleted: %v.", name, project, err), kube.ErrorCodeFromK8sErr(err), "maas check failed")
		return false, r, err
	}
	if !only {
		return false, nil, nil
	}
	m.step("unpublish", "running", "The model is reached through MaaS only, so it is unpublished first")
	pub := &Run{Client: m.c, Activity: "unpublish-maas", Target: fmt.Sprintf("model %s in %s", name, project)}
	pub.Emit = m.innerSteps("unpublish")
	res, err := pub.unpublish(project, name, true)
	if err != nil {
		return false, nil, err
	}
	m.logs = append(m.logs, res.Logs...)
	if !res.Success {
		r, err := m.fail("unpublish", res.Message+" The model was not deleted.", kube.FirstNonEmpty(res.ErrorCode, "partial_failure"), "unpublish failed")
		return false, r, err
	}
	m.step("unpublish", "success", res.Message)
	return !pub.nothingToUndo, nil, nil
}

// modelPlan is what a model setup will write, decided before any write.
type modelPlan struct {
	entry    CatalogModel
	project  string
	preset   string
	image    ImagePlan
	hardware HardwareProfile
	obj      map[string]any
	current  kube.ObjectMeta
	found    bool
	// rec is the tool's record of its models, as read by the plan.
	rec ModelsRecord
	// token is which token-authentication objects are missing (models_token.go).
	token tokenPlan
	// ephemeral: the model requests ephemeral storage for its download.
	ephemeral bool
	// exp is how the model is reached (models_exposure.go); published: it
	// is published to MaaS already (or routed through its gateway); publish:
	// the setup publishes it (a model reached through MaaS with no recorded
	// publication).
	exp       ExposurePlan
	published bool
	publish   bool
	// depNote is what KServe's dependency check names that does not stop
	// this model (Dependencies.Note), "" for nothing.
	depNote string
	// moved names what this run's preflights moved to server-side apply
	// (envkit.MovedRecords), which persists even in a dry run: the model,
	// and in a cluster-admin's setup the gateway objects before it.
	moved envkit.MovedRecords
}

// nothingChanged ends the message of a run that stopped before the
// model's real write (envkit.NothingChangedText); p may be nil (no model
// part).
func (p *modelPlan) nothingChanged() string {
	if p == nil {
		return envkit.NothingChangedText()
	}
	return p.moved.Text()
}

// nothingChanged ends the message of a setup that stopped before its real
// writes: what its preflights moved (the model plan holds the gateway's
// moves too, setupCheck).
func (s *modelsSetup) nothingChanged() string {
	if s.mp == nil && s.gw != nil {
		return s.gw.moved.Text()
	}
	return s.mp.nothingChanged()
}

// modelsSetup is what Set up's check step planned, and the summary the
// steps after it add to.
type modelsSetup struct {
	// gw: the inference gateway part; allow: the project added to this
	// tool's existing gateway for the model.
	gw, allow *gatewayPlan
	mp        *modelPlan
	summary   []string
}

// setup sets up the inference gateway, a model, or both. Steps: "check",
// "gateway", "gateway-ready", "model", "model-ready", "callable". Each part
// returns nil, nil to go on.
func (m *modelsRun) setup(req types.ModelsRequest) (*types.OperationResponse, error) {
	c := m.c
	s := &modelsSetup{}
	// Under the cluster lock: an earlier create that could not be
	// recorded is adopted (or forgotten) before anything is read.
	resolveModelsPending(c, req.Project)
	if r, err := m.setupCheck(req, s); r != nil || err != nil {
		return r, err
	}
	if s.gw != nil {
		if r, err := m.setupGateway(req, s); r != nil || err != nil {
			return r, err
		}
	}
	if s.mp != nil {
		if r, err := m.setupModelApply(s); r != nil || err != nil {
			return r, err
		}
		if r, err := m.setupModelReady(s); r != nil || err != nil {
			return r, err
		}
	}
	slog.Info("models setup", "target", m.target, "user", kube.GetUser(c))
	record.Action(c, "setup-models", m.target, true)
	return &types.OperationResponse{Success: true, Message: strings.Join(s.summary, " "), Logs: m.logs}, nil
}

// setupCheck plans the gateway and the model parts into s and dry-runs
// every write.
func (m *modelsRun) setupCheck(req types.ModelsRequest, s *modelsSetup) (*types.OperationResponse, error) {
	c := m.c
	m.step("check", "running", "Checking what every part needs")
	var notes []string

	// The gateway part.
	var gw *gatewayPlan
	if req.Gateway {
		var add []string
		if req.Project != "" {
			add = []string{req.Project}
		}
		plan, msg, code := planInferenceGateway(c, add)
		if msg != "" {
			return m.fail("check", msg, code, "gateway check failed")
		}
		gw = plan
	}

	// The model part. A model behind this tool's existing gateway: its
	// project is added to the gateway's list first, when it is not on it.
	// Any other gateway is used as it is.
	var mp *modelPlan
	var allow *gatewayPlan
	if req.Project != "" {
		plan, msg, code := m.planModel(req, gw)
		if msg != "" {
			return m.fail("check", msg, code, "model check failed")
		}
		mp = plan
		if gw == nil && mp.exp.toolGateway {
			if allow, msg, code = planGatewayAllow(c, mp.project); msg != "" {
				return m.fail("check", msg, code, "gateway check failed")
			}
			if allow != nil && allow.foreign {
				allow = nil // planModel checked that it admits the project
			}
		}
		if warning := ModelCapacityWarning(c, mp.entry, mp.project); warning != "" {
			notes = append(notes, warning+" It may stay pending until a node is added or other workloads stop; the setup still runs.")
		}
		if warning := quotaWarning(c, mp.project, mp.entry, mp.ephemeral); warning != "" {
			notes = append(notes, warning)
		}
		if mp.depNote != "" {
			notes = append(notes, mp.depNote)
		}
	}

	// Every write, as a server-side dry run, before any real one.
	for _, plan := range []*gatewayPlan{gw, allow} {
		if plan != nil && !plan.foreign {
			if msg, code, _ := applyInferenceGateway(c, plan, true, func(string) {}); msg != "" {
				return m.fail("check", msg, code, "gateway dry run failed")
			}
		}
	}
	if mp != nil {
		// What the gateway's dry runs moved, the model's messages name too.
		for _, plan := range []*gatewayPlan{gw, allow} {
			if plan != nil {
				mp.moved.Merge(plan.moved)
			}
		}
		if msg, code := m.applyModel(mp, true); msg != "" {
			return m.fail("check", msg, code, "model dry run failed")
		}
		if _, msg, code := applyModelToken(c, mp.project, mp.entry.Name, mp.current.UID, mp.token, true); msg != "" {
			return m.fail("check", msg+" "+mp.nothingChanged(), code, "token dry run failed")
		}
	}
	m.step("check", "success", strings.TrimSpace("Everything the parts need is there. "+strings.Join(notes, " ")))
	s.gw, s.mp, s.allow = gw, mp, allow
	return nil, nil
}

// setupGateway creates the inference gateway and waits for it, or uses one
// someone else made as it is.
func (m *modelsRun) setupGateway(req types.ModelsRequest, s *modelsSetup) (*types.OperationResponse, error) {
	c, gw := m.c, s.gw
	if gw.foreign {
		msg := fmt.Sprintf("Gateway %s/%s already exists and was not created by this tool: models use it as it is, and this tool does not change it.", inferenceGatewayNamespace, inferenceGatewayName)
		m.step("gateway", "success", msg)
		m.step("gateway-ready", "success", "Not checked: the existing gateway's health is shown on the Models tab.")
		s.summary = append(s.summary, "The existing inference gateway is used.")
	} else {
		m.step("gateway", "running", "Creating the inference gateway")
		if listed, _ := gw.gateway.listedNamespaces(); req.Project != "" && !slices.Contains(listed, req.Project) {
			if err := recordGatewayProject(c, req.Project); err != nil {
				return m.fail("gateway", err.Error()+" "+s.nothingChanged(), kube.ErrorCodeFromK8sErr(err), "record write failed")
			}
		}
		written, msg, code := writeInferenceGateway(c, gw, func(line string) { m.step("gateway", "running", line) })
		if msg != "" {
			return m.fail("gateway", msg, code, "gateway apply failed")
		}
		m.step("gateway", "success", fmt.Sprintf("GatewayClass, ConfigMap and Gateway %s/%s applied; external hostname %s. Projects it allows: %s.", inferenceGatewayNamespace, inferenceGatewayName, gw.host, strings.Join(written.names, ", ")))
		m.step("gateway-ready", "running", "Waiting for the gateway and its load balancer")
		ready, dns, problem, pending, err := waitInferenceGateway(c, gw.host, func(line string) { m.step("gateway-ready", "running", line) })
		switch {
		case err != nil:
			return m.fail("gateway-ready", fmt.Sprintf("Stopped waiting for the gateway: %v. It was created; the Models tab shows its state.", err), kube.FirstNonEmpty(kube.ErrorCodeFromK8sErr(err), "cancelled"), "gateway wait failed")
		case problem != "":
			return m.fail("gateway-ready", problem+" Its objects were created; delete the gateway to remove them.", "not_ready", "gateway not accepted")
		case !ready:
			return m.fail("gateway-ready", gatewayNoAddressText(inferenceGatewayName, inferenceGatewayReadyTimeout, pending)+inferenceGatewayFailedAfter, "not_ready", "gateway has no address")
		case dns == "published":
			m.step("gateway-ready", "success", "Ready: "+gatewayDNSNote(inferenceGatewayName, gw.host, dns))
		default:
			m.step("gateway-ready", "success", "Ready; "+gatewayDNSNote(inferenceGatewayName, gw.host, dns))
		}
		s.summary = append(s.summary, "The inference gateway is set up.")
	}
	return nil, nil
}

// inferenceGatewayFailedAfter ends setup's message when the inference
// gateway it created cannot be reached from outside the cluster.
const inferenceGatewayFailedAfter = " Its objects were created and no model was set up: delete the gateway to remove them. A model can still be set up reached only inside the cluster, which needs no gateway."

// setupModelApply adds the model's project to this tool's gateway when it
// needs it, then applies the model and its token objects.
func (m *modelsRun) setupModelApply(s *modelsSetup) (*types.OperationResponse, error) {
	c, mp, allow := m.c, s.mp, s.allow
	if allow != nil {
		m.step("model", "running", fmt.Sprintf("Adding %s to the projects the inference gateway allows", mp.project))
		if err := recordGatewayProject(c, mp.project); err != nil {
			return m.fail("model", err.Error()+" "+mp.nothingChanged(), kube.ErrorCodeFromK8sErr(err), "record write failed")
		}
		if _, msg, code := writeInferenceGateway(c, allow, func(line string) { m.step("model", "running", line) }); msg != "" {
			return m.fail("model", msg, code, "gateway list failed")
		}
	}
	m.step("model", "running", fmt.Sprintf("Creating %s in %s (%s)", mp.entry.DisplayName, mp.project, mp.image.describe()))
	if msg, code := m.applyModel(mp, false); msg != "" {
		return m.fail("model", msg, code, "model apply failed")
	}
	if msg, code := m.applyToken(mp); msg != "" {
		return m.fail("model", msg, code, "token apply failed")
	}
	listed := ""
	if allow != nil {
		listed = fmt.Sprintf(" %s was added to the projects the inference gateway allows.", mp.project)
	}
	m.step("model", "success", fmt.Sprintf("LLMInferenceService %s/%s applied, on preset %s with %s. Reached %s.%s%s", mp.project, mp.entry.Name, mp.preset, mp.image.describe(), exposureWords(mp.exp), tokenWords(mp.project, mp.entry.Name, mp.token), listed))
	return nil, nil
}

// setupModelReady waits for the model (publishing it first when it is
// reached through MaaS), then calls it once.
func (m *modelsRun) setupModelReady(s *modelsSetup) (*types.OperationResponse, error) {
	c, mp := m.c, s.mp
	m.step("model-ready", "running", "Waiting for the model to start (typically 3 to 5 minutes the first time)")
	// The wait ends 30 s before the operation's deadline; for a model
	// published next, also the publication's route wait and 30 s for its
	// writes before it, so a deadline never cuts a publication in half.
	reserve := 30 * time.Second
	if mp.publish {
		reserve += maasRouteTimeout + 30*time.Second
	}
	timeout := modelReadyTimeout
	if dl, ok := c.Context().Deadline(); ok {
		if left := kube.Clock().Until(dl) - reserve; left < timeout {
			timeout = left
		}
	}
	// A model reached through MaaS is Ready only once published (its
	// route needs the MaaS gateway to admit the project): its workload
	// is waited on, then it is published. A server still starting when
	// the wait ends is published too (the MaaS docs order: deploy, admit
	// the namespace, add the MaaSModelRef; Ready is not asked first), or
	// it could never become Ready; a failed start or a failing image pull
	// is not.
	publish := mp.publish
	res := waitModelReady(c, mp.project, mp.entry.Name, mp.image.Kind == "preset", publish, timeout, func(line string) { m.step("model-ready", "running", line) })
	if res.err == nil && res.problem == "" && res.pulling == "" && publish {
		if res.ready {
			m.step("model-ready", "success", "The model's server runs; publishing it to MaaS gives it its route.")
		} else {
			m.step("model-ready", "success", fmt.Sprintf("Created; its server is still starting after %s. Publishing it to MaaS now gives it its route, so it becomes Ready once its server runs; the Models tab shows its state and the reason if it cannot start.", ClockText(timeout)))
		}
		if r, err := m.publishToMaaS(mp.project, mp.entry.Name, !res.ready); r != nil || err != nil {
			return r, err
		}
		res.url = ""
	}
	switch {
	case res.err != nil:
		return m.fail("model-ready", fmt.Sprintf("Stopped waiting for the model: %v. It was created; the Models tab shows its state.", res.err), kube.FirstNonEmpty(kube.ErrorCodeFromK8sErr(res.err), "cancelled"), "model wait failed")
	case res.imageMissing:
		return m.fail("model-ready", "The model cannot start: the runtime image that the cluster preset names (container main) is not in the registry (this nightly build's runtime image is not published yet). Use the newest released Red Hat image instead: the Models tab offers it, and it replaces only the model's runtime image. Technical details: "+res.problem, "image_unavailable", "preset image missing")
	case res.imageMaybeMissing:
		return m.fail("model-ready", "The model cannot start: "+res.problem+" A registry answered that the runtime image does not exist (\"manifest unknown\"): if this nightly build's runtime image is not published yet, use the newest released Red Hat image instead: the Models tab offers it, and it replaces only the model's runtime image.", "image_unavailable", "preset image may be missing")
	case res.problem != "":
		return m.fail("model-ready", "The model cannot start: "+res.problem+" It was created; delete it from the Models tab, or fix the cause and set it up again.", "not_ready", "model not starting")
	case !res.ready && res.pulling != "":
		// The wait ended while a failing pull was still in its grace
		// window: what to check is not lost.
		then := "it starts once the pull succeeds."
		if publish {
			// Not published while its image cannot be pulled: Set up
			// again publishes it once the pull succeeds.
			then = "it is not published to MaaS while its image cannot be pulled, so it has no route yet: once the pull succeeds, Set up again on the Models tab (or Resume, in an environment recipe run) publishes it."
		}
		return m.fail("model-ready", fmt.Sprintf("Created, but not ready after %s: its image pull is still failing. %s It stays set up; %s", ClockText(timeout), res.pulling, then), "not_ready", "image pull failing")
	case !res.ready:
		if publish {
			// Published above: the step said so before the publish.
			s.summary = append(s.summary, fmt.Sprintf("The model in %s is published to MaaS and still starting.", mp.project))
		} else {
			m.step("model-ready", "success", fmt.Sprintf("Created, but not ready after %s. It may still start; the Models tab shows its state and the reason if it cannot.", ClockText(timeout)))
			s.summary = append(s.summary, fmt.Sprintf("The model in %s is still starting.", mp.project))
		}
		m.step("callable", "success", "Not checked: the model is not ready yet. Check again on the Models tab once it is.")
	default:
		if !publish {
			m.step("model-ready", "success", fmt.Sprintf("Ready at %s.", kube.FirstNonEmpty(res.url, "its address")))
		}
		// Ready is not enough: one request through the way it is
		// reached tells whether a caller gets an answer.
		m.step("callable", "running", "Calling the model once, as a user would")
		// The record as written by this setup (the token's UID).
		rec, err := ReadModelsRecord(c)
		if err != nil {
			rec = mp.rec
		}
		check := checkModelCall(c, mp.project, mp.entry.Name, rec, func(line string) { m.step("callable", "running", line) })
		if check.Result == "unauthenticated" {
			m.step("callable", "running", fmt.Sprintf("It answered a request without a token; asking again for up to %s before taking it off the gateway", ClockText(unauthenticatedConfirmWindow)))
			check = closeOpenModel(c, mp.project, mp.entry.Name, mp.current.UID, mp.entry.Type, gatewayKey(mp.exp.gwNS, mp.exp.gwName), mp.exp.toolGateway, check)
			if check.Result == "unauthenticated" && strings.Contains(check.Message, "Setup took it off the gateway") {
				return m.fail("callable", check.Message, "not_callable", "model not callable (unauthenticated, taken off the gateway)")
			}
		}
		if !check.OK && check.Result != "not-checked" {
			return m.fail("callable", callFailureWords(fmt.Sprintf("%s is ready in %s", mp.entry.DisplayName, mp.project), check)+" It stays set up; check again on the Models tab after fixing the cause.", "not_callable", "model not callable ("+check.Result+")")
		}
		m.step("callable", "success", check.Message)
		s.summary = append(s.summary, fmt.Sprintf("%s is ready in %s. %s", mp.entry.DisplayName, mp.project, check.Message))
	}
	return nil, nil
}

// planModel checks everything a model setup needs: the project, KServe and
// its LLM dependencies, the API, the CPU preset, the gateway, an existing
// model of that name, and the image. It returns a refusal, or "".
func (m *modelsRun) planModel(req types.ModelsRequest, gw *gatewayPlan) (*modelPlan, string, string) {
	c := m.c
	entry, _ := CatalogEntry(req.Model)
	labels, msg, code := ProjectNamespace(c, req.Project)
	if msg != "" {
		return nil, msg + " Nothing was changed.", code
	}
	// What stops every exposure first; the rest once the exposure is known.
	dsc, dscErr := rhoai.ReadFirstDSC(c)
	if dscErr == nil {
		block, deps := ModelsBlock(dsc, "")
		if block != nil {
			return nil, block.Reason + " Nothing was changed.", "prerequisites"
		}
		if deps == "" {
			m.step("check", "running", fmt.Sprintf("The DataScienceCluster does not report %s; continuing (unknown is not a failure).", LLMDependenciesCondition))
		}
	}
	if v := rhoai.ServedVersions(c, llmisvcGroup, nil); v.Discovered && !slices.Contains(v.Versions, "v1alpha2") {
		return nil, fmt.Sprintf("This cluster's KServe does not serve LLMInferenceService %s (served: %s), which is the shape this tool writes. Nothing was changed.", llmisvcAPIVersion, strings.Join(v.Versions, ", ")), "prerequisites"
	}
	preset := discoverCPUPreset(c)
	if preset.problem != "" {
		return nil, preset.problem + " Nothing was changed.", "prerequisites"
	}

	existing, found, err := ReadToolModel(c, req.Project, entry.Name)
	if err != nil {
		return nil, fmt.Sprintf("Cannot read LLMInferenceService %s/%s: %v. Nothing was changed.%s", req.Project, entry.Name, err, kube.TemplateHint(err)), kube.ErrorCodeFromK8sErr(err)
	}
	rec, err := ReadModelsRecord(c)
	if err != nil {
		return nil, err.Error() + " Nothing was changed.", kube.ErrorCodeFromK8sErr(err)
	}
	if found && !rec.Owns(existing.Metadata) {
		return nil, fmt.Sprintf("Project %s already has an LLMInferenceService named %s that this tool did not create. It was left unchanged.", req.Project, entry.Name), "not_managed"
	}
	if found && existing.Metadata.Terminating() {
		return nil, fmt.Sprintf("The model %s in %s is still being deleted. Wait until it is gone, then set it up again.", entry.Name, req.Project), "terminating"
	}
	// A retired model is set up again only in place: over this tool's
	// own model of it (owned, checked above), exactly as its entry says.
	if entry.Retired && !found {
		return nil, RetiredModelRefusal(entry.Name) + " Nothing was changed.", "validation"
	}
	exp, msg, code := m.planModelExposure(req, labels, entry, gw, existing, found)
	if msg != "" {
		return nil, msg, code
	}
	depNote := ""
	if dscErr == nil {
		if block, _ := ModelsBlock(dsc, exp.Exposure); block != nil {
			return nil, block.Reason + " Nothing was changed.", "prerequisites"
		}
		depNote, _ = ReadDependencies(dsc.Object, DependencyInstalls(exp.Exposure)).Note()
	}
	var prev *LLMISvcObject
	if found {
		prev = &existing
	}
	img, err := PlanModelImage(c, preset.image, req.ReleasedImage, prev, true)
	if err != nil {
		return nil, err.Error() + " Nothing was changed.", "prerequisites"
	}
	if img.Reason != "" {
		m.step("check", "running", "Image: "+img.Reason)
	}
	modelUID := ""
	if found {
		modelUID = existing.Metadata.UID
	}
	tok, msg, code := planModelToken(c, req.Project, entry.Name, modelUID, rec[ModelRecordKey(req.Project, entry.Name)].TokenSecretUID)
	if msg != "" {
		return nil, msg, code
	}
	published, publish := false, exp.Exposure == ExposureMaaS
	if found {
		if published, err = MaaSPublishedIn(c, req.Project, entry.Name); err != nil {
			return nil, fmt.Sprintf("Cannot check whether %s in %s is published to MaaS: %v. Nothing was changed.", entry.Name, req.Project, err), kube.ErrorCodeFromK8sErr(err)
		}
		// A model reached through MaaS is published again when no
		// publication is recorded: its publish, part of its setup, stopped
		// before it recorded one (the model is on the MaaS gateway alone).
		if publish && published {
			maasRec, err := ReadMaaSRecord(c)
			if err != nil {
				return nil, fmt.Sprintf("Cannot check whether %s in %s is published to MaaS: %v. Nothing was changed.", entry.Name, req.Project, err), kube.ErrorCodeFromK8sErr(err)
			}
			publish = !maasRec.IsPublished(req.Project, entry.Name)
		}
	}
	ephemeral := modelVolumeIsEmptyDir(c)
	hw, why, refusal := pickHardwareProfile(c, req.Project, entry)
	if refusal != "" {
		return nil, refusal + " Nothing was changed.", "validation"
	}
	if hw.Name != "" {
		m.step("check", "running", fmt.Sprintf("Hardware profile: %s/%s, as the dashboard records it.", hw.Namespace, hw.Name))
	} else {
		m.step("check", "running", "Hardware profile: none, because "+why+`. The dashboard's Deployments table then shows "No hardware profile" for the model, and its details "Hardware profile: Unknown"; the model runs as set up.`)
	}
	return &modelPlan{entry: entry, project: req.Project, preset: preset.name, image: img, hardware: hw,
		obj: ModelManifest(req.Project, entry, preset.name, img, hw, published, ephemeral, exp), current: existing.Metadata, found: found, rec: rec, token: tok, ephemeral: ephemeral,
		exp: exp, published: published, publish: publish, depNote: depNote}, "", ""
}

// applyRetiredModel writes the manifest of a retired model over the model
// the plan checked, and never creates it. Like EnsureToolObject it first
// upgrades the tool's field ownership to server-side apply (for real in a
// dry run too, unlike kubectl's dry run, so the dry run tests the real
// write: EnsureToolObject), then sends one
// server-side apply (force, the tool's field manager), so it merges as a
// normal setup does: fields other managers own (a nodeSelector,
// tolerations or volumes on the pod template) stay, and a field the tool
// applied before and no longer applies (a conditional annotation) is
// removed. Unlike EnsureToolObject the apply carries metadata.uid as well
// as metadata.resourceVersion, and nothing is created or retried: the API
// server answers 409 for a model deleted since (an apply with a UID never
// creates), 422 for one replaced by another of that name (the UID is
// immutable) and 409 for one changed since (live on OpenShift,
// 2026-11-30). A model changed since the plan is not written over with the
// stale plan: the setup stops and asks for a fresh one.
func applyRetiredModel(c *kube.Client, path, desc string, p *modelPlan, dryRun bool) (string, string) {
	sent := p.current
	upgraded, wrote, err := envkit.UpgradeToolFieldOwnership(c, path, sent)
	p.moved.NoteUpgrade(desc, wrote, err)
	if err != nil {
		return retiredWriteFailed(c, desc, p, sent, fmt.Errorf("upgrade the field ownership of %s to server-side apply: %w", desc, err), dryRun)
	}
	if upgraded.UID != sent.UID {
		return retiredChanged(desc, p), "conflict"
	}
	// The upgrade is persisted in a dry run too, on purpose: a dry-run
	// apply over the tool's old Update entry can fail with 422 where the
	// real write would not (EnsureToolObject; kubectl's dry run persists
	// nothing). The real write is guarded by the version it left.
	p.current, sent = upgraded, upgraded
	obj := make(map[string]any, len(p.obj))
	maps.Copy(obj, p.obj)
	meta := map[string]any{}
	if m, ok := p.obj["metadata"].(map[string]any); ok {
		maps.Copy(meta, m)
	}
	meta["uid"], meta["resourceVersion"] = sent.UID, sent.ResourceVersion
	obj["metadata"] = meta
	var out []byte
	if dryRun {
		out, _, err = c.DryRunApply(path, obj)
	} else {
		out, _, err = c.Apply(path, obj)
	}
	if err != nil {
		return retiredWriteFailed(c, desc, p, sent, err, dryRun)
	}
	if !dryRun {
		if m, perr := kube.ParseObjectMeta(out); perr == nil && m.UID == sent.UID && m.ResourceVersion != "" {
			p.current = m
		}
	}
	return "", ""
}

// retiredWriteFailed says why the write of a retired model (guarded by
// sent) failed. A 404, 409 or 422 is told apart by reading the model
// again, never by the error's text: a model gone is gone, one with another
// UID, a newer resourceVersion or being deleted changed; anything else (a
// model that did not change, which the API server rejects) is the error.
func retiredWriteFailed(c *kube.Client, desc string, p *modelPlan, sent kube.ObjectMeta, err error, dryRun bool) (string, string) {
	if kube.IsK8sNotFound(err) || kube.IsK8sConflict(err) || kube.IsK8sError(err, http.StatusUnprocessableEntity) {
		now, found, rerr := ReadToolModel(c, p.project, p.entry.Name)
		switch {
		case rerr != nil:
		case !found:
			return fmt.Sprintf("%s is gone: it was deleted while it was being set up again. A retired model is set up again only in place, so nothing was created.", desc), "conflict"
		case now.Metadata.UID != sent.UID || now.Metadata.ResourceVersion != sent.ResourceVersion || now.Metadata.Terminating():
			return retiredChanged(desc, p), "conflict"
		}
	}
	if dryRun {
		return fmt.Sprintf("The API server rejects %s: %v. %s%s", desc, err, p.nothingChanged(), kube.TemplateHint(err)), kube.ErrorCodeFromK8sErr(err)
	}
	return fmt.Sprintf("Failed to apply %s: %v.%s", desc, err, kube.TemplateHint(err)), kube.ErrorCodeFromK8sErr(err)
}

func retiredChanged(desc string, p *modelPlan) string {
	return fmt.Sprintf("%s changed while it was being set up again, so it was not written over. Review it and try again. %s", desc, p.nothingChanged())
}

// applyModel writes the model (a server-side dry run when dryRun).
func (m *modelsRun) applyModel(p *modelPlan, dryRun bool) (string, string) {
	c := m.c
	path, _ := ToolModelPath(p.project, p.entry.Name)
	createPath := envkit.WithToolFieldManager(rhoai.NamespacedPath("serving.kserve.io/v1alpha2", "llminferenceservices", p.project, ""))
	project, name := p.project, p.entry.Name
	desc := fmt.Sprintf("LLMInferenceService %s/%s", p.project, p.entry.Name)
	// A retired model is set up again only in place: one apply to the
	// very model the plan checked, which never creates (applyRetiredModel).
	if p.entry.Retired {
		if !p.found || p.current.UID == "" {
			return RetiredModelRefusal(name) + " Nothing was changed.", "validation"
		}
		return applyRetiredModel(c, path, desc, p, dryRun)
	}
	read := func() (kube.ObjectMeta, bool, error) {
		obj, found, err := ReadToolModel(c, project, name)
		return obj.Metadata, found, err
	}
	ensure := func(obj map[string]any) (string, error) {
		action, meta, found, err := envkit.EnsureToolObject(c, desc, path, createPath, obj, p.current, p.found, read, p.rec.Owns, dryRun, &p.moved)
		p.current, p.found = meta, found
		return action, err
	}
	var err error
	if dryRun || p.found {
		_, err = ensure(p.obj)
	} else {
		// Its UID is what makes it the tool's (models_record.go): a model
		// that cannot be recorded would be nobody's, so the create goes
		// through a pending create (record.CreateTracked).
		res := record.CreateTracked(c, record.TrackedCreate{Kind: modelPending(), Project: project, Name: name, Entry: ModelRecordKey(project, name), Object: p.obj,
			Create: func(obj map[string]any) (kube.ObjectMeta, bool, error) {
				action, err := ensure(obj)
				return p.current, action == "created", err
			},
			Undo: func(uid string) error {
				_, err := kube.DeleteWithUID(c, path, uid)
				return err
			},
		})
		switch res.Outcome {
		case record.TrackedNotStarted:
			return fmt.Sprintf("%s was not created: %s", desc, record.ErrorSentence(c, res.Err)), record.ErrorCode(res.Err)
		case record.TrackedCreateFailed:
			err = res.Err
			if res.Kept {
				return fmt.Sprintf("Failed to apply %s: %v.%s", desc, err, record.PendingKeptNote), kube.ErrorCodeFromK8sErr(err)
			}
		case record.TrackedKept:
			return record.NotRecordedNorUndone(desc, res.Err, res.UndoErr), record.ErrorCode(res.Err)
		case record.TrackedUndone:
			return fmt.Sprintf("%s was created, but this tool could not record it as its own (%s), so it was deleted again. Set up again to retry.", desc, record.ErrorText(c, res.Err)), record.ErrorCode(res.Err)
		case record.TrackedRecorded:
			p.current, p.found = res.Meta, true
			p.rec[ModelRecordKey(res.Meta.Namespace, res.Meta.Name)] = RecordedModel{UID: res.Meta.UID}
		}
	}
	if err == nil {
		return "", ""
	}
	code := kube.ErrorCodeFromK8sErr(err)
	var foreign *envkit.ForeignObjectError
	switch {
	case errors.As(err, &foreign):
		code = "not_managed"
	case errors.Is(err, envkit.ErrObjectChanged) || kube.IsK8sConflict(err):
		code = "conflict"
	}
	if dryRun {
		return fmt.Sprintf("The API server rejects %s: %v. %s%s", desc, err, p.nothingChanged(), kube.TemplateHint(err)), code
	}
	return fmt.Sprintf("Failed to apply %s: %v. Set up again to retry.%s", desc, err, kube.TemplateHint(err)), code
}

// applyToken makes the model's missing token objects, owned by it, and
// records the Secret's UID; a Secret that cannot be recorded is deleted
// again, so the next setup does not find it as someone else's.
func (m *modelsRun) applyToken(p *modelPlan) (string, string) {
	c := m.c
	if p.current.UID == "" {
		return fmt.Sprintf("The UID of LLMInferenceService %s/%s is not known, so its token authentication was not made. Set up again.", p.project, p.entry.Name), "internal"
	}
	secretUID, msg, code := applyModelToken(c, p.project, p.entry.Name, p.current.UID, p.token, false)
	if msg != "" {
		return msg + " The model was set up; set up again to finish its token authentication.", code
	}
	if secretUID == "" {
		return "", ""
	}
	if err := recordTokenSecret(c, p.project, p.entry.Name, secretUID); err != nil {
		path := tokenSecretPathOf(p.project, p.entry.Name)
		if _, delErr := kube.DeleteWithUID(c, path, secretUID); delErr != nil && !kube.IsK8sNotFound(delErr) {
			slog.Warn("cannot delete the unrecorded token Secret; garbage collection removes it with the model", "error", delErr)
		}
		return fmt.Sprintf("Secret %s/%s was created, but this tool could not record it (%s), so it was deleted again. Set up again to retry.", p.project, tokenSecretName(p.entry.Name), record.ErrorText(c, err)), record.ErrorCode(err)
	}
	return "", ""
}

// maasPublishedDeleteReason is why Delete model refuses name in project:
// it is published on the MaaS tab, which unpublishes it.
func maasPublishedDeleteReason(project, name string) string {
	return fmt.Sprintf("%s in %s is published to Models as a Service. Unpublish it on the MaaS tab first.", name, project)
}

// TeardownModels deletes the catalog models named (every catalog model
// when none is) that this tool created in project, and waits (bounded)
// until KServe's finalizer has removed them, so the gateway they used can
// go next. Models of the same name it did not create are left alone.
func TeardownModels(c *kube.Client, project string, names ...string) (*types.OperationResponse, error) {
	defer modelChanges.Add(1)
	resolveModelsPending(c, project)
	logs := []string{}
	detail := "project=" + project
	if len(names) > 0 {
		detail += " model=" + strings.Join(names, ",")
	}
	fail := func(msg, code, activity string) (*types.OperationResponse, error) {
		record.Action(c, "teardown-model", fmt.Sprintf("%s (%s)", detail, activity), false)
		return &types.OperationResponse{Success: false, Message: msg, Logs: logs, ErrorCode: code}, nil
	}
	var entries []CatalogModel
	for _, entry := range ModelCatalog {
		if len(names) == 0 || slices.Contains(names, entry.Name) {
			entries = append(entries, entry)
		}
	}
	// A published model is unpublished first (MaaS tab): its MaaSModelRef
	// and access entries would point at nothing.
	for _, entry := range entries {
		if published, err := MaaSPublishedIn(c, project, entry.Name); err != nil {
			return fail(fmt.Sprintf("Cannot check whether %s in %s is published to MaaS; nothing was deleted: %v.", entry.Name, project, err), kube.ErrorCodeFromK8sErr(err), "maas check failed")
		} else if published {
			// A MaaSModelRef someone else made has no Unpublish on the
			// MaaS tab (it is left alone): it is theirs to remove.
			ref, found, err := readMaaSModelRef(c, project, entry.Name)
			if err == nil && found && !ToolOwned(ref.Metadata) {
				return fail(fmt.Sprintf("MaaSModelRef %s in %s, which this tool did not create, points at the model. Whoever made it removes it first (the MaaS tab leaves it alone); nothing was deleted.", entry.Name, project), "in_use", "foreign maas model ref")
			}
			// Its MaaSModelRef went outside the tool and the background
			// check took it out of MaaS (the record no longer lists it):
			// only the model's routing is left, which goes with it.
			if err == nil && !found {
				if maasRec, err := ReadMaaSRecord(c); err == nil && !maasRec.IsPublished(project, entry.Name) {
					continue
				}
			}
			return fail(strings.TrimSuffix(maasPublishedDeleteReason(project, entry.Name), ".")+"; nothing was deleted.", "in_use", "published to maas")
		}
	}
	rec, err := ReadModelsRecord(c)
	if err != nil {
		return fail(err.Error()+" Nothing was deleted.", kube.ErrorCodeFromK8sErr(err), "record read failed")
	}
	var deleted, kept, forget []string
	// The record is updated once at the end, also when a step fails: a
	// model that is gone needs no entry.
	defer func() {
		if err := forgetModels(c, forget...); err != nil {
			slog.Warn("cannot update the models record", "error", err)
		}
	}()
	for _, entry := range entries {
		model, found, err := ReadToolModel(c, project, entry.Name)
		if err != nil {
			return fail(fmt.Sprintf("Cannot read LLMInferenceService %s/%s; nothing was deleted: %v.%s", project, entry.Name, err, kube.TemplateHint(err)), kube.ErrorCodeFromK8sErr(err), "read failed")
		}
		if !found {
			forget = append(forget, ModelRecordKey(project, entry.Name))
			continue
		}
		if !rec.Owns(model.Metadata) {
			kept = append(kept, entry.Name)
			continue
		}
		path, _ := ToolModelPath(project, entry.Name)
		if !model.Metadata.Terminating() {
			logs = append(logs, deleteModelToken(c, project, entry.Name, model.Metadata.UID, rec[ModelRecordKey(project, entry.Name)].TokenSecretUID)...)
			logs = append(logs, fmt.Sprintf("Deleting LLMInferenceService %s/%s", project, entry.Name))
			if _, err := kube.DeleteWithUID(c, path, model.Metadata.UID); err != nil && !kube.IsK8sNotFound(err) {
				code := kube.ErrorCodeFromK8sErr(err)
				if kube.IsK8sConflict(err) {
					code = "conflict"
				}
				return fail(fmt.Sprintf("Failed to delete LLMInferenceService %s/%s: %v.%s", project, entry.Name, err, kube.TemplateHint(err)), code, "delete failed")
			}
		}
		gone, err := kube.WaitForDeletion(c, path, modelDeleteTimeout, modelDeletePoll)
		if err != nil {
			return fail(fmt.Sprintf("The model %s/%s is being deleted, but whether it is gone cannot be checked: %v.", project, entry.Name, err), kube.FirstNonEmpty(kube.ErrorCodeFromK8sErr(err), "in_progress"), "wait failed")
		}
		if !gone {
			note := ""
			if latest, ok, err := ReadToolModel(c, project, entry.Name); err == nil && ok && len(latest.Metadata.Finalizers) > 0 {
				note = fmt.Sprintf(" It waits on %s %s, which KServe's LLMInferenceService controller removes once it has deleted the model's Deployment, Service and route; that controller must be running.", kube.Verb(len(latest.Metadata.Finalizers), "finalizer", "finalizers"), strings.Join(latest.Metadata.Finalizers, ", "))
			}
			return fail(fmt.Sprintf("The model %s/%s is still being deleted after %s.%s Delete again to check.", project, entry.Name, ClockText(modelDeleteTimeout), note), "in_progress", "still deleting")
		}
		deleted = append(deleted, entry.Name)
		forget = append(forget, ModelRecordKey(project, entry.Name))
		logs = append(logs, fmt.Sprintf("OK: LLMInferenceService %s/%s deleted", project, entry.Name))
	}
	if len(deleted) == 0 && len(kept) > 0 {
		return fail(fmt.Sprintf("The model %s in %s was not created by this tool, so it was not deleted.", strings.Join(kept, ", "), project), "not_managed", "not managed")
	}
	record.Action(c, "teardown-model", detail, true)
	if len(deleted) == 0 {
		what := "No model of this tool"
		if len(names) > 0 {
			what = "No " + strings.Join(names, ", ") + " of this tool"
		}
		return &types.OperationResponse{Success: true, Message: fmt.Sprintf("%s in %s; nothing to delete.%s", what, project, releaseGoneGatewayProjects(c)), Logs: logs}, nil
	}
	// The project's last model on this tool's gateway: a project this tool
	// added goes off the gateway's list (inference_gateway_projects.go);
	// so do projects it added that were deleted since.
	note := releaseGatewayProject(c, project) + releaseGoneGatewayProjects(c)
	return &types.OperationResponse{Success: true, Message: fmt.Sprintf("Model %s deleted from %s; KServe removed its Deployment, Service and route. The project stays.%s", strings.Join(deleted, ", "), project, note), Logs: logs}, nil
}

// ClockText is a duration as m:ss.
func ClockText(d time.Duration) string {
	s := max(int(d.Round(time.Second)/time.Second), 0)
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}

// ModelPod is the part of a pod the model wait reads.
type ModelPod struct {
	Metadata kube.ObjectMeta `json:"metadata"`
	Spec     struct {
		NodeName   string               `json:"nodeName"`
		Containers []modelContainerSpec `json:"containers"`
	} `json:"spec"`
	Status struct {
		Conditions            []kube.Condition     `json:"conditions"`
		InitContainerStatuses []modelContainerStat `json:"initContainerStatuses"`
		ContainerStatuses     []modelContainerStat `json:"containerStatuses"`
	} `json:"status"`
}

// modelContainerSpec is a container as a pod or pod template declares it.
type modelContainerSpec struct {
	Name  string `json:"name"`
	Image string `json:"image"`
}

type modelContainerStat struct {
	Name  string `json:"name"`
	Image string `json:"image"`
	Ready bool   `json:"ready"`
	State struct {
		Waiting *struct {
			Reason  string `json:"reason"`
			Message string `json:"message"`
		} `json:"waiting"`
		Running *struct{} `json:"running"`
	} `json:"state"`
	LastState struct {
		Terminated *struct {
			Reason   string `json:"reason"`
			ExitCode int    `json:"exitCode"`
		} `json:"terminated"`
	} `json:"lastState"`
}

// ModelEvent is the part of an event the model wait reads.
type ModelEvent struct {
	Reason         string `json:"reason"`
	Message        string `json:"message"`
	Type           string `json:"type"`
	LastTimestamp  string `json:"lastTimestamp"`
	EventTime      string `json:"eventTime"`
	InvolvedObject struct {
		Kind      string `json:"kind"`
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"involvedObject"`
}

func (e ModelEvent) when() string { return kube.FirstNonEmpty(e.LastTimestamp, e.EventTime) }

// modelProgress describes where a starting model is, in words, from its
// pods and their newest event: waiting for a node, pulling, downloading
// the model, starting vLLM. problem is set when it cannot start without a
// change (a pull that keeps failing, a crash loop); ImageMissing when the
// registry does not have the image.
type modelProgress struct {
	Message, Problem string
	// ImageMissing: the pull's sources answered "manifest unknown"
	// (ManifestUnknown). Its PullFailure, Node, image and pullMessage are
	// set too: the wait takes it as a pull failure while a mirror of the
	// cluster that covers the image has not been tried by the node
	// (untriedPullMirrors).
	ImageMissing bool
	// PullFailure is an image pull that keeps failing for a reason other
	// than a missing image (credentials, network), in words; node is the
	// pod's node. The wait gives it a grace window (modelPullGrace).
	PullFailure, Node string
	// mentionsMissing: a source of that pull answered "manifest unknown"
	// (manifestUnknownMentioned).
	mentionsMissing bool
	// image is the image of the container whose pull fails, pullMessage
	// the kubelet's message (whole, with every source it tried).
	image, pullMessage string
	// runtime: that container is the runtime (main), whose image is the
	// one the model's image choice sets (the preset's, a released one or
	// an override); another container's image (KServe's
	// storage-initializer) does not change with it.
	runtime bool
	// mirrorGrace and mirrorNote are set on a missing-image pull that a
	// mirror the node has not tried may serve (the wait's classification):
	// its window and what to say about the mirror.
	mirrorGrace time.Duration
	mirrorNote  string
}

// readModelProgress reads the progress of the model's pods of the current
// revision (w.current): a pod of the previous one, still failing or still
// serving during a change, says nothing about the change.
//
// waitable, when set, is given each pod's missing-image pull (ImageMissing)
// before the pods' result is chosen: it clears the Problem of one that is
// to be waited on, so that a terminal problem of another pod still wins.
func readModelProgress(c *kube.Client, project, name string, w modelWorkload, waitable func(*modelProgress)) (modelProgress, error) {
	body, _, err := c.Get(rhoai.NamespacedPath("v1", "pods", project, "") + "?labelSelector=" + url.QueryEscape(modelPodSelector(name)))
	if err != nil {
		return modelProgress{}, err
	}
	var pods struct {
		Items []ModelPod `json:"items"`
	}
	if err := json.Unmarshal(body, &pods); err != nil {
		return modelProgress{}, fmt.Errorf("parse pod list: %w", err)
	}
	var current []ModelPod
	names := map[string]bool{}
	for _, p := range pods.Items {
		if w.current(p) {
			current = append(current, p)
			names[p.Metadata.Name] = true
		}
	}
	var newest *ModelEvent
	if len(names) > 0 {
		if body, _, err := c.Get(rhoai.NamespacedPath("v1", "events", project, "") + "?fieldSelector=" + url.QueryEscape("involvedObject.kind=Pod")); err == nil {
			var events struct {
				Items []ModelEvent `json:"items"`
			}
			if json.Unmarshal(body, &events) == nil {
				for i, e := range events.Items {
					if e.InvolvedObject.Kind == "Pod" && names[e.InvolvedObject.Name] && (newest == nil || e.when() > newest.when()) {
						newest = &events.Items[i]
					}
				}
			}
		}
	}
	return describeModelPods(current, newest, waitable), nil
}

// DescribeModelPods turns pods and their newest event into progress. Every
// live pod is judged: the first problem found is the result, else the
// first pod's progress.
func DescribeModelPods(pods []ModelPod, newest *ModelEvent) modelProgress {
	return describeModelPods(pods, newest, nil)
}

// describeModelPods is DescribeModelPods with readModelProgress's
// waitable.
func describeModelPods(pods []ModelPod, newest *ModelEvent, waitable func(*modelProgress)) modelProgress {
	event := ""
	if newest != nil && newest.Reason != "" {
		// The kubelet's Failed event of a pull quotes the registry's
		// answer, which can carry a signed URL: its kind only.
		event = fmt.Sprintf(" (%s: %s)", newest.Reason, kube.TruncateText(rhoai.EventDetail(newest.Reason, newest.Message, newest.InvolvedObject.Name, newest.InvolvedObject.Namespace), 300))
	}
	var first *modelProgress
	for _, p := range pods {
		if p.Metadata.Terminating() {
			continue
		}
		pr := DescribeModelPod(p, event)
		if pr.ImageMissing && waitable != nil {
			waitable(&pr)
		}
		if pr.Problem != "" {
			return pr
		}
		if first == nil {
			first = &pr
		}
	}
	if first == nil {
		return modelProgress{Message: "Waiting for KServe to create the model's pod" + event}
	}
	return *first
}

// DescribeModelPod is one live pod's progress; event is its newest event, in words.
func DescribeModelPod(p ModelPod, event string) modelProgress {
	if cond, ok := kube.FindCondition(p.Status.Conditions, "PodScheduled"); ok && cond.Status == "False" {
		return modelProgress{Message: fmt.Sprintf("Waiting for a worker with room for the model: %s", kube.FirstNonEmpty(kube.TruncateText(cond.Message, 300), cond.Reason))}
	}
	check := func(s modelContainerStat, init bool) (modelProgress, bool) {
		if w := s.State.Waiting; w != nil {
			switch r := w.Reason; {
			case rhoai.IsImagePullReason(r) && r != "InvalidImageName":
				// Credentials can reach a new node a few minutes after it
				// joins (ROSA HCP, seen live): the wait gives it time.
				ctr := modelContainerWords(s.Name, init)
				// The kind, never the kubelet's message: a registry error
				// can carry a signed URL (rhoai.PullErrorKind). The message
				// is still read to decide (ManifestUnknown, the mirror wait).
				words := rhoai.PullFailureWords(w.Reason, w.Message)
				if cmd := rhoai.PodDescribeCommand(p.Metadata.Name, p.Metadata.Namespace); cmd != "" {
					words += "; the full answer: " + cmd
				}
				pr := modelProgress{
					Message:         fmt.Sprintf("Pulling the image of %s failed (%s); the node keeps retrying.", ctr, words),
					PullFailure:     fmt.Sprintf("the image of %s cannot be pulled (%s)", ctr, words),
					Node:            p.Spec.NodeName,
					mentionsMissing: manifestUnknownMentioned(w.Message),
					image:           s.Image,
					pullMessage:     w.Message,
					runtime:         modelRuntimeContainer(s.Name, init),
				}
				if ManifestUnknown(w.Message) {
					pr.Problem, pr.ImageMissing = fmt.Sprintf("the image of %s does not exist in the registry (%s).", ctr, words), true
					if !pr.runtime {
						pr.Problem += " The model's image choice sets only the runtime's image (container main), not this one: check that this image exists and, when the cluster mirrors its registry, that the mirror has it."
					}
				}
				return pr, true
			case r == "CrashLoopBackOff":
				last := ""
				if t := s.LastState.Terminated; t != nil {
					last = fmt.Sprintf(" Last exit: %s, code %d.", t.Reason, t.ExitCode)
					if t.Reason == "OOMKilled" {
						last += " It ran out of memory."
					}
				}
				return modelProgress{Problem: fmt.Sprintf("container %s keeps crashing.%s Its logs say why.", s.Name, last)}, true
			case r == "InvalidImageName":
				// A fixed text, never the kubelet's message: it quotes the
				// rejected reference, which can hold anything (rhoai.PullDetail).
				words := rhoai.PullFailureWords(w.Reason, w.Message)
				if cmd := rhoai.PodDescribeCommand(p.Metadata.Name, p.Metadata.Namespace); cmd != "" {
					words += "; the full answer: " + cmd
				}
				return modelProgress{Problem: fmt.Sprintf("container %s cannot be created (%s).", s.Name, words)}, true
			case r == "CreateContainerConfigError" || r == "CreateContainerError":
				return modelProgress{Problem: fmt.Sprintf("container %s cannot be created (%s: %s).", s.Name, w.Reason, kube.TruncateText(w.Message, 300))}, true
			case r == "ContainerCreating" || r == "PodInitializing":
				if init {
					return modelProgress{}, false
				}
				return modelProgress{Message: "Pulling the runtime image (several GB; a few minutes the first time on a node)" + event}, true
			}
		}
		if init && s.State.Running != nil {
			return modelProgress{Message: "Downloading the model from Hugging Face (storage-initializer)" + event}, true
		}
		return modelProgress{}, false
	}
	for _, s := range p.Status.InitContainerStatuses {
		if pr, ok := check(s, true); ok {
			return pr
		}
	}
	for _, s := range p.Status.ContainerStatuses {
		if pr, ok := check(s, false); ok {
			return pr
		}
	}
	for _, s := range p.Status.ContainerStatuses {
		if s.Name == "main" && s.State.Running != nil && !s.Ready {
			msg := "Starting vLLM and loading the model"
			if t := s.LastState.Terminated; t != nil && t.Reason == "OOMKilled" {
				msg = "Restarted after running out of memory (OOMKilled); starting vLLM again"
			}
			return modelProgress{Message: msg}
		}
	}
	return modelProgress{Message: "Starting" + event}
}

// modelRuntimeContainer: a model pod's container is the runtime, whose
// image is the one the model sets (spec.template's container main, which
// the image choice replaces: mainImage, applyModel).
func modelRuntimeContainer(name string, init bool) bool {
	return name == "main" && !init
}

// modelContainerWords names a model pod's container with the role of its
// image: the runtime's, or KServe's storage-initializer's (which downloads
// the model before the runtime starts).
func modelContainerWords(name string, init bool) string {
	switch {
	case modelRuntimeContainer(name, init):
		return "the model server (container main)"
	case name == "storage-initializer":
		return "the model download step (container storage-initializer)"
	}
	return "container " + name
}

type modelWait struct {
	ready   bool
	url     string
	problem string
	// imageMissing: the registry answered that the runtime's image (the
	// preset's) does not exist; a missing image of another container is
	// only a problem, since a released runtime image does not change it.
	imageMissing bool
	// imageMaybeMissing: the runtime's pull of the preset's image failed
	// for the whole grace window, and a source answered that the image
	// does not exist.
	imageMaybeMissing bool
	// pulling is the image pull failure the wait ended in, with what to
	// check ("" when no pull was failing when it ended).
	pulling string
	err     error
	// cancel: the wait stopped at a poll because a cancel was requested
	// (a project action's).
	cancel *record.ActionCancelledError
}

// modelWorkload is the model's workload Deployments (found by the labels
// its pods carry) as the model wait reads them.
type modelWorkload struct {
	// observed: there is one, and each one's controller saw its latest
	// spec, so its pod template is the current revision's.
	observed bool
	// images are the main container images of the current pod templates.
	images map[string]bool
	// rolledOut, as "oc rollout status" decides: observed, and every
	// replica is updated and available, with no old one left.
	rolledOut bool
	// message says, in words, what is awaited when not rolled out.
	message string
}

// current says whether a pod is of the current revision: its main image
// is a current template's. Before the change is observed, no pod is.
func (w modelWorkload) current(p ModelPod) bool {
	for _, c := range p.Spec.Containers {
		if c.Name == "main" {
			return w.currentMain(c.Image)
		}
	}
	return w.currentMain("")
}

// currentMain is current for a pod whose main image is image ("": it has
// no main container).
func (w modelWorkload) currentMain(image string) bool {
	if !w.observed {
		return false
	}
	if len(w.images) == 0 {
		return true
	}
	return image != "" && w.images[image]
}

// readModelWorkload reads the model's workload Deployments.
func readModelWorkload(c *kube.Client, project, name string) (modelWorkload, error) {
	q := url.Values{"labelSelector": {modelPodSelector(name)}}
	var items []struct {
		Metadata kube.ObjectMeta `json:"metadata"`
		Spec     struct {
			Replicas *int32 `json:"replicas"`
			Template struct {
				Spec struct {
					Containers []modelContainerSpec `json:"containers"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
		Status struct {
			ObservedGeneration int64 `json:"observedGeneration"`
			Replicas           int32 `json:"replicas"`
			UpdatedReplicas    int32 `json:"updatedReplicas"`
			AvailableReplicas  int32 `json:"availableReplicas"`
		} `json:"status"`
	}
	if err := c.ListInto(rhoai.NamespacedPath("apps/v1", "deployments", project, "")+"?"+q.Encode(), &items); err != nil {
		if kube.IsDecodeError(err) {
			return modelWorkload{}, fmt.Errorf("parse the model's Deployments: %w", err)
		}
		return modelWorkload{}, err
	}
	if len(items) == 0 {
		return modelWorkload{message: "Waiting for KServe to create the model's Deployment"}, nil
	}
	w := modelWorkload{observed: true, rolledOut: true, images: map[string]bool{}}
	for _, d := range items {
		want := int32(1)
		if d.Spec.Replicas != nil {
			want = *d.Spec.Replicas
		}
		st := d.Status
		if st.ObservedGeneration < d.Metadata.Generation {
			return modelWorkload{message: "Waiting for KServe to apply the change to the model's Deployment"}, nil
		}
		for _, c := range d.Spec.Template.Spec.Containers {
			if c.Name == "main" && c.Image != "" {
				w.images[c.Image] = true
			}
		}
		if st.UpdatedReplicas < want || st.Replicas > st.UpdatedReplicas || st.AvailableReplicas < st.UpdatedReplicas {
			w.rolledOut = false
			w.message = "Rolling out the change: the new pod is starting, and the previous one serves until it is ready"
		}
	}
	return w, nil
}

// waitModelReady waits (bounded) until the model reports Ready, reporting
// progress from its conditions, pods and events. A pull of the preset's
// image that the registry does not have stops the wait at once
// (ImageMissing): retrying cannot help, unless a mirror of the cluster
// covers the image and the node has not tried it yet (untriedPullMirrors),
// which is waited on like any failing pull.
//
// workloadOnly: ready once the workload has rolled out, whatever the
// model's Ready condition says (a model reached through MaaS becomes Ready
// only once it is published: its route needs the MaaS gateway to admit
// the project, which publishing does).
//
// An image pull that keeps failing is waited on for modelPullGrace before
// it fails the wait: a node's pull credentials can arrive minutes after it
// joins the cluster.
func waitModelReady(c *kube.Client, project, name string, presetImage, workloadOnly bool, timeout time.Duration, progress func(string)) modelWait {
	var res modelWait
	last := ""
	var pullSince time.Time
	var pullGrace time.Duration
	pullNote := ""
	// pullImage is the image whose failing pull pullSince times: another
	// image's failure starts its own window.
	pullImage := ""
	// The cluster's mirror rules, unfiltered, read at the first pull that
	// answers "manifest unknown" (MirrorRules); each failing image is matched to them
	// anew. mirrorWaits keeps, per image, the window and note fixed when
	// its pull first waited on a mirror.
	var mirrors MirrorRules
	type mirrorWait struct {
		grace time.Duration
		note  string
	}
	mirrorWaits := map[string]mirrorWait{}
	say := func(msg string) {
		if msg != "" && msg != last {
			last = msg
			progress(msg)
		}
	}
	ready, err := kube.WaitForGone(c, timeout, modelPoll, func(cc *kube.Client) (bool, error) {
		// A project action's safe point: each poll (the first right after
		// the model's write). Only a cancellable action's context has a
		// cancel check (record.CancelRequested is nil otherwise).
		if cancel := record.CancelRequested(cc); cancel != nil {
			res.cancel = cancel
			return true, nil
		}
		model, found, err := ReadToolModel(cc, project, name)
		if err != nil {
			return false, err
		}
		if !found {
			res.problem = "the model was deleted while it was starting."
			return true, nil
		}
		// Until KServe has seen the spec just applied, its conditions and
		// the pods are the previous revision's.
		if model.Status.ObservedGeneration < model.Metadata.Generation {
			say("Waiting for KServe to apply the change")
			return false, nil
		}
		if cond, ok := kube.FindCondition(model.Status.Conditions, "PresetsCombined"); ok && cond.Status == "False" {
			res.problem = fmt.Sprintf("KServe cannot resolve its preset: %s.", kube.FirstNonEmpty(cond.Message, cond.Reason))
			return true, nil
		}
		w, err := readModelWorkload(cc, project, name)
		if err != nil {
			return false, err
		}
		// Ready counts only once the workload has rolled out: after a
		// change, KServe reports Ready while the old pod still serves and
		// the new one starts (seen live).
		cond, ok := kube.FindCondition(model.Status.Conditions, "Ready")
		ready := ok && cond.Status == "True"
		if (ready || workloadOnly) && w.rolledOut && w.observed {
			res.url = model.Status.URL
			return true, nil
		}
		if !w.observed {
			// Every pod is the previous revision's: their problems are not
			// this change's.
			say(w.message)
			return false, nil
		}
		// Only the current revision's pods count, in both cases: an old pod
		// still failing does not fail the change, and a new pod failing
		// while the old one keeps the model Ready does.
		// A pull that answered "manifest unknown" is waited on while a
		// mirror of the cluster that serves its image has not been tried
		// by the node; with none, or when the rules cannot be read, the
		// image is missing.
		waitable := func(pr *modelProgress) {
			if pr.image == "" {
				return
			}
			mirrorRules, err := mirrors.get(cc)
			if err != nil {
				return
			}
			untried, conclusive := untriedPullMirrors(pullMirrorsServing(mirrorRules, pr.image), pr.pullMessage)
			if !conclusive || len(untried) == 0 {
				return
			}
			mw, ok := mirrorWaits[pr.image]
			if !ok {
				mw.grace, mw.note = pullMirrorGrace(untried, cc.ProjectUser())
				mirrorWaits[pr.image] = mw
			}
			pr.Problem, pr.mirrorGrace, pr.mirrorNote = "", mw.grace, mw.note
		}
		pr, err := readModelProgress(cc, project, name, w, waitable)
		if err != nil {
			return false, err
		}
		if pr.Problem != "" {
			res.problem = pr.Problem
			res.imageMissing = pr.ImageMissing && pr.runtime && presetImage
			return true, nil
		}
		if pr.PullFailure != "" {
			if pullSince.IsZero() || pr.image != pullImage {
				pullSince, pullImage = kube.Clock().Now(), pr.image
				// The node is the one the model's own pod names.
				pullGrace, pullNote = modelNodePullGrace(cc, pr.Node)
			}
			// A mirror not yet on the node widens the window only while
			// this failure is waiting on it.
			grace := pullGrace
			note, check := pullNote, " Check that the cluster's pull secret can read it (on ROSA, the additional pull secret), that a mirror covers its registry if the cluster uses one, and that the image exists."
			if pr.mirrorNote != "" {
				grace = max(pullGrace, pr.mirrorGrace)
				note, check = pr.mirrorNote+pullNote, modelMirrorCheck
			}
			if kube.Clock().Since(pullSince) >= grace {
				res.problem = fmt.Sprintf("%s, for %s.%s%s", pr.PullFailure, ClockText(grace), note, check)
				res.imageMaybeMissing = pr.mentionsMissing && pr.runtime && presetImage
				return true, nil
			}
			res.pulling = fmt.Sprintf("%s.%s%s", pr.PullFailure, note, check)
			say(fmt.Sprintf("%s%s Waiting up to %s for it to succeed", pr.Message, note, ClockText(grace)))
			return false, nil
		}
		pullSince, pullImage, res.pulling = time.Time{}, "", ""
		if ready {
			say(w.message)
		} else {
			say(pr.Message)
		}
		return false, nil
	})
	res.err = err
	res.ready = ready && res.problem == "" && res.cancel == nil
	return res
}
