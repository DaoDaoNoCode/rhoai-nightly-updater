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

// fieldGuardManager reports whether manager is one whose ownership of a
// DataScienceCluster field this tool reads as "still as this tool set it":
// an Environment feature's component manager or MaaS's.
func fieldGuardManager(manager string) bool {
	return manager == serving.MaaSDSCManager || strings.HasPrefix(manager, envkit.DSCComponentManagerPrefix)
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

// keptPaths returns the fields the new DSC obj keeps from the old one with
// the same value: the managementState of each kept toggle, and the
// protected fields.
func (v *dscView) keptPaths(kept []string, obj map[string]any) [][]string {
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
		old, inOld := components.LookupPath(v.obj, p)
		now, inNew := components.LookupPath(obj, p)
		if inOld && inNew && kube.JSONEqual(old, now) {
			out = append(out, p)
		}
	}
	return out
}

// keptAnnotationMarks returns this tool's annotation marks on the old DSC
// whose field the new DSC obj keeps with the same value. A mark on a field
// the reset does not keep is left out: the field is the release default's
// now, not what this tool set.
func (v *dscView) keptAnnotationMarks(kept []string, obj map[string]any) []types.DSCAnnotationMark {
	paths := v.keptPaths(kept, obj)
	var out []types.DSCAnnotationMark
	for _, m := range dscAnnotationMarks {
		value, ok := v.meta.Annotations[m.key]
		if !ok {
			continue
		}
		for _, p := range m.paths {
			if slices.ContainsFunc(paths, func(k []string) bool { return slices.Equal(k, p) }) {
				out = append(out, types.DSCAnnotationMark{Annotation: m.key, Value: value, Manager: m.manager, Path: p})
				break
			}
		}
	}
	return out
}

// keptFieldOwners returns, for each field the new DSC obj keeps from the
// old one with the same value (keptPaths), the managers that guard a field
// (fieldGuardManager) and own it in the old DSC as read. A field kept that
// no such manager owns has none.
func (v *dscView) keptFieldOwners(kept []string, obj map[string]any) []types.DSCFieldOwner {
	var out []types.DSCFieldOwner
	for _, p := range v.keptPaths(kept, obj) {
		var managers []string
		for _, e := range v.meta.ManagedFields {
			if e.Subresource == "" && fieldGuardManager(e.Manager) && !slices.Contains(managers, e.Manager) &&
				v.meta.OwnsFieldPath([]string{e.Manager}, fieldsV1Path(p)...) {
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

// fieldOwnerAttempts bounds the applies of one manager: the operator's
// status writes move the resourceVersion the apply is bound to, and each
// attempt reads the DSC again first.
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

// applyFieldOwner makes manager an owner again of fields in the DSC at
// path: a server-side apply as manager (not forced, fieldValidation=Strict)
// of each field's value, bound to the DSC this reset created (its uid) as
// read right before (its resourceVersion), and only for a field whose
// value is still the one created (obj). It returns why each field was not
// applied ("" when it was).
func applyFieldOwner(c *kube.Client, path, uid string, obj map[string]any, manager string, fields []types.DSCFieldOwner) []string {
	reasons := make([]string, len(fields))
	fill := func(why string) []string {
		for i := range reasons {
			if reasons[i] == "" {
				reasons[i] = why
			}
		}
		return reasons
	}
	for attempt := 1; ; attempt++ {
		live, meta, found, err := readDSCObject(c, path)
		switch {
		case err != nil:
			return fill("the DataScienceCluster could not be read: " + rhoai.ConversionMessage(err))
		case !found || uid == "" || meta.UID != uid || meta.ResourceVersion == "":
			return fill("the DataScienceCluster this reset created was deleted or replaced since")
		}
		body := map[string]any{"apiVersion": obj["apiVersion"], "kind": "DataScienceCluster",
			"metadata": map[string]any{"name": meta.Name, "uid": uid, "resourceVersion": meta.ResourceVersion}}
		applying := 0
		for i, f := range fields {
			if reasons[i] != "" {
				continue
			}
			want, _ := components.LookupPath(obj, f.Path)
			now, ok := components.LookupPath(live, f.Path)
			if !ok || !kube.JSONEqual(want, now) {
				reasons[i] = "it was set to another value after the create"
				continue
			}
			setFieldIn(body, f.Path, now)
			applying++
		}
		if applying == 0 {
			return reasons
		}
		raw, err := json.Marshal(body)
		if err != nil {
			return fill("the apply could not be encoded: " + err.Error())
		}
		q := url.Values{"fieldManager": {manager}, "fieldValidation": {"Strict"}}
		_, _, err = c.Do(http.MethodPatch, path, "application/apply-patch+yaml", raw, q)
		switch {
		case err == nil:
			return reasons
		case kube.IsK8sConflict(err) && attempt < fieldOwnerAttempts:
			continue
		}
		return fill("the API server refused the apply: " + rhoai.ConversionMessage(err))
	}
}

// applyAnnotationMark sets mark on the DSC at path: a merge patch of only
// that annotation as its field manager (as the part of this tool that
// writes it does), bound to the DSC this reset created (metadata.uid, which
// the API server refuses to change) as read right before (its
// resourceVersion), and only while the field it marks still has the value
// created (obj) and the annotation is absent or already has the value. It
// returns why it was not set ("" when it was).
func applyAnnotationMark(c *kube.Client, path, uid string, obj map[string]any, mark types.DSCAnnotationMark) string {
	for attempt := 1; ; attempt++ {
		live, meta, found, err := readDSCObject(c, path)
		switch {
		case err != nil:
			return "the DataScienceCluster could not be read: " + rhoai.ConversionMessage(err)
		case !found || uid == "" || meta.UID != uid || meta.ResourceVersion == "":
			return "the DataScienceCluster this reset created was deleted or replaced since"
		}
		want, _ := components.LookupPath(obj, mark.Path)
		if now, ok := components.LookupPath(live, mark.Path); !ok || !kube.JSONEqual(want, now) {
			return fieldName(mark.Path) + " was set to another value after the create"
		}
		if have, ok := meta.Annotations[mark.Annotation]; ok {
			if have == mark.Value {
				return ""
			}
			return "the DataScienceCluster has it with another value now"
		}
		raw, err := json.Marshal(map[string]any{"metadata": map[string]any{"uid": uid, "resourceVersion": meta.ResourceVersion,
			"annotations": map[string]any{mark.Annotation: mark.Value}}})
		if err != nil {
			return "the patch could not be encoded: " + err.Error()
		}
		_, _, err = c.Do(http.MethodPatch, path, "application/merge-patch+json", raw, url.Values{"fieldManager": {mark.Manager}})
		switch {
		case err == nil:
			return ""
		case kube.IsK8sConflict(err) && attempt < fieldOwnerAttempts:
			continue
		}
		return "the API server refused the patch: " + rhoai.ConversionMessage(err)
	}
}

// ownersResult is what restoreFieldOwners did: a line per field that is
// this tool's again, and per field that is not.
type ownersResult struct {
	restored []string
	lost     []string
	// lostNames are the lost fields with their managers, for the activity
	// log (no reasons).
	lostNames []string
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

// restoreFieldOwners makes each of owners (from keptFieldOwners) an owner
// again of its field in the DSC at path, which this reset created (uid)
// from obj, sets each of marks (keptAnnotationMarks), then reads the DSC
// once more and confirms with the same tests the ownership checks make
// (kube.ObjectMeta.OwnsFieldPath; the annotation and its value) that each
// is there. A recorded owner that is not a guard manager, a mark that is
// not one of dscAnnotationMarks, or a field outside spec.components, is
// not applied (the record is read back from a ConfigMap).
func restoreFieldOwners(c *kube.Client, path, uid string, obj map[string]any, owners []types.DSCFieldOwner, marks []types.DSCAnnotationMark) ownersResult {
	var res ownersResult
	lost := func(o types.DSCFieldOwner, why string) {
		res.lost = append(res.lost, fmt.Sprintf("%s (%s): %s", fieldName(o.Path), why, lostMarkMeaning(o)))
		res.lostNames = append(res.lostNames, fmt.Sprintf("%s (%s)", fieldName(o.Path), o.Manager))
	}
	byManager := map[string][]types.DSCFieldOwner{}
	var managers []string
	for _, o := range owners {
		if !fieldGuardManager(o.Manager) || len(o.Path) < 3 || o.Path[0] != "spec" || o.Path[1] != "components" {
			lost(o, "the record names a field or field manager this tool does not mark")
			continue
		}
		if _, ok := byManager[o.Manager]; !ok {
			managers = append(managers, o.Manager)
		}
		byManager[o.Manager] = append(byManager[o.Manager], o)
	}
	sort.Strings(managers)
	var applied []types.DSCFieldOwner
	for _, m := range managers {
		fields := byManager[m]
		for i, why := range applyFieldOwner(c, path, uid, obj, m, fields) {
			if why != "" {
				lost(fields[i], why)
			} else {
				applied = append(applied, fields[i])
			}
		}
	}
	lostMark := func(mk types.DSCAnnotationMark, meaning, why string) {
		res.lost = append(res.lost, fmt.Sprintf("annotation %s (%s): %s", mk.Annotation, why, meaning))
		res.lostNames = append(res.lostNames, fmt.Sprintf("annotation %s (%s)", mk.Annotation, mk.Manager))
	}
	var set []types.DSCAnnotationMark
	for _, mk := range marks {
		def, ok := annotationMarkFor(mk.Annotation, mk.Manager, mk.Path)
		if !ok {
			lostMark(mk, "this tool will then not change its field back", "the record names an annotation this tool does not keep")
			continue
		}
		if why := applyAnnotationMark(c, path, uid, obj, mk); why != "" {
			lostMark(mk, def.meaning, why)
			continue
		}
		set = append(set, mk)
	}
	if len(applied)+len(set) == 0 {
		return res
	}
	_, meta, found, err := readDSCObject(c, path)
	for _, mk := range set {
		def, _ := annotationMarkFor(mk.Annotation, mk.Manager, mk.Path)
		switch {
		case err != nil:
			lostMark(mk, def.meaning, "the DataScienceCluster could not be read to confirm it: "+rhoai.ConversionMessage(err))
		case !found || meta.UID != uid:
			lostMark(mk, def.meaning, "the DataScienceCluster this reset created was deleted or replaced since")
		case meta.Annotations[mk.Annotation] != mk.Value:
			lostMark(mk, def.meaning, "the DataScienceCluster does not have it after the patch")
		default:
			res.restored = append(res.restored, fmt.Sprintf("annotation %s=%s (%s)", mk.Annotation, mk.Value, mk.Manager))
		}
	}
	for _, o := range applied {
		switch {
		case err != nil:
			lost(o, "the DataScienceCluster could not be read to confirm it: "+rhoai.ConversionMessage(err))
		case !found || meta.UID != uid:
			lost(o, "the DataScienceCluster this reset created was deleted or replaced since")
		case !meta.OwnsFieldPath([]string{o.Manager}, fieldsV1Path(o.Path)...):
			lost(o, "the API server did not record "+o.Manager+" as its owner")
		default:
			res.restored = append(res.restored, fmt.Sprintf("%s (%s)", fieldName(o.Path), o.Manager))
		}
	}
	return res
}

// restoreOwners runs restoreFieldOwners (owners and marks) after the
// create of a hard reset (activity: "hard-reset-dsc" or
// "finish-hard-reset-dsc") of DSC name, and
// records fields that lost this tool's mark in the activity log. It
// returns the logs and the warning for the result ("" when every field is
// this tool's again, or there was none).
func restoreOwners(c *kube.Client, activity, name, path, uid string, obj map[string]any, owners []types.DSCFieldOwner, marks []types.DSCAnnotationMark) (logs []string, warning string) {
	if len(owners)+len(marks) == 0 {
		return nil, ""
	}
	res := restoreFieldOwners(c, path, uid, obj, owners, marks)
	if len(res.restored) > 0 {
		logs = append(logs, "This tool's marks on the fields it kept are back: "+strings.Join(res.restored, ", "))
	}
	if len(res.lost) == 0 {
		return logs, ""
	}
	warning = "The DataScienceCluster exists, but these kept fields lost this tool's mark, so this tool now treats them as set by someone else: " + strings.Join(res.lost, "; ") + "."
	logs = append(logs, warning)
	record.Action(c, activity, name+": created, but kept fields lost this tool's mark: "+strings.Join(res.lostNames, ", "), false)
	return logs, warning
}
