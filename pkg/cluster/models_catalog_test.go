package cluster

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/serving"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

const testModelsBase = "/apis/serving.kserve.io/v1alpha2/namespaces/proj/llminferenceservices/"

// putModelDeploymentFor stores a rolled-out workload Deployment of model
// name in proj, as KServe makes it.
func putModelDeploymentFor(mc *modelsCluster, name string) {
	mc.f.putJSON("/apis/apps/v1/namespaces/proj/deployments/"+name+"-kserve", fmt.Sprintf(`{"metadata":{"name":"%s-kserve","generation":2,
		"labels":{"app.kubernetes.io/name":%q,"app.kubernetes.io/component":"llminferenceservice-workload"}},
		"spec":{"replicas":1},
		"status":{"observedGeneration":2,"replicas":1,"updatedReplicas":1,"availableReplicas":1}}`, name, name))
}

func envOf(container map[string]any) map[string]string {
	out := map[string]string{}
	list, _ := container["env"].([]any)
	for _, e := range list {
		m := e.(map[string]any)
		out[m["name"].(string)] = m["value"].(string)
	}
	return out
}

// The catalog: the models offered (the default, an empty Model, is Qwen3.5
// 0.8B), then the retired ones exactly as they were set up, each pinned to
// a Hugging Face commit in KServe's hf://org/repo:<revision> form, with
// what it is for and what it needs.
func TestModelCatalog_TheModels(t *testing.T) {
	want := []struct {
		name, uri, typ, cpu, req, limit, threads, kv, args, useCase string
		tools, retired                                              bool
		dim                                                         int
	}{
		{"smollm2-135m-instruct", "hf://HuggingFaceTB/SmolLM2-135M-Instruct:12fd25f77366fa6b3b4b768ec3050bf629380bac", "chat", "2", "4Gi", "5Gi", "2", "1",
			"--max-model-len 4096 --enable-force-include-usage", "Chat (smoke test)", false, false, 0},
		{"qwen35-0-8b", "hf://Qwen/Qwen3.5-0.8B:2fc06364715b967f1860aea9cf38778875588b17", "chat", "4", "8Gi", "10Gi", "4", "2",
			"--language-model-only --max-model-len 8192 --enable-auto-tool-choice --tool-call-parser qwen3_coder --enable-force-include-usage", "Chat, Basic tool calling", false, false, 0},
		{"qwen35-2b", "hf://Qwen/Qwen3.5-2B:15852e8c16360a2fea060d615a32b45270f8a8fc", "chat", "4", "14Gi", "16Gi", "4", "2",
			`--language-model-only --max-model-len 8192 --enable-auto-tool-choice --tool-call-parser qwen3_coder --reasoning-parser qwen3 --default-chat-template-kwargs '{"enable_thinking":false}' --enable-force-include-usage`,
			"Chat, Tool calling, Reasoning", true, false, 0},
		{"qwen35-4b", "hf://Qwen/Qwen3.5-4B:851bf6e806efd8d0a36b00ddf55e13ccb7b8cd0a", "chat", "4", "20Gi", "24Gi", "4", "2",
			`--language-model-only --max-model-len 8192 --enable-auto-tool-choice --tool-call-parser qwen3_coder --reasoning-parser qwen3 --default-chat-template-kwargs '{"enable_thinking":false}' --enable-force-include-usage`,
			"Chat, Tool calling, Reasoning", true, false, 0},
		{"granite-embedding-english-r2", "hf://ibm-granite/granite-embedding-english-r2:47ea694b257b703fee9253d75c2b1f2985180498", "embedding", "2", "3Gi", "5Gi", "2", "2",
			"--runner pooling --max-model-len 8192", "Embeddings, Semantic search", false, false, 768},
		{"qwen25-05b-instruct", "hf://Qwen/Qwen2.5-0.5B-Instruct:7ae557604adf67be50417f59c2c2f167def9a775", "chat", "4", "6Gi", "8Gi", "4", "2",
			"--max-model-len 4096 --enable-force-include-usage", "Chat", false, true, 0},
		{"qwen3-1-7b", "hf://Qwen/Qwen3-1.7B:70d244cc86ccca08cf5af4e1e306ecf908b1ad5e", "chat", "4", "12Gi", "14Gi", "4", "2",
			`--max-model-len 4096 --enable-auto-tool-choice --tool-call-parser hermes --reasoning-parser qwen3 --default-chat-template-kwargs '{"enable_thinking":false}' --enable-force-include-usage`,
			"Chat, Tool calling, Reasoning", true, true, 0},
		{"granite-embedding-125m-english", "hf://ibm-granite/granite-embedding-125m-english:4ab61ffd423be45cd932b21a7c696063d82bf45f", "embedding", "2", "3Gi", "4Gi", "2", "1",
			"--runner pooling --max-model-len 512", "Embeddings, Semantic search", false, true, 768},
	}
	if len(serving.ModelCatalog) != len(want) {
		t.Fatalf("catalog has %d models", len(serving.ModelCatalog))
	}
	pinned := regexp.MustCompile(`^hf://[^/]+/[^/:]+:[0-9a-f]{40}$`)
	for i, w := range want {
		m := serving.ModelCatalog[i]
		if m.Name != w.name || m.URI != w.uri || m.Type != w.typ || m.CPU != w.cpu || m.MemoryRequest != w.req || m.Memory != w.limit ||
			m.Threads != w.threads || m.KVCacheGiB != w.kv || m.Args != w.args || m.UseCase != w.useCase ||
			m.ToolCalling != w.tools || m.Retired != w.retired || m.EmbeddingDimension != w.dim {
			t.Errorf("entry %d = %+v (threads %s, kv %s)", i, m.CatalogModel, m.Threads, m.KVCacheGiB)
		}
		if !pinned.MatchString(m.URI) {
			t.Errorf("%s is not pinned to a commit: %s", m.Name, m.URI)
		}
		if m.DisplayName == "" || m.Description == "" || m.DownloadSize == "" {
			t.Errorf("%s lacks words: %+v", m.Name, m.CatalogModel)
		}
		if m.Default != (m.Name == "qwen35-0-8b") {
			t.Errorf("%s default = %v", m.Name, m.Default)
		}
	}
	if def, ok := serving.CatalogEntry(""); !ok || def.Name != "qwen35-0-8b" {
		t.Errorf("the default is %q", def.Name)
	}
}

// A retired model is known (what acts on a model already set up takes it)
// but not offered (no new setup takes it); "" is today's default for a new
// request and the default before 5.0.0 for an old record.
func TestModelCatalog_RetiredModelsAreKnownNotOffered(t *testing.T) {
	for _, name := range []string{"qwen25-05b-instruct", "qwen3-1-7b", "granite-embedding-125m-english"} {
		if !KnownModelName(name) || serving.OfferedModelName(name) || !serving.RetiredModelName(name) {
			t.Errorf("%s: known %v, offered %v", name, KnownModelName(name), serving.OfferedModelName(name))
		}
		if msg := serving.RetiredModelRefusal(name); !strings.Contains(msg, "was retired from this tool's model catalog") || !strings.Contains(msg, name) {
			t.Errorf("%s: refusal %q", name, msg)
		}
	}
	for _, name := range []string{"", "smollm2-135m-instruct", "qwen35-0-8b", "qwen35-2b", "qwen35-4b", "granite-embedding-english-r2"} {
		if !KnownModelName(name) || !serving.OfferedModelName(name) || serving.RetiredModelName(name) {
			t.Errorf("%q: known %v, offered %v", name, KnownModelName(name), serving.OfferedModelName(name))
		}
	}
	if KnownModelName("llama") || serving.OfferedModelName("llama") {
		t.Error("llama is a model")
	}
	if e, _ := serving.LegacyEntry(""); e.Name != "qwen25-05b-instruct" {
		t.Errorf("legacy default %q", e.Name)
	}
	if e, _ := serving.LegacyEntry("qwen35-2b"); e.Name != "qwen35-2b" {
		t.Errorf("legacy entry of a named model %q", e.Name)
	}
}

// A retired model passes the request check for setup (whether the project
// has the tool's model of it is read at setup), check and teardown.
func TestValidateModelsRequest_RetiredModels(t *testing.T) {
	for _, name := range []string{"qwen25-05b-instruct", "qwen3-1-7b", "granite-embedding-125m-english"} {
		// Setup is checked against the cluster: only in place (models_retired_test.go).
		if got := ValidateModelsRequest(types.ModelsRequest{Action: "setup", Project: "proj", Model: name}); got != "" {
			t.Errorf("setup %s: %q", name, got)
		}
		for _, action := range []string{"teardown", "check"} {
			if got := ValidateModelsRequest(types.ModelsRequest{Action: action, Project: "proj", Model: name}); got != "" {
				t.Errorf("%s %s: %q", action, name, got)
			}
		}
	}
	if got := ValidateModelsRequest(types.ModelsRequest{Action: "setup", Project: "proj", Model: "qwen35-4b"}); got != "" {
		t.Errorf("setup qwen35-4b: %q", got)
	}
}

// A setup of a retired model is refused before anything is written.
func TestModelsSetup_RefusesARetiredModel(t *testing.T) {
	mc := newModelsCluster(t)
	res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Project: "proj", Model: "qwen3-1-7b"})
	if res.Success || res.ErrorCode != "validation" || !strings.Contains(res.Message, "Qwen3 1.7B (CPU, tool calling) (qwen3-1-7b) was retired") {
		t.Fatalf("setup: %+v", res)
	}
	if mc.f.has(testModelsBase + "qwen3-1-7b") {
		t.Error("the retired model was created")
	}
}

// MaaS counts a model's tokens from the usage in its responses, which vLLM
// adds to a streamed chat only with --enable-force-include-usage
// (models-as-a-service rhoai-3.6 quota-and-access-configuration.md "Model
// server must include usage data"): every chat model has it, as its last
// argument (the doc appends it to VLLM_ADDITIONAL_ARGS). An embeddings
// response always holds its usage, so the embedding model has none.
func TestModelCatalog_ChatModelsReportUsageWhenStreaming(t *testing.T) {
	const flag = "--enable-force-include-usage"
	for _, m := range serving.ModelCatalog {
		has := slices.Contains(strings.Split(m.Args, " "), flag)
		if want := m.Type == serving.ModelTypeChat; has != want {
			t.Errorf("%s (%s): has %s = %v, want %v: %s", m.Name, m.Type, flag, has, want, m.Args)
		}
		if has && !strings.HasSuffix(m.Args, " "+flag) {
			t.Errorf("%s: %s is not the last argument: %s", m.Name, flag, m.Args)
		}
	}
}

// The memory is sized from each model's live peak (RHOAI 3.6, vLLM CPU
// 0.24; the Qwen3.5 and Granite R2 sizes from a first run on RHOAI 3.7):
// SmolLM2, Qwen2.5 and the Granite models stay within RHOAI 3.6's
// default-profile (1-4 CPUs, 2-8 GiB), so the dashboard names it for them;
// Qwen3 (12-14 GiB) and the Qwen3.5 models (0.8B 8-10 GiB, 2B 14-16 GiB,
// 4B 20-24 GiB) fit none, and the dashboard shows "No hardware profile".
func TestModelCatalog_DefaultProfileHoldsAllButTheQwen3Models(t *testing.T) {
	var def serving.HardwareProfileObject
	if err := json.Unmarshal([]byte(hwProfile("default-profile", "4", "8Gi", "")), &def); err != nil {
		t.Fatal(err)
	}
	for _, m := range serving.ModelCatalog {
		why := def.Fits(m)
		big := m.Name == "qwen3-1-7b" || strings.HasPrefix(m.Name, "qwen35-")
		if fits := why == ""; fits != !big {
			t.Errorf("%s (%s CPUs, %s-%s): fits the default profile = %v (%s)", m.Name, m.CPU, m.MemoryRequest, m.Memory, fits, why)
		}
	}
}

// Every catalog model has a path, and nothing else does: the RBAC rules
// name exactly the catalog (deploy/template.yaml).
func TestToolModelPath_IsExactlyTheCatalog(t *testing.T) {
	for _, m := range serving.ModelCatalog {
		if p, ok := serving.ToolModelPath("proj", m.Name); !ok || p != testModelsBase+m.Name {
			t.Errorf("%s: %q %v", m.Name, p, ok)
		}
	}
	for _, name := range []string{"", "other", "qwen25"} {
		if _, ok := serving.ToolModelPath("proj", name); ok {
			t.Errorf("%q has a path", name)
		}
	}
}

// Each model is written with its own resources, threads, KV cache and vLLM
// arguments, the dashboard's annotations with its use case and
// description, and a storage-initializer that skips the repository's files
// vLLM does not load.
func TestModelManifest_UsesTheEntrysSettings(t *testing.T) {
	for _, entry := range serving.ModelCatalog {
		obj := serving.ModelManifest("proj", entry, testPresetName, serving.ImagePlan{Kind: "preset"}, serving.HardwareProfile{}, false, false, serving.ExposurePlan{Exposure: serving.ExposureDefault})
		meta := obj["metadata"].(map[string]any)
		if meta["name"] != entry.Name {
			t.Errorf("%s: name %v", entry.Name, meta["name"])
		}
		ann := meta["annotations"].(map[string]any)
		if ann["openshift.io/display-name"] != entry.DisplayName || ann["openshift.io/description"] != entry.Description ||
			ann["opendatahub.io/genai-use-case"] != entry.UseCase || ann["opendatahub.io/model-type"] != "generative" {
			t.Errorf("%s: annotations %v", entry.Name, ann)
		}
		labels := meta["labels"].(map[string]any)
		if labels["opendatahub.io/dashboard"] != "true" || labels["opendatahub.io/genai-asset"] != "true" || labels[kube.ManagedByLabelKey] != kube.ManagedByLabelValue {
			t.Errorf("%s: labels %v", entry.Name, labels)
		}
		spec := obj["spec"].(map[string]any)
		if m := spec["model"].(map[string]any); m["uri"] != entry.URI || m["name"] != entry.Name {
			t.Errorf("%s: model %v", entry.Name, m)
		}
		tmpl := spec["template"].(map[string]any)
		main := tmpl["containers"].([]any)[0].(map[string]any)
		env := envOf(main)
		if env["OMP_NUM_THREADS"] != entry.Threads || env["VLLM_CPU_KVCACHE_SPACE"] != entry.KVCacheGiB || env["VLLM_ADDITIONAL_ARGS"] != entry.Args {
			t.Errorf("%s: env %v", entry.Name, env)
		}
		res, _ := json.Marshal(main["resources"])
		if want := fmt.Sprintf(`{"limits":{"cpu":%q,"memory":%q},"requests":{"cpu":%q,"memory":%q}}`, entry.CPU, entry.Memory, entry.CPU, entry.MemoryRequest); string(res) != want {
			t.Errorf("%s: resources %s", entry.Name, res)
		}
		inits, _ := tmpl["initContainers"].([]any)
		if len(inits) != 1 {
			t.Fatalf("%s: init containers %v", entry.Name, inits)
		}
		si := inits[0].(map[string]any)
		if si["name"] != "storage-initializer" || len(si) != 2 {
			t.Errorf("%s: storage-initializer %v (only its env may be set)", entry.Name, si)
		}
		if got := envOf(si)["STORAGE_IGNORE_PATTERNS"]; got != `["onnx/*","*.onnx","*.bin","*.pt"]` {
			t.Errorf("%s: STORAGE_IGNORE_PATTERNS %q", entry.Name, got)
		}
	}
}

// Qwen3's arguments hold a JSON value in single quotes: the CPU preset
// starts vLLM with eval "exec vllm serve ... ${VLLM_ADDITIONAL_ARGS} ..."
// (kserve rhoai-3.6 config/llmisvcconfig/config-llm-template.yaml), so the
// shell takes the quotes off and vLLM gets the JSON as one argument.
//
// The JSON has no space either: the dashboard's Edit splits
// VLLM_ADDITIONAL_ARGS on spaces into its runtime arguments and joins them
// back with one space (odh-dashboard rhoai-3.6 a9ea0d86
// packages/llmd-serving/src/deployments/model.ts extractRuntimeArgs
// L147-159, applyModelEnvVarsAndArgs L137-141), so '{"enable_thinking":
// and false}' would be listed as two arguments. Every catalog model's
// arguments are therefore words without spaces: as many as the eval gives
// back.
func TestModelCatalog_Qwen3ArgumentsSurviveThePresetsEval(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash to check the preset's eval with")
	}
	eval := func(args string) []string {
		cmd := exec.CommandContext(t.Context(), bash, "-c", `eval "set -- serve \
  ${VLLM_ADDITIONAL_ARGS} \
  --port 8000"; printf '%s\n' "$@"`)
		cmd.Env = []string{"VLLM_ADDITIONAL_ARGS=" + args}
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	}
	for name, want := range map[string][]string{
		"qwen3-1-7b": {"serve", "--max-model-len", "4096", "--enable-auto-tool-choice", "--tool-call-parser", "hermes", "--reasoning-parser", "qwen3",
			"--default-chat-template-kwargs", `{"enable_thinking":false}`, "--enable-force-include-usage", "--port", "8000"},
		"qwen35-2b": {"serve", "--language-model-only", "--max-model-len", "8192", "--enable-auto-tool-choice", "--tool-call-parser", "qwen3_coder", "--reasoning-parser", "qwen3",
			"--default-chat-template-kwargs", `{"enable_thinking":false}`, "--enable-force-include-usage", "--port", "8000"},
		"qwen35-4b": {"serve", "--language-model-only", "--max-model-len", "8192", "--enable-auto-tool-choice", "--tool-call-parser", "qwen3_coder", "--reasoning-parser", "qwen3",
			"--default-chat-template-kwargs", `{"enable_thinking":false}`, "--enable-force-include-usage", "--port", "8000"},
	} {
		entry, _ := serving.CatalogEntry(name)
		if got := eval(entry.Args); strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("%s arguments\n got %q\nwant %q", name, got, want)
		}
	}
	for _, m := range serving.ModelCatalog {
		if words, parts := len(eval(m.Args))-3, len(strings.Split(m.Args, " ")); words != parts {
			t.Errorf("%s: %d shell words but %d space-separated parts, so the dashboard's Edit would split an argument: %s", m.Name, words, parts, m.Args)
		}
	}
}

// Setup acts on the chosen model: its own LLMInferenceService, resources,
// hardware profile and capacity check.
func TestModelsSetup_TheChosenModel(t *testing.T) {
	mc := newModelsCluster(t)
	putModelDeploymentFor(mc, "qwen35-2b")
	// The default profile holds SmolLM2 (4-5 GiB) but not Qwen3.5 2B (14-16 GiB).
	putProfiles(mc, hwProfile("default-profile", "4", "8Gi", ""), hwProfile("large", "8", "16Gi", ""))
	mc.f.putJSON("/api/v1/nodes/w1", `{"metadata":{"labels":{"kubernetes.io/arch":"amd64"}},"status":{"allocatable":{"cpu":"8","memory":"9Gi"}}}`)
	res, events := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Gateway: true, Project: "proj", Model: "qwen35-2b"})
	if !res.Success {
		t.Fatalf("setup failed: %+v", res)
	}
	if !strings.Contains(res.Message, "Qwen3.5 2B (CPU, tool calling) is ready in proj.") {
		t.Errorf("message %q", res.Message)
	}
	if mc.f.has(testModelPath) {
		t.Error("the default model was created too")
	}
	model := mc.f.get(testModelsBase + "qwen35-2b")
	ann := model["metadata"].(map[string]any)["annotations"].(map[string]any)
	if ann[serving.HardwareProfileNameAnnotation] != "large" {
		t.Errorf("hardware profile %v", ann[serving.HardwareProfileNameAnnotation])
	}
	main := model["spec"].(map[string]any)["template"].(map[string]any)["containers"].([]any)[0].(map[string]any)
	if r, _ := json.Marshal(main["resources"]); string(r) != `{"limits":{"cpu":"4","memory":"16Gi"},"requests":{"cpu":"4","ephemeral-storage":"6.9G","memory":"14Gi"}}` {
		t.Errorf("resources %s", r)
	}
	// 9 GiB free holds SmolLM2's 4 GiB, not Qwen3.5 2B's 14 GiB.
	warned := false
	for _, e := range events {
		warned = warned || (e.Step == "check" && e.Status == "success" && strings.Contains(e.Message, "it needs 4 CPUs and 14 GiB of memory free"))
	}
	if !warned {
		t.Errorf("no capacity warning for the chosen model: %v", events)
	}
}

// A project holds several catalog models; teardown deletes only the chosen
// one, and the clean-up's teardown all of them.
func TestModels_SeveralModelsInAProject(t *testing.T) {
	mc := newModelsCluster(t)
	putModelDeploymentFor(mc, "smollm2-135m-instruct")
	if res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Gateway: true, Project: "proj"}); !res.Success {
		t.Fatalf("setup the default model: %+v", res)
	}
	if res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Project: "proj", Model: "smollm2-135m-instruct"}); !res.Success {
		t.Fatalf("setup smollm2: %+v", res)
	}
	st, _ := GetResourcesStatus(mc.c)
	var names []string
	for _, m := range st.Models.Items {
		names = append(names, m.Name)
	}
	if strings.Join(names, " ") != "qwen35-0-8b smollm2-135m-instruct" {
		t.Fatalf("items %v", names)
	}
	res, events := runModels(t, mc.c, types.ModelsRequest{Action: "teardown", Project: "proj", Model: "smollm2-135m-instruct"})
	if !res.Success || finalSteps(events) != "model=success" {
		t.Fatalf("teardown: %+v %s", res, finalSteps(events))
	}
	if mc.f.has(testModelsBase+"smollm2-135m-instruct") || !mc.f.has(testModelPath) {
		t.Fatal("teardown did not delete only the chosen model")
	}
	if !strings.Contains(res.Message, "smollm2-135m-instruct") {
		t.Errorf("message %q", res.Message)
	}
	// An empty Model is the default model.
	putModelDeploymentFor(mc, "smollm2-135m-instruct")
	if res, _ := runModels(t, mc.c, types.ModelsRequest{Action: "setup", Project: "proj", Model: "smollm2-135m-instruct"}); !res.Success {
		t.Fatalf("setup smollm2 again: %+v", res)
	}
	if res, _ := serving.TeardownModels(mc.c, "proj"); !res.Success {
		t.Fatalf("clean-up teardown: %+v", res)
	}
	if mc.f.has(testModelPath) || mc.f.has(testModelsBase+"smollm2-135m-instruct") {
		t.Fatal("the clean-up's teardown left a model")
	}
}

// The status offers the whole catalog, each model with its own room check,
// from one read of the nodes and pods.
func TestModelsStatus_CatalogWithEachModelsRoom(t *testing.T) {
	mc := newModelsCluster(t)
	mc.f.putJSON("/api/v1/nodes/w1", `{"metadata":{"labels":{"kubernetes.io/arch":"amd64"}},"status":{"allocatable":{"cpu":"8","memory":"9Gi"}}}`)
	mc.f.mu.Lock()
	before := len(mc.f.requests)
	mc.f.mu.Unlock()
	st, _ := GetResourcesStatus(mc.c)
	got := map[string]string{}
	for _, m := range st.Models.Catalog {
		got[m.Name] = m.CapacityWarning
	}
	// The whole catalog, the retired models with their flag (the page
	// lists them where they are set up, and offers the others).
	if len(st.Models.Catalog) != len(serving.ModelCatalog) || st.Models.Catalog[0].Name != "smollm2-135m-instruct" || st.Models.Catalog[4].Type != "embedding" ||
		!st.Models.Catalog[5].Retired || st.Models.Catalog[4].Retired {
		t.Fatalf("catalog %+v", st.Models.Catalog)
	}
	for name, room := range map[string]bool{"smollm2-135m-instruct": true, "qwen35-0-8b": true, "qwen35-2b": false, "granite-embedding-english-r2": true, "qwen25-05b-instruct": true} {
		if (got[name] == "") != room {
			t.Errorf("%s: warning %q", name, got[name])
		}
	}
	if !strings.Contains(got["qwen35-2b"], "4 CPUs and 14 GiB of memory free (up to 16 GiB)") {
		t.Errorf("qwen35-2b warning %q", got["qwen35-2b"])
	}
	pods := 0
	mc.f.mu.Lock()
	defer mc.f.mu.Unlock()
	for _, r := range mc.f.requests[before:] {
		if strings.HasPrefix(r, "GET /api/v1/pods") {
			pods++
		}
	}
	if pods != 1 {
		t.Errorf("the pods were listed %d times", pods)
	}
}

func TestValidateModelsRequest_UnknownModel(t *testing.T) {
	if got := ValidateModelsRequest(types.ModelsRequest{Action: "teardown", Project: "proj", Model: "llama"}); got != "unknown model" {
		t.Errorf("got %q", got)
	}
}

// defaultEntry is the catalog model an empty Model sets up.
func defaultEntry() serving.CatalogModel {
	e, _ := serving.CatalogEntry("")
	return e
}

// The README's catalog table shows each offered model's vLLM options
// exactly as the catalog passes them (the retired ones are named below it).
func TestModelCatalog_ReadmeShowsTheArguments(t *testing.T) {
	readme, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range serving.ModelCatalog {
		if m.Retired {
			if !strings.Contains(string(readme), "`"+m.Name+"`") {
				t.Errorf("README.md does not name retired %s", m.Name)
			}
			continue
		}
		if !strings.Contains(string(readme), "| `"+m.Args+"` |") {
			t.Errorf("README.md does not show %s's arguments as `%s`", m.Name, m.Args)
		}
	}
}
