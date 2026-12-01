package cluster

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
)

// ssaByFieldOwnership are the kinds whose server-side applies the fake
// merges by field ownership, as the API server does (Kubernetes docs
// "Server-Side Apply", "Merge strategy"), instead of replacing each
// top-level field: an apply sets what it sends, keeps the fields other
// managers own, and removes a field its manager applied before and stops
// sending unless another manager owns it too. A create (POST) and a merge
// patch with a fieldManager record the fields they set, so the creator and
// other writers own them as on a real API server.
//
// Lists whose items are all objects with a name are list maps keyed by
// name, merged item by item: the pod spec's containers, initContainers,
// env and volumes are (k8s.io/api core/v1 +listType=map +listMapKey=name);
// any other list (tolerations, args) is atomic, replaced whole.
var ssaByFieldOwnership = map[string]bool{"llminferenceservices": true}

// appliedFieldSet is the fieldsV1 of the fields obj sets: its labels and
// annotations, and every other field but apiVersion, kind and status.
func appliedFieldSet(obj map[string]any) map[string]any {
	set := map[string]any{}
	for key, v := range obj {
		switch key {
		case "apiVersion", "kind", "status":
		case "metadata":
			m, _ := v.(map[string]any)
			meta := map[string]any{}
			for _, mk := range []string{"labels", "annotations"} {
				if sub, ok := m[mk].(map[string]any); ok {
					meta["f:"+mk] = fieldSet(sub)
				}
			}
			if len(meta) > 0 {
				set["f:metadata"] = meta
			}
		default:
			set["f:"+key] = fieldSet(v)
		}
	}
	return set
}

func fieldSet(v any) map[string]any {
	out := map[string]any{}
	switch t := v.(type) {
	case map[string]any:
		for k, c := range t {
			out["f:"+k] = fieldSet(c)
		}
	case []any:
		if namedList(t) {
			for _, item := range t {
				m := item.(map[string]any)
				node := fieldSet(m)
				node["."] = map[string]any{}
				out[containerKey(m["name"].(string))] = node
			}
		}
	}
	return out
}

// namedList reports whether l is a list map keyed by name (see
// ssaByFieldOwnership).
func namedList(l []any) bool {
	for _, item := range l {
		m, ok := item.(map[string]any)
		if !ok {
			return false
		}
		if _, ok := m["name"].(string); !ok {
			return false
		}
	}
	return len(l) > 0
}

// applyByFieldOwnership is the object after manager's server-side apply of
// patch (preconditions already checked) to obj: the fields manager's Apply
// entry owned and no longer applies are removed unless another entry owns
// them, then patch is merged in, and the Apply entry owns exactly what
// patch sets. As with force=true, fields of other managers that patch sets
// take the applied value.
func applyByFieldOwnership(obj, patch map[string]any, manager, gv string) map[string]any {
	next := deepCopyObject(obj)
	meta := ensureMap(next, "metadata")
	entries, _ := meta["managedFields"].([]any)
	var mine map[string]any
	var others []map[string]any
	for _, e := range entries {
		em, _ := e.(map[string]any)
		if em["subresource"] != nil {
			continue
		}
		if em["manager"] == manager && em["operation"] == "Apply" {
			mine = em
			continue
		}
		if set, ok := em["fieldsV1"].(map[string]any); ok {
			others = append(others, set)
		}
	}
	if mine == nil {
		mine = map[string]any{"manager": manager, "operation": "Apply", "apiVersion": gv, "time": time.Now().UTC().Format(time.RFC3339), "fieldsType": "FieldsV1"}
		entries = append(entries, mine)
	}
	applied := appliedFieldSet(patch)
	old, _ := mine["fieldsV1"].(map[string]any)
	pruneByOwnership(next, old, applied, others)
	mergeApplied(next, deepCopyObject(patch))
	mine["fieldsV1"] = applied
	ensureMap(next, "metadata")["managedFields"] = entries
	return next
}

// pruneByOwnership removes from v each field that old owns and neither
// keep nor any of others owns.
func pruneByOwnership(v any, old, keep map[string]any, others []map[string]any) any {
	owners := func(key string) (map[string]any, []map[string]any, bool) {
		k, kept := keep[key].(map[string]any)
		var o []map[string]any
		for _, set := range others {
			if c, ok := set[key].(map[string]any); ok {
				o = append(o, c)
			}
		}
		return k, o, kept || len(o) > 0
	}
	switch t := v.(type) {
	case map[string]any:
		for key, child := range old {
			name, ok := strings.CutPrefix(key, "f:")
			cur, there := t[name]
			if !ok || !there {
				continue
			}
			k, o, owned := owners(key)
			if !owned {
				delete(t, name)
				continue
			}
			c, _ := child.(map[string]any)
			t[name] = pruneByOwnership(cur, c, k, o)
		}
		return t
	case []any:
		out := make([]any, 0, len(t))
		for _, item := range t {
			m, _ := item.(map[string]any)
			name, _ := m["name"].(string)
			child, had := old[containerKey(name)]
			if name == "" || !had {
				out = append(out, item)
				continue
			}
			k, o, owned := owners(containerKey(name))
			if !owned {
				continue
			}
			c, _ := child.(map[string]any)
			out = append(out, pruneByOwnership(m, c, k, o))
		}
		return out
	}
	return v
}

// mergeApplied merges applied into live: maps field by field, list maps
// item by item (by name), anything else replaced.
func mergeApplied(live, applied any) any {
	switch a := applied.(type) {
	case map[string]any:
		l, ok := live.(map[string]any)
		if !ok {
			return a
		}
		for k, v := range a {
			l[k] = mergeApplied(l[k], v)
		}
		return l
	case []any:
		l, ok := live.([]any)
		if !ok || !namedList(a) || (len(l) > 0 && !namedList(l)) {
			return a
		}
		for _, item := range a {
			name := item.(map[string]any)["name"]
			i := -1
			for j, cur := range l {
				if cur.(map[string]any)["name"] == name {
					i = j
				}
			}
			if i < 0 {
				l = append(l, item)
			} else {
				l[i] = mergeApplied(l[i], item)
			}
		}
		return l
	}
	return applied
}

// The fake answers a server-side apply that carries metadata.uid and
// metadata.resourceVersion as the API server did live (OpenShift,
// 2026-11-30, ConfigMaps): a missing object is 409 "uid mismatch" and is
// not created; another object's UID is 422 (immutable); a stale
// resourceVersion is 409; the right ones apply.
func TestFakeApply_PreconditionsAsTheAPIServer(t *testing.T) {
	f, c := newResourceFake(t)
	const path = "/api/v1/namespaces/ns/configmaps/cm"
	apply := func(uid, rv string) error {
		meta := map[string]any{"name": "cm", "namespace": "ns", "uid": uid}
		if rv != "" {
			meta["resourceVersion"] = rv
		}
		_, _, err := c.Apply(path, map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": meta, "data": map[string]any{"a": "1"}})
		return err
	}
	if err := apply("u-1", ""); !kube.IsK8sError(err, http.StatusConflict) || !strings.Contains(err.Error(), "uid mismatch") || f.has(path) {
		t.Fatalf("missing object: %v, created %v", err, f.has(path))
	}
	if err := apply("u-1", "7"); !kube.IsK8sError(err, http.StatusConflict) || f.has(path) {
		t.Fatalf("missing object with a resourceVersion: %v, created %v", err, f.has(path))
	}
	f.putJSON(path, `{"metadata":{"name":"cm","namespace":"ns","uid":"u-1","resourceVersion":"3"}}`)
	if err := apply("u-2", "3"); !kube.IsK8sError(err, http.StatusUnprocessableEntity) {
		t.Fatalf("another UID: %v", err)
	}
	if err := apply("u-1", "2"); !kube.IsK8sError(err, http.StatusConflict) {
		t.Fatalf("stale resourceVersion: %v", err)
	}
	if err := apply("u-1", "3"); err != nil || f.get(path)["data"].(map[string]any)["a"] != "1" {
		t.Fatalf("right UID and resourceVersion: %v %v", err, f.get(path))
	}
}

// A server-side apply of a model keeps what other managers set, removes
// what its manager stopped applying, and merges list maps by name.
func TestFakeApply_MergesByFieldOwnership(t *testing.T) {
	f, c := newResourceFake(t)
	const path = testModelsBase + "m"
	obj := func(ann map[string]any, env ...any) map[string]any {
		return map[string]any{"apiVersion": "serving.kserve.io/v1alpha2", "kind": "LLMInferenceService",
			"metadata": map[string]any{"name": "m", "namespace": "proj", "annotations": ann},
			"spec":     map[string]any{"template": map[string]any{"containers": []any{map[string]any{"name": "main", "env": env}}}}}
	}
	if _, _, err := c.Apply(path, obj(map[string]any{"a": "1", "b": "1"}, map[string]any{"name": "X", "value": "1"})); err != nil {
		t.Fatal(err)
	}
	other := `{"metadata":{"annotations":{"theirs":"1"}},"spec":{"template":{"nodeSelector":{"pool":"x"},"containers":[{"name":"main","env":[{"name":"Y","value":"2"}]}]}}}`
	if _, _, err := c.Do(http.MethodPatch, path, "application/merge-patch+json", []byte(other), map[string][]string{"fieldManager": {"kubectl-edit"}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Apply(path, obj(map[string]any{"a": "2"}, map[string]any{"name": "X", "value": "3"})); err != nil {
		t.Fatal(err)
	}
	got := f.get(path)
	ann := got["metadata"].(map[string]any)["annotations"].(map[string]any)
	tmpl := got["spec"].(map[string]any)["template"].(map[string]any)
	env := envOf(tmpl["containers"].([]any)[0].(map[string]any))
	if ann["a"] != "2" || ann["b"] != nil || ann["theirs"] != "1" || tmpl["nodeSelector"] == nil || env["X"] != "3" || env["Y"] != "2" {
		t.Fatalf("after the apply: %v", got)
	}
}
