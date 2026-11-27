package dsc

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/components"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/envkit"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/record"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/serving"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// Field owners across a hard reset.
//
// Clean up and MaaS Remove turn a DataScienceCluster field back only while
// the field manager that set it still owns it (features.DSCComponentOwned,
// serving's dscMaaSOwned and dscAIGatewayOwned): the API server gives a
// field to whoever last set it to a new value, so ownership tells "still as
// this tool set it" from "someone set it since". A delete and a create
// start the ownership over: every field of the new DSC belongs to the
// create's manager (ComponentsManager) alone, and those checks would read
// a field the reset kept as set by someone else.
//
// So the hard reset works out, before the delete, which of those managers
// own each field the new DSC keeps from the old one (keptFieldOwners),
// records it with the object it creates (DSCHardResetRecord.FieldOwners,
// for Finish the hard reset too), and once the new DSC exists makes each
// an owner again (restoreFieldOwners): a server-side apply as that manager
// carrying only the field's current value. Appliers that set a field to
// the same value share it (Kubernetes docs, Server-Side Apply, "Field
// management"), so the apply changes no value. It is not forced: a field
// someone set to another value since the create is theirs, and the apply
// is not even sent for it.
//
// One mark is an annotation instead (dscAnnotationMarks): the MaaS portal's.
// The new DSC gets it back the same way, when the reset keeps the portal
// with the same value; it is dropped otherwise.
//
// Both are read from the DSC the delete is bound to (deleteCheck), and only
// known pairs are kept (knownOwnerPair, knownMark), here and when Finish the
// hard reset reads them back from the record. The record stays until they
// are put back (phase DSCHardResetRestoring, with the new DSC's UID): a stop
// in between leaves it, and Finish puts back what is left.

// knownOwnerPair reports whether o is a pair this tool writes: MaaS's
// manager on aigateway or aigateway.modelsAsAService, or an Environment
// feature's component manager on its own top-level component, each the
// managementState of a toggle in byKey (the CRD's tree).
func knownOwnerPair(o types.DSCFieldOwner, byKey map[string]components.DSCToggle) bool {
	n := len(o.Path)
	if n < 4 || o.Path[0] != "spec" || o.Path[1] != "components" || o.Path[n-1] != "managementState" {
		return false
	}
	key := strings.Join(o.Path[2:n-1], ".")
	if t, ok := byKey[key]; !ok || !t.Toggle {
		return false
	}
	switch {
	case o.Manager == serving.MaaSDSCManager:
		return key == "aigateway" || key == "aigateway.modelsAsAService"
	case strings.HasPrefix(o.Manager, envkit.DSCComponentManagerPrefix):
		return n == 4 && strings.TrimPrefix(o.Manager, envkit.DSCComponentManagerPrefix) == key
	}
	return false
}

// fieldsV1Path is path as a chain of fieldsV1 keys ("f:spec", ...).
func fieldsV1Path(path []string) []string {
	out := make([]string, len(path))
	for i, k := range path {
		out[i] = "f:" + k
	}
	return out
}

// fieldName names a field of spec.components for people
// ("aigateway.modelsAsAService.managementState").
func fieldName(path []string) string {
	if len(path) > 2 && path[0] == "spec" && path[1] == "components" {
		path = path[2:]
	}
	return strings.Join(path, ".")
}

// dscAnnotationMark is an annotation this tool keeps on the DSC as its mark
// on a field: the field manager that writes it, the fields it can be about
// (the one the DSC has), and what losing it means.
type dscAnnotationMark struct {
	key, manager string
	paths        [][]string
	meaning      string
}

// dscAnnotationMarks are this tool's annotations on the DSC that mark a
// field as its own: the MaaS portal's (serving.MaaSPortalAnnotation, read
// by the MaaS tab's portal row and put back by Clean up of MaaS). The
// others this tool reads are on other objects (the user IDs setting's, on
// MaasTenantConfig) or only live during one change (Diagnostics' retry
// annotation).
var dscAnnotationMarks = func() []dscAnnotationMark {
	m := dscAnnotationMark{key: serving.MaaSPortalAnnotation, manager: serving.MaaSPortalManager,
		meaning: "Clean up of MaaS will then leave the MaaS portal on: turn it off yourself when nobody needs it"}
	for _, k := range serving.MaaSPortalKeys {
		m.paths = append(m.paths, []string{"spec", "components", "dashboard", k, "managementState"})
	}
	return []dscAnnotationMark{m}
}()

// annotationMarkFor returns the mark of annotation key written by manager
// about path, if this tool keeps one.
func annotationMarkFor(key, manager string, path []string) (dscAnnotationMark, bool) {
	for _, m := range dscAnnotationMarks {
		if m.key == key && m.manager == manager && slices.ContainsFunc(m.paths, func(p []string) bool { return slices.Equal(p, path) }) {
			return m, true
		}
	}
	return dscAnnotationMark{}, false
}

// knownMark reports whether mk is a mark this tool keeps, on a toggle of
// byKey, with a value the mark can have: a state the toggle's schema allows
// or serving.MaaSPortalUnset (the state before was not set).
func knownMark(mk types.DSCAnnotationMark, byKey map[string]components.DSCToggle) bool {
	if _, ok := annotationMarkFor(mk.Annotation, mk.Manager, mk.Path); !ok {
		return false
	}
	t, ok := byKey[strings.Join(mk.Path[2:len(mk.Path)-1], ".")]
	return ok && t.Toggle && (mk.Value == serving.MaaSPortalUnset || slices.Contains(t.Allowed, mk.Value))
}

// recordedMarksRefusal checks what a record names against the CRD's toggles
// (byKey) before Finish uses it: "" when every owner and mark is one this
// tool writes, else why not.
func recordedMarksRefusal(owners []types.DSCFieldOwner, marks []types.DSCAnnotationMark, byKey map[string]components.DSCToggle) string {
	for _, o := range owners {
		if !knownOwnerPair(o, byKey) {
			return fmt.Sprintf("the recorded hard reset names field manager %s on %s, which is not a field this tool marks", o.Manager, strings.Join(o.Path, "."))
		}
	}
	for _, mk := range marks {
		if !knownMark(mk, byKey) {
			return fmt.Sprintf("the recorded hard reset names annotation %s=%q by %s on %s, which is not a mark this tool keeps", mk.Annotation, mk.Value, mk.Manager, strings.Join(mk.Path, "."))
		}
	}
	return ""
}

// togglesByKey indexes the CRD's toggle tree at a version.
func togglesByKey(spec map[string]any) map[string]components.DSCToggle {
	out := map[string]components.DSCToggle{}
	for _, t := range components.DSCToggleTree(spec) {
		out[t.Key()] = t
	}
	return out
}

// keptPaths returns the fields the new DSC obj keeps from the old one (old)
// with the same value: the managementState of each kept toggle, and the
// protected fields.
func (v *dscView) keptPaths(old map[string]any, kept []string, obj map[string]any) [][]string {
	var paths [][]string
	for _, key := range kept {
		if t, ok := v.byKey[key]; ok {
			paths = append(paths, slices.Concat([]string{"spec", "components"}, t.Path, []string{"managementState"}))
		}
	}
	for _, f := range v.protectedFields() {
		paths = append(paths, slices.Concat([]string{"spec", "components"}, strings.Split(f, ".")))
	}
	var out [][]string
	for _, p := range paths {
		was, inOld := components.LookupPath(old, p)
		now, inNew := components.LookupPath(obj, p)
		if inOld && inNew && kube.JSONEqual(was, now) {
			out = append(out, p)
		}
	}
	return out
}

// keptAnnotationMarks returns this tool's annotation marks on the old DSC
// (old, its metadata meta) whose field the new DSC obj keeps with the same
// value. A mark on a field the reset does not keep is left out: the field
// is the release default's now, not what this tool set.
func (v *dscView) keptAnnotationMarks(old map[string]any, meta kube.ObjectMeta, kept []string, obj map[string]any) []types.DSCAnnotationMark {
	paths := v.keptPaths(old, kept, obj)
	var out []types.DSCAnnotationMark
	for _, m := range dscAnnotationMarks {
		value, ok := meta.Annotations[m.key]
		if !ok {
			continue
		}
		for _, p := range m.paths {
			mk := types.DSCAnnotationMark{Annotation: m.key, Value: value, Manager: m.manager, Path: p}
			if slices.ContainsFunc(paths, func(k []string) bool { return slices.Equal(k, p) }) && knownMark(mk, v.byKey) {
				out = append(out, mk)
				break
			}
		}
	}
	return out
}

// keptFieldOwners returns, for each field the new DSC obj keeps from the
// old one (old, its metadata meta) with the same value (keptPaths), the
// managers that own it there and write it (knownOwnerPair). A field kept
// that no such manager owns has none.
func (v *dscView) keptFieldOwners(old map[string]any, meta kube.ObjectMeta, kept []string, obj map[string]any) []types.DSCFieldOwner {
	var out []types.DSCFieldOwner
	for _, p := range v.keptPaths(old, kept, obj) {
		var managers []string
		for _, e := range meta.ManagedFields {
			o := types.DSCFieldOwner{Manager: e.Manager, Path: p}
			if e.Subresource == "" && !slices.Contains(managers, e.Manager) && knownOwnerPair(o, v.byKey) &&
				meta.OwnsFieldPath([]string{e.Manager}, fieldsV1Path(p)...) {
				managers = append(managers, e.Manager)
			}
		}
		sort.Strings(managers)
		for _, m := range managers {
			out = append(out, types.DSCFieldOwner{Manager: m, Path: p})
		}
	}
	return out
}

// fieldOwnerAttempts bounds the writes of one manager or mark: the
// operator's status writes move the resourceVersion they are bound to, and
// each attempt reads the DSC again first.
const fieldOwnerAttempts = 3

// readDSCObject reads the DSC at path: the object, its metadata, and
// whether it exists.
func readDSCObject(c *kube.Client, path string) (map[string]any, kube.ObjectMeta, bool, error) {
	body, found, err := c.GetOptional(path)
	if err != nil || !found {
		return nil, kube.ObjectMeta{}, false, err
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return nil, kube.ObjectMeta{}, false, err
	}
	meta, err := kube.ParseObjectMeta(body)
	return obj, meta, true, err
}

// setFieldIn sets the field at path in obj, making the objects that hold
// it.
func setFieldIn(obj map[string]any, path []string, value any) {
	m := obj
	for _, k := range path[:len(path)-1] {
		next, ok := m[k].(map[string]any)
		if !ok {
			next = map[string]any{}
			m[k] = next
		}
		m = next
	}
	m[path[len(path)-1]] = value
}

// appliedLeaves returns the fields manager owns through its Apply entry on
// the object (meta), as paths of field names; ok is false when the entry
// owns something an apply of field values cannot name (a list item, a
// set, or a map owned as a whole).
func appliedLeaves(meta kube.ObjectMeta, manager string) (paths [][]string, ok bool) {
	ok = true
	var walk func(raw json.RawMessage, path []string)
	walk = func(raw json.RawMessage, path []string) {
		var node map[string]json.RawMessage
		if json.Unmarshal(raw, &node) != nil {
			ok = false
			return
		}
		children := 0
		for k, child := range node {
			if k == "." {
				continue
			}
			name, isField := strings.CutPrefix(k, "f:")
			if !isField {
				ok = false
				continue
			}
			children++
			walk(child, append(slices.Clone(path), name))
		}
		_, whole := node["."]
		switch {
		case children == 0 && whole:
			ok = false
		case children == 0 && len(path) > 0:
			paths = append(paths, path)
		}
	}
	for _, e := range meta.ManagedFields {
		if e.Manager != manager || e.Operation != "Apply" || e.Subresource != "" {
			continue
		}
		for k, child := range e.FieldsV1 {
			name, isField := strings.CutPrefix(k, "f:")
			if !isField {
				ok = false
				continue
			}
			walk(child, []string{name})
		}
	}
	return paths, ok
}

// markOutcome is what became of one owner or mark.
type markOutcome int

const (
	marked      markOutcome = iota // written; confirmed by the read after
	refused                        // the API server (or this tool, to drop nothing) refused the write
	changed                        // its field has another value than created: someone set it since
	unconfirmed                    // the DSC could not be read, was replaced, or the run stopped
)

type outcome struct {
	kind markOutcome
	why  string
}

// failed classifies a failed write: a stopped run or a read that failed
// cannot tell, anything else the API server refused.
func failed(c *kube.Client, what string, err error) outcome {
	if c.Context().Err() != nil {
		return outcome{unconfirmed, "the run was stopped: " + stopCause(c.Context())}
	}
	return outcome{refused, "the API server refused the " + what + ": " + rhoai.ConversionMessage(err)}
}

// readFailed classifies a read of the DSC that did not give the one this
// reset created.
func readFailed(c *kube.Client, err error, found bool) outcome {
	switch {
	case err != nil && c.Context().Err() != nil:
		return outcome{unconfirmed, "the run was stopped: " + stopCause(c.Context())}
	case err != nil:
		return outcome{unconfirmed, "the DataScienceCluster could not be read: " + rhoai.ConversionMessage(err)}
	case !found:
		return outcome{unconfirmed, "the DataScienceCluster this reset created is gone"}
	}
	return outcome{unconfirmed, "the DataScienceCluster was replaced since this reset created it"}
}

// applyFieldOwner makes manager an owner again of fields in the DSC at
// path: a server-side apply as manager (not forced, fieldValidation=Strict)
// of each field's value, bound to the DSC this reset created (its uid) as
// read right before (its resourceVersion), and only for a field whose
// value is still the one created (obj). An apply replaces the manager's
// earlier apply, and a field it owned that the new one leaves out would be
// dropped: so the fields its Apply entry already owns (an earlier attempt's)
// go into the body too, at their current value, and when the entry owns
// something the body cannot name the manager is not applied at all.
func applyFieldOwner(c *kube.Client, path, uid string, obj map[string]any, manager string, fields []types.DSCFieldOwner) []outcome {
	out := make([]outcome, len(fields))
	done := make([]bool, len(fields))
	fill := func(o outcome) []outcome {
		for i := range out {
			if !done[i] {
				out[i], done[i] = o, true
			}
		}
		return out
	}
	for attempt := 1; ; attempt++ {
		live, meta, found, err := readDSCObject(c, path)
		if err != nil || !found || uid == "" || meta.UID != uid || meta.ResourceVersion == "" {
			return fill(readFailed(c, err, found))
		}
		body := map[string]any{"apiVersion": obj["apiVersion"], "kind": "DataScienceCluster",
			"metadata": map[string]any{"name": meta.Name, "uid": uid, "resourceVersion": meta.ResourceVersion}}
		var applying [][]string
		for i, f := range fields {
			if done[i] {
				continue
			}
			want, _ := components.LookupPath(obj, f.Path)
			now, ok := components.LookupPath(live, f.Path)
			if !ok || !kube.JSONEqual(want, now) {
				out[i], done[i] = outcome{changed, "set to another value after the create"}, true
				continue
			}
			setFieldIn(body, f.Path, now)
			applying = append(applying, f.Path)
		}
		if len(applying) == 0 {
			return out
		}
		owned, ok := appliedLeaves(meta, manager)
		if !ok {
			return fill(outcome{refused, manager + " already owns fields an apply of these alone would drop, so this tool did not apply it"})
		}
		for _, p := range owned {
			if slices.ContainsFunc(applying, func(a []string) bool { return slices.Equal(a, p) }) {
				continue
			}
			if v, ok := components.LookupPath(live, p); ok {
				setFieldIn(body, p, v)
			}
		}
		raw, err := json.Marshal(body)
		if err != nil {
			return fill(outcome{refused, "the apply could not be encoded: " + err.Error()})
		}
		q := url.Values{"fieldManager": {manager}, "fieldValidation": {"Strict"}}
		_, _, err = c.Do(http.MethodPatch, path, "application/apply-patch+yaml", raw, q)
		switch {
		case err == nil:
			return fill(outcome{marked, ""})
		case kube.IsK8sConflict(err) && attempt < fieldOwnerAttempts:
			continue
		}
		return fill(failed(c, "apply", err))
	}
}

// applyAnnotationMark sets mark on the DSC at path: a merge patch of only
// that annotation as its field manager (as the part of this tool that
// writes it does), bound to the DSC this reset created (metadata.uid, which
// the API server refuses to change) as read right before (its
// resourceVersion), and only while the field it marks still has the value
// created (obj) and the annotation is absent or already has the value.
func applyAnnotationMark(c *kube.Client, path, uid string, obj map[string]any, mark types.DSCAnnotationMark) outcome {
	for attempt := 1; ; attempt++ {
		live, meta, found, err := readDSCObject(c, path)
		if err != nil || !found || uid == "" || meta.UID != uid || meta.ResourceVersion == "" {
			return readFailed(c, err, found)
		}
		want, _ := components.LookupPath(obj, mark.Path)
		if now, ok := components.LookupPath(live, mark.Path); !ok || !kube.JSONEqual(want, now) {
			return outcome{changed, fieldName(mark.Path) + " was set to another value after the create"}
		}
		if have, ok := meta.Annotations[mark.Annotation]; ok {
			if have == mark.Value {
				return outcome{marked, ""}
			}
			return outcome{changed, "the DataScienceCluster has it with another value now"}
		}
		raw, err := json.Marshal(map[string]any{"metadata": map[string]any{"uid": uid, "resourceVersion": meta.ResourceVersion,
			"annotations": map[string]any{mark.Annotation: mark.Value}}})
		if err != nil {
			return outcome{refused, "the patch could not be encoded: " + err.Error()}
		}
		_, _, err = c.Do(http.MethodPatch, path, "application/merge-patch+json", raw, url.Values{"fieldManager": {mark.Manager}})
		switch {
		case err == nil:
			return outcome{marked, ""}
		case kube.IsK8sConflict(err) && attempt < fieldOwnerAttempts:
			continue
		}
		return failed(c, "patch", err)
	}
}

// lostMarkMeaning says what a field without its mark means for the part of
// this tool that set it.
func lostMarkMeaning(o types.DSCFieldOwner) string {
	switch {
	case o.Manager == serving.MaaSDSCManager && fieldName(o.Path) == "aigateway.modelsAsAService.managementState":
		return "Clean up of MaaS will then ask you to turn MaaS off yourself"
	case o.Manager == serving.MaaSDSCManager:
		return "Clean up of MaaS will then leave " + fieldName(o.Path) + " as it is"
	case strings.HasPrefix(o.Manager, envkit.DSCComponentManagerPrefix):
		key := strings.TrimPrefix(o.Manager, envkit.DSCComponentManagerPrefix)
		return "Clean up will then not turn " + key + " back: turn it back yourself once nobody needs it"
	}
	return "this tool will then not change it back"
}

// ownersResult is what restoreFieldOwners did, a line per owner or mark in
// each class, with the names alone (for the activity log) of those that
// are not marked.
type ownersResult struct {
	restored, lost, changed, unconfirmed      []string
	lostNames, changedNames, unconfirmedNames []string
}

func (r *ownersResult) add(o outcome, name, manager, meaning string) {
	who := fmt.Sprintf("%s (%s)", name, manager)
	switch o.kind {
	case marked:
		r.restored = append(r.restored, who)
	case refused:
		r.lost = append(r.lost, fmt.Sprintf("%s (%s): %s", name, o.why, meaning))
		r.lostNames = append(r.lostNames, who)
	case changed:
		r.changed = append(r.changed, fmt.Sprintf("%s (%s)", name, o.why))
		r.changedNames = append(r.changedNames, who)
	default:
		r.unconfirmed = append(r.unconfirmed, fmt.Sprintf("%s (%s)", name, o.why))
		r.unconfirmedNames = append(r.unconfirmedNames, who)
	}
}

// restoreFieldOwners makes each of owners an owner again of its field in
// the DSC at path, which this reset created (uid) from obj, sets each of
// marks, then reads the DSC once more and confirms with the same tests the
// ownership checks make (kube.ObjectMeta.OwnsFieldPath; the annotation and
// its value) that each is there. owners and marks are known pairs
// (keptFieldOwners, keptAnnotationMarks, or a record recordedMarksRefusal
// accepted).
func restoreFieldOwners(c *kube.Client, path, uid string, obj map[string]any, owners []types.DSCFieldOwner, marks []types.DSCAnnotationMark) ownersResult {
	var res ownersResult
	byManager := map[string][]types.DSCFieldOwner{}
	var managers []string
	for _, o := range owners {
		if _, ok := byManager[o.Manager]; !ok {
			managers = append(managers, o.Manager)
		}
		byManager[o.Manager] = append(byManager[o.Manager], o)
	}
	sort.Strings(managers)
	var written []types.DSCFieldOwner
	for _, m := range managers {
		fields := byManager[m]
		for i, o := range applyFieldOwner(c, path, uid, obj, m, fields) {
			if o.kind == marked {
				written = append(written, fields[i])
			} else {
				res.add(o, fieldName(fields[i].Path), m, lostMarkMeaning(fields[i]))
			}
		}
	}
	var set []types.DSCAnnotationMark
	for _, mk := range marks {
		def, _ := annotationMarkFor(mk.Annotation, mk.Manager, mk.Path)
		if o := applyAnnotationMark(c, path, uid, obj, mk); o.kind != marked {
			res.add(o, "annotation "+mk.Annotation, mk.Manager, def.meaning)
		} else {
			set = append(set, mk)
		}
	}
	if len(written)+len(set) == 0 {
		return res
	}
	_, meta, found, err := readDSCObject(c, path)
	readOK := err == nil && found && meta.UID == uid
	for _, o := range written {
		switch {
		case !readOK:
			res.add(readFailed(c, err, found), fieldName(o.Path), o.Manager, "")
		case !meta.OwnsFieldPath([]string{o.Manager}, fieldsV1Path(o.Path)...):
			res.add(outcome{refused, "the API server did not record " + o.Manager + " as its owner"}, fieldName(o.Path), o.Manager, lostMarkMeaning(o))
		default:
			res.add(outcome{marked, ""}, fieldName(o.Path), o.Manager, "")
		}
	}
	for _, mk := range set {
		def, _ := annotationMarkFor(mk.Annotation, mk.Manager, mk.Path)
		name := "annotation " + mk.Annotation
		switch {
		case !readOK:
			res.add(readFailed(c, err, found), name, mk.Manager, "")
		case meta.Annotations[mk.Annotation] != mk.Value:
			res.add(outcome{refused, "the DataScienceCluster does not have it after the patch"}, name, mk.Manager, def.meaning)
		default:
			res.add(outcome{marked, ""}, name+"="+mk.Value, mk.Manager, "")
		}
	}
	return res
}

// restoreOwners runs restoreFieldOwners after the create of a hard reset
// (activity: "hard-reset-dsc" or "finish-hard-reset-dsc") of DSC name, and
// records in the activity log what is not marked. It returns the logs, the
// warning for the result ("" when every owner and mark is back, or there
// was none), and whether the run was stopped meanwhile.
func restoreOwners(c *kube.Client, activity, name, path, uid string, obj map[string]any, owners []types.DSCFieldOwner, marks []types.DSCAnnotationMark) (logs []string, warning string, stopped bool) {
	if len(owners)+len(marks) == 0 {
		return nil, "", false
	}
	res := restoreFieldOwners(c, path, uid, obj, owners, marks)
	stopped = c.Context().Err() != nil
	if len(res.restored) > 0 {
		logs = append(logs, "This tool's marks on the fields it kept are back: "+strings.Join(res.restored, ", "))
	}
	var parts, names []string
	if len(res.lost) > 0 {
		parts = append(parts, "These kept fields lost this tool's mark, so this tool now treats them as set by someone else: "+strings.Join(res.lost, "; ")+".")
		names = append(names, "kept fields lost this tool's mark: "+strings.Join(res.lostNames, ", "))
	}
	if len(res.changed) > 0 {
		parts = append(parts, "These kept fields were changed after the create, so they are no longer this tool's: "+strings.Join(res.changed, "; ")+".")
		names = append(names, "changed after the create: "+strings.Join(res.changedNames, ", "))
	}
	if len(res.unconfirmed) > 0 {
		parts = append(parts, "This tool could not confirm its mark on: "+strings.Join(res.unconfirmed, "; ")+".")
		names = append(names, "could not confirm the tool's mark on: "+strings.Join(res.unconfirmedNames, ", "))
	}
	if stopped {
		parts = append(parts, "The reset was stopped ("+stopCause(c.Context())+") while it put back these marks: use Finish the hard reset on the Components page to put back the rest.")
	}
	if len(parts) == 0 {
		return logs, "", false
	}
	warning = "The DataScienceCluster exists. " + strings.Join(parts, " ")
	logs = append(logs, warning)
	record.Action(c, activity, name+": created; "+strings.Join(names, "; "), false)
	return logs, warning, stopped
}

// restoreAfterCreate puts back the marks rec names on the DSC at path that
// the reset (or Finish) created (uid) from obj. While it does, the record
// says so (phase DSCHardResetRestoring, the new UID); it is cleared once
// done, whatever became of each mark, and kept when the run was stopped, so
// Finish the hard reset puts back the rest.
func restoreAfterCreate(c *kube.Client, rec *types.DSCHardResetRecord, activity, path, uid string, obj map[string]any) (logs []string, warning string) {
	if len(rec.FieldOwners)+len(rec.AnnotationMarks) == 0 {
		record.ClearDSCHardResetRecord(c)
		return nil, ""
	}
	rec.Phase, rec.NewUID = types.DSCHardResetRestoring, uid
	if err := record.SaveDSCHardResetRecord(c, rec); err != nil {
		logs = append(logs, "Could not record that this tool's marks are being put back ("+err.Error()+"): if the run stops now, Finish the hard reset cannot put back the rest.")
	}
	more, warning, stopped := restoreOwners(c, activity, rec.Name, path, uid, obj, rec.FieldOwners, rec.AnnotationMarks)
	logs = append(logs, more...)
	if !stopped {
		record.ClearDSCHardResetRecord(c)
	}
	return logs, warning
}
