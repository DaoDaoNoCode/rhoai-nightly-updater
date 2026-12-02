package observability

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/argo"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/envkit"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/serving"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/storage"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// Step IDs (unique among the MaaS setup's, which runs after them when MaaS
// is set up with usage logs).
const (
	StepCheck    = "observability-check"
	StepStorage  = "usage-logs-storage"
	StepSettings = "monitoring-settings"
	StepReady    = "monitoring-ready"
	StepGC       = "monitoring-gc"
	StepLeft     = "monitoring-leftovers"
)

// secretAnnotation is on the usage-logs Secret: what it is for.
const secretAnnotation = "rhoai-nightly-updater/usage-logs"

// ValidateRequest returns why req cannot run, or "".
func ValidateRequest(req types.ObservabilityRequest) string {
	if req.Action != "setup" && req.Action != "teardown" {
		return "action must be setup or teardown"
	}
	return ""
}

// Run sets up ("observability-check", the operators' steps,
// "usage-logs-storage", "monitoring-settings", "monitoring-ready") or
// cleans up ("observability-check", "monitoring-settings", "monitoring-gc",
// "monitoring-leftovers", "usage-logs-storage") the usage logs and the
// dashboards, as one operation with streamed steps.
func Run(c *kube.Client, req types.ObservabilityRequest, onStep func(types.UpdateStepEvent)) (*types.OperationResponse, error) {
	m := &serving.Run{Client: c, Emit: onStep, Activity: req.Action + "-observability", Target: "usage logs and dashboards"}
	if problem := ValidateRequest(req); problem != "" {
		return m.Fail(StepCheck, problem, "validation", "invalid request")
	}
	if req.Action == "teardown" {
		return teardown(m)
	}
	if r, err := SetUp(m); r != nil || err != nil {
		return r, err
	}
	slog.Info("observability set up", "user", kube.GetUser(c))
	return m.Done("Usage logs and the dashboards are set up. New calls through the MaaS gateway show in the usage dashboards (RHOAI dashboard, Observe & monitor) once they are made; older calls were not logged.")
}

// SetUp runs Set up's steps on m; it returns a response only when it
// stopped (MaaS's setup goes on after it otherwise).
func SetUp(m *serving.Run) (*types.OperationResponse, error) {
	c := m.Client
	m.Step(StepCheck, "running", "Checking what usage logs and the dashboards need on the cluster")
	v := read(c)
	if v.refusal != "" {
		return m.Fail(StepCheck, v.refusal, kube.FirstNonEmpty(v.code, "prerequisites"), "check failed")
	}
	storageClass := v.storageClass
	// Every write as a server-side dry run first.
	if err := v.ops.DryRun(c); err != nil {
		return m.Fail(StepCheck, fmt.Sprintf("%v. Nothing was changed.%s", err, kube.TemplateHint(err)), serving.MaaSWriteCode(err), "dry run failed")
	}
	var secretMeta kube.ObjectMeta
	var secretFound bool
	var current storage.S3Keys
	_, logsByTool := v.rec.Added[fieldUsageLogs]
	storageByTool := logsByTool || v.rec.Storage
	if v.addUsageLogs || storageByTool {
		var err error
		current, secretMeta, secretFound, err = storage.UsageLogsSecretKeys(c, v.ns)
		if err != nil {
			return m.Fail(StepCheck, fmt.Sprintf("Cannot read Secret %s/%s; nothing was changed: %v.%s", v.ns, storage.UsageLogsSecret, err, kube.TemplateHint(err)), kube.ErrorCodeFromK8sErr(err), "check failed")
		}
		if secretFound && !serving.ToolOwned(secretMeta) {
			return m.Fail(StepCheck, fmt.Sprintf("Secret %s/%s exists and was not created by this tool, so this tool does not change it. Nothing was changed.", v.ns, storage.UsageLogsSecret), "not_managed", "foreign secret")
		}
		_, _, _, dryErr := writeSecret(c, v.ns, storage.S3Keys{AccessKey: "dry-run", SecretKey: "dry-run"}, "dry-run", secretMeta, secretFound, true, m.Moved())
		if dryErr != nil {
			return m.Fail(StepCheck, fmt.Sprintf("The API server rejects Secret %s/%s: %v. %s", v.ns, storage.UsageLogsSecret, dryErr, m.NothingChanged()), serving.MaaSWriteCode(dryErr), "dry run failed")
		}
	}
	body, _ := settingsPatch(v, storageClass, nil)
	if body != nil {
		if _, err := patchDSCI(c, v.d, body, true); err != nil {
			return m.Fail(StepCheck, fmt.Sprintf("The API server rejects the monitoring fields in DSCInitialization %s: %v. %s%s", v.d.Meta.Name, err, m.NothingChanged(), kube.TemplateHint(err)), serving.MaaSWriteCode(err), "dry run failed")
		}
	}
	m.Step(StepCheck, "success", "Everything Set up changes is checked.")

	// 1. The operators.
	if r, err := v.ops.Install(m); r != nil || err != nil {
		return r, err
	}
	// 2. The usage-logs storage, after a record that it may exist (so Clean
	// up sees a setup that stops before the fields are added).
	if v.addUsageLogs || storageByTool {
		// The names come from the record when an earlier run drew them
		// (resume: what exists under them is that run's); else new ones
		// are drawn and recorded before anything is made.
		resume := v.recOK && v.rec.names().Complete()
		if v.recOK && v.rec.Storage && !resume {
			return m.Fail(StepStorage, missingNamesText(v.rec, v.ns)+" Set up does not continue it.", "not_managed", "record without names")
		}
		prevRec, prevOK := v.rec, v.recOK
		if !resume {
			drawn, err := storage.NewUsageLogsNames()
			if err != nil {
				return m.Fail(StepStorage, "Cannot draw the usage-logs bucket's name: "+err.Error()+". Nothing was made.", "internal", "names failed")
			}
			intent := v.rec
			intent.Storage, intent.Bucket, intent.User, intent.Secret = true, drawn.Bucket, drawn.User, storage.UsageLogsSecret
			if intent.At == "" {
				intent.At = kube.NowRFC3339()
			}
			if intent.Added == nil {
				intent.Added = map[string]AddedField{}
			}
			answer, err := patchDSCI(c, v.d, map[string]any{"metadata": map[string]any{"annotations": map[string]any{RecordAnnotation: recordJSON(intent)}}}, false)
			if err != nil {
				return m.Fail(StepStorage, fmt.Sprintf("Cannot record on DSCInitialization %s which bucket and user this tool makes, so it made none of them: %v.%s", v.d.Meta.Name, err, kube.TemplateHint(err)), serving.MaaSWriteCode(err), "record failed")
			}
			v.d, v.rec, v.recOK = answer, intent, true
		}
		nm := v.rec.names()
		m.Step(StepStorage, "running", fmt.Sprintf("Making bucket %s and SeaweedFS user %s on this tool's S3 storage, and Secret %s/%s", nm.Bucket, nm.User, v.ns, storage.UsageLogsSecret))
		keys, fresh, err := storage.ProvisionUsageLogsKey(c, nm, current, resume)
		if errors.Is(err, storage.ErrUsageLogsNameTaken) {
			// Nothing was made under the drawn names: they leave the record
			// (Clean up must never delete someone else's bucket by them).
			if perr := forgetNames(c, prevRec, prevOK); perr != nil {
				err = fmt.Errorf("%w; and the drawn names could not be taken off the DSCInitialization's record (%w): remove annotation %s by hand", err, perr, RecordAnnotation)
			}
			return m.Fail(StepStorage, err.Error()+".", "conflict", "name taken")
		}
		if err != nil {
			return m.Fail(StepStorage, fmt.Sprintf("%v. Set up again to continue.", err), "s3_keys", "usage-logs key failed")
		}
		if fresh || !secretFound {
			if _, _, _, err := writeSecret(c, v.ns, keys, nm.Bucket, secretMeta, secretFound, false, nil); err != nil {
				return m.Fail(StepStorage, fmt.Sprintf("Failed to write Secret %s/%s: %v. Set up again to continue.", v.ns, storage.UsageLogsSecret, err), serving.MaaSWriteCode(err), "secret write failed")
			}
			m.Logs = append(m.Logs, fmt.Sprintf("OK: Secret %s/%s written", v.ns, storage.UsageLogsSecret))
		}
		m.Step(StepStorage, "success", fmt.Sprintf("Bucket %s, SeaweedFS user %s (its key reaches that bucket only) and Secret %s/%s are ready.", nm.Bucket, nm.User, v.ns, storage.UsageLogsSecret))
	}
	// 3. The DSCInitialization.
	d := v.d
	if body != nil {
		m.Step(StepSettings, "running", fmt.Sprintf("Adding the monitoring fields to DSCInitialization %s", d.Meta.Name))
		before, err := names(c, v.ns)
		if err != nil {
			return m.Fail(StepSettings, fmt.Sprintf("Cannot list what namespace %s has before the change; the DSCInitialization was not changed: %v.%s", v.ns, err, kube.TemplateHint(err)), kube.ErrorCodeFromK8sErr(err), "list failed")
		}
		body, rec := settingsPatch(v, storageClass, &before)
		answer, err := patchDSCI(c, d, body, false)
		if err != nil {
			return m.Fail(StepSettings, fmt.Sprintf("Failed to change DSCInitialization %s: %v. Set up again to continue.%s", d.Meta.Name, err, kube.TemplateHint(err)), serving.MaaSWriteCode(err), "dsci patch failed")
		}
		d, v.rec, v.recOK = answer, rec, true
		m.Logs = append(m.Logs, "OK: DSCInitialization "+d.Meta.Name+" spec.monitoring changed")
		m.Step(StepSettings, "success", fmt.Sprintf("DSCInitialization %s sets usage logs and metrics storage; RHOAI's operator deploys the stack.", d.Meta.Name))
	} else {
		m.Step(StepSettings, "success", fmt.Sprintf("DSCInitialization %s sets usage logs and metrics storage already.", d.Meta.Name))
	}
	// 4. Ready, then what the stack made is recorded for Clean up. The run
	// that added the fields records what appeared since its mark; a later
	// Set up records only the disks it proves the stack made (a StatefulSet
	// whose owners lead to RHOAI's Monitoring CR, all made since the mark)
	// and the certificates' Secrets the certificate proof ties to it.
	r, err := waitReady(m)
	if body != nil {
		if _, lerr := recordLeft(c, v.ns, false); lerr != nil {
			m.Logs = append(m.Logs, "Could not record the disks the stack made (Clean up then lists them instead of deleting them): "+lerr.Error())
		}
	} else {
		notes, lerr := recordLeft(c, v.ns, true)
		m.Logs = append(m.Logs, notes...)
		if lerr != nil {
			m.Logs = append(m.Logs, "Could not check the disks the stack made after the last Set up ended (Clean up keeps them): "+lerr.Error())
		}
	}
	if r != nil {
		r.Logs = m.Logs
	}
	return r, err
}

// forgetNames puts the record back to what it was before this run drew
// names (prev; none: the annotation goes).
func forgetNames(c *kube.Client, prev Record, had bool) error {
	if !had {
		return dropRecord(c)
	}
	d, found, err := readDSCI(c)
	if err != nil || !found {
		return err
	}
	_, err = patchDSCI(c, d, map[string]any{"metadata": map[string]any{"annotations": map[string]any{RecordAnnotation: recordJSON(prev)}}}, false)
	return err
}

// settingsPatch is the DSCInitialization merge patch that adds the missing
// fields with the record that names them (nil when nothing is missing).
func settingsPatch(v *view, storageClass string, before *Names) (map[string]any, Record) {
	if !v.addMetrics && !v.addUsageLogs {
		return nil, v.rec
	}
	// An earlier setup's record is extended: its fields with their values
	// before, the names, what it recorded the stack left, and its time (the
	// baseline of "made after"; what appeared since is in the new Before).
	rec := v.rec
	rec.Storage = v.rec.Storage || v.addUsageLogs
	rec.Added = map[string]AddedField{}
	for name, f := range v.rec.Added {
		rec.Added[name] = f
	}
	rec.Before = before
	if rec.At == "" {
		rec.At = kube.NowRFC3339()
	}
	monitoring := map[string]any{}
	if v.addMetrics {
		set := metricsStorageValue()
		monitoring["metrics"] = map[string]any{"storage": set}
		rec.Added[fieldMetricsStorage] = AddedField{Previous: rawJSON(nil), Set: rawJSON(set)}
	}
	if v.addUsageLogs {
		set := usageLogsValue(storageClass)
		monitoring["usageLogs"] = set
		rec.Added[fieldUsageLogs] = AddedField{Previous: rawJSON(nil), Set: rawJSON(set)}
	}
	return map[string]any{
		"metadata": map[string]any{"annotations": map[string]any{RecordAnnotation: recordJSON(rec)}},
		"spec":     map[string]any{"monitoring": monitoring},
	}, rec
}

// defaultStorageClass is the cluster's default StorageClass ("" none).
// With several, Kubernetes uses the newest (Kubernetes docs, Storage
// Classes, "Default StorageClass"), and so does this.
func defaultStorageClass(c *kube.Client) (string, error) {
	var items []struct {
		Metadata kube.ObjectMeta `json:"metadata"`
	}
	if err := c.ListInto(rhoai.ClusterPath("storage.k8s.io/v1", "storageclasses", ""), &items); err != nil {
		return "", err
	}
	name, newest := "", ""
	for _, it := range items {
		a := it.Metadata.Annotations
		if a[defaultClassAnnotation] != "true" && a[betaDefaultClassAnnotation] != "true" {
			continue
		}
		// The newest; among equally new ones, the first by name
		// (Kubernetes' storage admission, pkg/volume/util GetDefaultClass).
		ts := it.Metadata.CreationTimestamp
		if name == "" || ts > newest || (ts == newest && it.Metadata.Name < name) {
			name, newest = it.Metadata.Name, ts
		}
	}
	return name, nil
}

// writeSecret creates or updates this tool's usage-logs Secret.
func writeSecret(c *kube.Client, ns string, keys storage.S3Keys, bucket string, current kube.ObjectMeta, found, dryRun bool, moved *envkit.MovedRecords) (string, kube.ObjectMeta, bool, error) {
	data := map[string]any{}
	for k, val := range storage.UsageLogsSecretData(keys, bucket) {
		data[k] = val
	}
	obj := map[string]any{
		"apiVersion": "v1", "kind": "Secret", "type": "Opaque",
		"metadata": map[string]any{"name": storage.UsageLogsSecret, "namespace": ns, "labels": envkit.ToolLabels(),
			"annotations": map[string]any{secretAnnotation: fmt.Sprintf("S3 key for bucket %s, for RHOAI's usage logs (the Observability tab)", bucket)}},
		"stringData": data,
	}
	path := rhoai.NamespacedPath("v1", "secrets", ns, storage.UsageLogsSecret)
	return envkit.EnsureToolObject(c, "Secret "+ns+"/"+storage.UsageLogsSecret, path, envkit.WithToolFieldManager(rhoai.NamespacedPath("v1", "secrets", ns, "")), obj, current, found,
		func() (kube.ObjectMeta, bool, error) { return kube.ReadObjectMeta(c, path) }, serving.ToolOwned, dryRun, moved)
}

// waitReady waits until the Monitoring CR reports the stack available
// (waitedConditions, each for its latest spec). COOVersionCompatible False
// with VersionUnavailable is not waited for: it clears by itself.
func waitReady(m *serving.Run) (*types.OperationResponse, error) {
	c := m.Client
	m.Step(StepReady, "running", "Waiting for RHOAI's operator to report the monitoring stack, Perses and the usage logs available (about 3 minutes)")
	last := ""
	start := kube.Clock().Now()
	done, err := kube.WaitForGone(c, readyTimeout, pollInterval, func(cc *kube.Client) (bool, error) {
		mon, err := readMonitoring(cc)
		if err != nil {
			return false, err
		}
		waiting := notAvailable(mon, waitedConditions)
		if msg := strings.Join(waiting, "; "); msg != last && msg != "" {
			last = msg
			m.Step(StepReady, "running", "Waiting: "+msg)
		}
		return len(waiting) == 0, nil
	})
	switch {
	case err != nil:
		return m.Fail(StepReady, serving.StoppedWaitingText("the monitoring stack", kube.Clock().Since(start), err)+" What was set up stays; Set up again to wait again.", kube.FirstNonEmpty(kube.ErrorCodeFromK8sErr(err), "cancelled"), "ready wait failed")
	case !done:
		return m.Fail(StepReady, fmt.Sprintf("Not ready after %s (%s). What was set up stays; the tab shows each part, and Set up again waits again.", serving.ClockText(readyTimeout), last), "not_ready", "not ready")
	}
	m.Step(StepReady, "success", "RHOAI's operator reports the monitoring stack, Perses and the usage logs available.")
	return nil, nil
}

// notAvailable lists the conditions of mon among want that are not True
// for its latest spec, with what they say.
func notAvailable(mon *monitoringCR, want []string) []string {
	if mon == nil {
		return []string{"the Monitoring CR does not exist yet"}
	}
	var out []string
	for _, t := range want {
		cond, ok := mon.condition(t)
		switch {
		case !ok:
			out = append(out, t+": not reported yet")
		case !mon.current(cond):
			out = append(out, t+": not reconciled yet")
		case cond.Status != "True":
			out = append(out, fmt.Sprintf("%s: %s", t, kube.TruncateText(kube.FirstNonEmpty(cond.Message, cond.Reason, cond.Status), 200)))
		}
	}
	return out
}

// --- what the stack leaves ----------------------------------------------------------

// meta is an object's metadata (a metadata-only list: no Secret data).
type meta struct {
	Metadata kube.ObjectMeta `json:"metadata"`
}

func listMeta(c *kube.Client, path string) ([]meta, error) {
	var items []meta
	if err := c.MetadataOnly().ListInto(path, &items); err != nil {
		return nil, err
	}
	return items, nil
}

func listPVCMeta(c *kube.Client, ns string) ([]meta, error) {
	return listMeta(c, rhoai.NamespacedPath("v1", "persistentvolumeclaims", ns, ""))
}

func listSecretMeta(c *kube.Client, ns string) ([]meta, error) {
	return listMeta(c, rhoai.NamespacedPath("v1", "secrets", ns, ""))
}

// names lists the PVCs and Secrets of ns.
func names(c *kube.Client, ns string) (Names, error) {
	var out Names
	pvcs, err := listPVCMeta(c, ns)
	if err != nil {
		return out, err
	}
	secrets, err := listSecretMeta(c, ns)
	if err != nil {
		return out, err
	}
	for _, p := range pvcs {
		out.PVCs = append(out.PVCs, p.Metadata.Name)
	}
	for _, s := range secrets {
		out.Secrets = append(out.Secrets, s.Metadata.Name)
	}
	sort.Strings(out.PVCs)
	sort.Strings(out.Secrets)
	return out, nil
}

// leftover reports whether an object of the monitoring namespace is one the
// stack made after this tool's change that its garbage collection leaves:
// not there before, made after the record's time, with no owner, and none
// of OpenShift's own (a ServiceAccount's Secrets, a Service's serving
// certificate: those go with their owner or are made again).
func leftover(m kube.ObjectMeta, before []string, at string) bool {
	if slices.Contains(before, m.Name) || m.Name == storage.UsageLogsSecret || len(m.OwnerReferences) > 0 {
		return false
	}
	for _, a := range []string{"kubernetes.io/service-account.name", "service.beta.openshift.io/originating-service-name"} {
		if _, ok := m.Annotations[a]; ok {
			return false
		}
	}
	created, err1 := time.Parse(time.RFC3339, m.CreationTimestamp)
	mark, err2 := time.Parse(time.RFC3339, at)
	return err1 == nil && err2 == nil && !created.Before(mark)
}

// The stack's objects that its owners' garbage collection leaves, as RHOAI
// 3.7.0-ea.1 makes them (n8 spike, rendered/pvcs.txt and
// monitoring-ns-objects-after-gc.txt): the PVCs of the StatefulSets of the
// MonitoringStack's Prometheus, of Perses and of the usage-logs LokiStack,
// and the Secrets cert-manager issued for the collector (annotation
// cert-manager.io/certificate-name) plus the web CA odh-observability made.
// Only objects that match are recorded, and so deleted, whatever else
// appears in the namespace meanwhile.
// Group 1 of each is the StatefulSet whose volumeClaimTemplate makes the
// disk (<template>-<StatefulSet>-<ordinal>).
var (
	prometheusPVCName = regexp.MustCompile(`^prometheus-data-science-monitoringstack-db-(prometheus-data-science-monitoringstack)-\d+$`)
	persesPVCName     = regexp.MustCompile(`^storage-(data-science-perses)-\d+$`)
	lokiPVCName       = regexp.MustCompile(`^(?:storage|wal)-(data-science-usage-logs-lokistack-[a-z-]+)-\d+$`)
	stackPVCNames     = []*regexp.Regexp{prometheusPVCName, persesPVCName, lokiPVCName}
	// lateProvablePVCNames are the disks a later Set up can prove the
	// stack's (lateDiskProof): their StatefulSets are owned by Perses or the
	// LokiStack. Prometheus's StatefulSet is owned by a monitoring.rhobs
	// Prometheus, which this tool does not read, so those disks made after
	// the run that added the fields stay with Clean up's command.
	lateProvablePVCNames = []*regexp.Regexp{persesPVCName, lokiPVCName}
)

const (
	certificateNameAnnotation = "cert-manager.io/certificate-name"
	webCASecret               = "prometheus-web-tls-ca"
)

func stackPVC(m kube.ObjectMeta) bool {
	for _, re := range stackPVCNames {
		if re.MatchString(m.Name) {
			return true
		}
	}
	return false
}

// stackPVCMatch is the match of the stack's disk name among stackPVCNames
// (nil: none); group 1 is its StatefulSet.
func stackPVCMatch(name string) []string {
	for _, re := range stackPVCNames {
		if m := re.FindStringSubmatch(name); m != nil {
			return m
		}
	}
	return nil
}

// lateProvable: a later Set up can prove the disk named name the stack's.
func lateProvable(name string) bool {
	for _, re := range lateProvablePVCNames {
		if re.MatchString(name) {
			return true
		}
	}
	return false
}

// certificate is a cert-manager Certificate as read.
type certificate struct {
	Metadata kube.ObjectMeta `json:"metadata"`
	Spec     struct {
		SecretName string `json:"secretName"`
	} `json:"spec"`
}

// stackCertificates are the Certificates of ns that belong to the stack the
// Monitoring CR (monUID) made, by the Secret they name (spec.secretName):
// those with an owner chain (ownerReferences, each owner read and its UID
// checked) through OpenTelemetryCollectors, TargetAllocators or
// MonitoringStacks up to that Monitoring CR.
func stackCertificates(c *kube.Client, ns, monUID string) (map[string]certificate, error) {
	out := map[string]certificate{}
	if monUID == "" {
		return out, nil
	}
	var certs []certificate
	if err := c.ListInto(rhoai.NamespacedPath("cert-manager.io/v1", "certificates", ns, ""), &certs); err != nil {
		if kube.IsK8sNotFound(err) {
			return out, nil
		}
		return nil, fmt.Errorf("list the Certificates of %s: %w", ns, err)
	}
	for _, cert := range certs {
		if cert.Spec.SecretName != "" && ownedByMonitoring(c, ns, cert.Metadata, monUID, 3) {
			out[cert.Spec.SecretName] = cert
		}
	}
	return out, nil
}

// ownedByMonitoring follows m's ownerReferences up to depth hops.
func ownedByMonitoring(c *kube.Client, ns string, m kube.ObjectMeta, monUID string, depth int) bool {
	for _, r := range m.OwnerReferences {
		if r.Kind == "Monitoring" && r.UID == monUID {
			return true
		}
		if depth == 0 {
			continue
		}
		owner, found, err := readOwner(c, ns, r.Kind, r.Name)
		if err != nil || !found || owner.UID != r.UID {
			continue
		}
		if ownedByMonitoring(c, ns, owner, monUID, depth-1) {
			return true
		}
	}
	return false
}

// readOwner reads the metadata of an owner of a stack object.
func readOwner(c *kube.Client, ns, kind, name string) (kube.ObjectMeta, bool, error) {
	mc := c.MetadataOnlyObject()
	switch kind {
	case "OpenTelemetryCollector":
		return kube.ReadObjectMeta(mc, rhoai.NamespacedPath(otelAPI(c), "opentelemetrycollectors", ns, name))
	case "TargetAllocator":
		return kube.ReadObjectMeta(mc, rhoai.NamespacedPath("opentelemetry.io/v1alpha1", "targetallocators", ns, name))
	case "MonitoringStack":
		return kube.ReadObjectMeta(mc, rhoai.NamespacedPath(monitoringStackAPI(c), "monitoringstacks", ns, name))
	}
	return kube.ObjectMeta{}, false, nil
}

// recordLeft adds to the record what the stack made that its garbage
// collection leaves (leftover), by name and UID, so Clean up can delete
// exactly those. Without the record's list of what was there before, it
// records nothing.
//
// late is a Set up that did not add the fields (they were there): it
// records only while the record still describes the cluster (not restored,
// the fields as this tool set them), and a disk only when lateDiskProof
// proves it the stack's. It returns what it recorded and why it left each
// other disk, for the run's logs.
func recordLeft(c *kube.Client, ns string, late bool) ([]string, error) {
	for attempt := 0; attempt < 3; attempt++ {
		d, found, err := readDSCI(c)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, fmt.Errorf("the DSCInitialization is gone")
		}
		rec, ok, err := readRecord(d)
		if err != nil || !ok || rec.Before == nil || rec.Restored {
			return nil, err
		}
		if changed := changedSince(rec, d); late && len(changed) > 0 {
			return []string{fmt.Sprintf("No disk made after the last Set up ended is recorded: spec.monitoring.%s changed since this tool set it.", strings.Join(changed, " and spec.monitoring."))}, nil
		}
		pvcs, err := listPVCMeta(c, ns)
		if err != nil {
			return nil, err
		}
		secrets, err := listSecretMeta(c, ns)
		if err != nil {
			return nil, err
		}
		mon, err := readMonitoring(c)
		if err != nil {
			return nil, err
		}
		monUID := ""
		if mon != nil {
			monUID = mon.UID
		}
		certs, err := stackCertificates(c, ns, monUID)
		if err != nil {
			return nil, err
		}
		var notes []string
		left := Left{PVCs: map[string]string{}, Secrets: map[string]string{}, Certificates: map[string]string{}, Unproven: map[string]UnprovenDisk{}}
		if rec.Left != nil && !late {
			// A later Set up lists the disks it could not prove afresh.
			maps.Copy(left.Unproven, rec.Left.Unproven)
		}
		if rec.Left != nil {
			for k, uid := range rec.Left.PVCs {
				left.PVCs[k] = uid
			}
			for k, uid := range rec.Left.Secrets {
				left.Secrets[k] = uid
			}
			for k, uid := range rec.Left.Certificates {
				left.Certificates[k] = uid
			}
		}
		for _, p := range pvcs {
			if !leftover(p.Metadata, rec.Before.PVCs, rec.At) || !stackPVC(p.Metadata) {
				continue
			}
			if late {
				if rec.Left.pvcs()[p.Metadata.Name] == p.Metadata.UID {
					continue
				}
				what := fmt.Sprintf("PersistentVolumeClaim %s/%s", ns, p.Metadata.Name)
				if why := lateDiskProof(c, ns, p.Metadata, monUID, rec.At); why != "" {
					why = strings.TrimSuffix(why, ".")
					notes = append(notes, fmt.Sprintf("Not recorded, so Clean up keeps it: %s: %s.", what, why))
					left.Unproven[p.Metadata.Name] = UnprovenDisk{UID: p.Metadata.UID, Reason: kube.TruncateText(why, 300)}
					continue
				}
				notes = append(notes, fmt.Sprintf("Recorded for Clean up: %s, which the stack made after the last Set up ended.", what))
			}
			left.PVCs[p.Metadata.Name] = p.Metadata.UID
		}
		for _, s := range secrets {
			cert, ok := certs[s.Metadata.Name]
			if ok && leftover(s.Metadata, rec.Before.Secrets, rec.At) && s.Metadata.Annotations[certificateNameAnnotation] == cert.Metadata.Name {
				left.Secrets[s.Metadata.Name] = s.Metadata.UID
				left.Certificates[cert.Metadata.Name] = cert.Metadata.UID
			}
		}
		// By name and UID: a disk made again under a recorded name is
		// recorded again. A later Set up that proves nothing new writes
		// nothing, not even an empty list.
		var was Left
		if rec.Left != nil {
			was = *rec.Left
		}
		if (rec.Left != nil || late) && maps.Equal(left.PVCs, was.PVCs) && maps.Equal(left.Secrets, was.Secrets) && maps.Equal(left.Certificates, was.Certificates) && maps.Equal(left.Unproven, was.Unproven) {
			return notes, nil
		}
		rec.Left = &left
		_, err = patchDSCI(c, d, map[string]any{"metadata": map[string]any{"annotations": map[string]any{RecordAnnotation: recordJSON(rec)}}}, false)
		if err == nil || !kube.IsK8sConflict(err) {
			if err != nil {
				return nil, err
			}
			return notes, nil
		}
	}
	return nil, fmt.Errorf("the DSCInitialization kept changing")
}

// statefulSet is a StatefulSet as lateDiskProof reads it.
type statefulSet struct {
	Metadata kube.ObjectMeta `json:"metadata"`
	Spec     struct {
		Replicas *int64 `json:"replicas"`
		Selector struct {
			MatchLabels map[string]string `json:"matchLabels"`
		} `json:"selector"`
		VolumeClaimTemplates []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		} `json:"volumeClaimTemplates"`
	} `json:"spec"`
}

// lateDiskProof says why p, a disk of the stack's name made after the
// record's mark (at) that the record does not name, is not proven the
// stack's ("" when it is). The proof: p is not being deleted; the
// StatefulSet its name gives, read by name, has a volumeClaimTemplate that
// makes p (<template>-<StatefulSet>-<ordinal>, the ordinal below
// spec.replicas) and a selector whose labels p carries (the StatefulSet
// controller puts them on the disks it makes); it was made at or after the
// mark, and its owners lead to RHOAI's Monitoring CR (monUID: lateOwnerProof).
// Any read that fails, or an owner this tool does not follow, leaves p
// unproven (fail closed). Reads use the caller's client (Set up: the
// signed-in user's token).
func lateDiskProof(c *kube.Client, ns string, p kube.ObjectMeta, monUID, at string) string {
	if p.DeletionTimestamp != "" {
		return "it is being deleted"
	}
	if monUID == "" {
		return "RHOAI's Monitoring CR does not exist"
	}
	match := stackPVCMatch(p.Name)
	ordinal, err := strconv.ParseInt(p.Name[strings.LastIndex(p.Name, "-")+1:], 10, 64)
	if match == nil || err != nil {
		return "its name is not one of the stack's disks"
	}
	name := match[1]
	var sts statefulSet
	found, err := c.GetIntoOptional(rhoai.NamespacedPath("apps/v1", "statefulsets", ns, name), &sts)
	switch {
	case err != nil:
		return fmt.Sprintf("cannot read StatefulSet %s: %v", name, err)
	case !found:
		return fmt.Sprintf("StatefulSet %s does not exist", name)
	case sts.Metadata.Name != name || sts.Metadata.UID == "":
		return fmt.Sprintf("StatefulSet %s was read without its name or UID", name)
	}
	made := false
	for _, t := range sts.Spec.VolumeClaimTemplates {
		if t.Metadata.Name != "" && p.Name == fmt.Sprintf("%s-%s-%d", t.Metadata.Name, name, ordinal) {
			made = true
		}
	}
	switch {
	case !made:
		return fmt.Sprintf("no volumeClaimTemplate of StatefulSet %s makes a disk of this name", name)
	case sts.Spec.Replicas == nil:
		return fmt.Sprintf("StatefulSet %s has no spec.replicas", name)
	case ordinal >= *sts.Spec.Replicas:
		return fmt.Sprintf("its ordinal %d is not below StatefulSet %s's replicas (%d)", ordinal, name, *sts.Spec.Replicas)
	case len(sts.Spec.Selector.MatchLabels) == 0:
		return fmt.Sprintf("StatefulSet %s has no spec.selector.matchLabels", name)
	}
	for k, val := range sts.Spec.Selector.MatchLabels {
		if got, ok := p.Labels[k]; !ok || got != val {
			return fmt.Sprintf("its labels do not carry StatefulSet %s's selector (label %s)", name, k)
		}
	}
	if !madeSince(sts.Metadata, at) {
		return fmt.Sprintf("StatefulSet %s was made before this tool's change (%s), so the stack may have had it before", name, at)
	}
	return lateOwnerProof(c, ns, "StatefulSet "+name, sts.Metadata, monUID, at, 2)
}

// madeSince: m was made at or after at.
func madeSince(m kube.ObjectMeta, at string) bool {
	created, err1 := time.Parse(time.RFC3339, m.CreationTimestamp)
	mark, err2 := time.Parse(time.RFC3339, at)
	return err1 == nil && err2 == nil && !created.Before(mark)
}

// lateOwnerProof says why the owners of what (metadata m) do not prove it
// part of the stack of RHOAI's Monitoring CR monUID ("" when they do). It
// needs at least one owner, and every ownerReference must be that Monitoring
// CR, or the stack's Perses, LokiStack or MonitoringStack (readStackOwner):
// read, with the UID the reference names, made at or after at, and proven
// the same way in turn, up to depth hops.
func lateOwnerProof(c *kube.Client, ns, what string, m kube.ObjectMeta, monUID, at string, depth int) string {
	if len(m.OwnerReferences) == 0 {
		return what + " has no owner"
	}
	for _, r := range m.OwnerReferences {
		owner := r.Kind + " " + r.Name
		if r.Kind == "Monitoring" {
			if r.UID != monUID {
				return fmt.Sprintf("%s is owned by %s, which is not RHOAI's Monitoring CR", what, owner)
			}
			continue
		}
		if depth == 0 {
			return fmt.Sprintf("%s is owned by %s, too far from RHOAI's Monitoring CR", what, owner)
		}
		om, found, err := readStackOwner(c, ns, r.Kind, r.Name)
		switch {
		case errors.Is(err, errOwnerNotFollowed):
			return fmt.Sprintf("%s is owned by %s, which this tool does not follow to RHOAI's Monitoring CR", what, owner)
		case err != nil:
			return fmt.Sprintf("cannot read %s, the owner of %s: %v", owner, what, err)
		case !found:
			return fmt.Sprintf("%s, the owner of %s, does not exist", owner, what)
		case om.UID != r.UID:
			return fmt.Sprintf("%s is not the one %s names (UID %s, not %s)", owner, what, om.UID, r.UID)
		case !madeSince(om, at):
			return fmt.Sprintf("%s, the owner of %s, was made before this tool's change (%s), so the stack may have had it before", owner, what, at)
		}
		if why := lateOwnerProof(c, ns, owner, om, monUID, at, depth-1); why != "" {
			return why
		}
	}
	return ""
}

// errOwnerNotFollowed: lateOwnerProof does not read this owner.
var errOwnerNotFollowed = errors.New("owner not followed")

// readStackOwner reads the metadata of an owner of a stack StatefulSet:
// the stack's Perses, usage-logs LokiStack or MonitoringStack, by the names
// RHOAI's monitoring gives them; any other is errOwnerNotFollowed.
func readStackOwner(c *kube.Client, ns, kind, name string) (kube.ObjectMeta, bool, error) {
	mc := c.MetadataOnlyObject()
	switch {
	case kind == "Perses" && name == metricsPerses:
		return kube.ReadObjectMeta(mc, rhoai.NamespacedPath(persesAPI(c), "perses", ns, metricsPerses))
	case kind == "LokiStack" && name == usageLogsLokiStack:
		return kube.ReadObjectMeta(mc, rhoai.NamespacedPath(lokiAPI(c), "lokistacks", ns, usageLogsLokiStack))
	case kind == "MonitoringStack" && name == metricsMonitoringStack:
		return kube.ReadObjectMeta(mc, rhoai.NamespacedPath(monitoringStackAPI(c), "monitoringstacks", ns, metricsMonitoringStack))
	}
	return kube.ObjectMeta{}, false, errOwnerNotFollowed
}

// --- Clean up -----------------------------------------------------------------------

func teardown(m *serving.Run) (*types.OperationResponse, error) {
	c := m.Client
	m.Step(StepCheck, "running", "Checking what this tool's setup changed")
	d, found, err := readDSCI(c)
	if err != nil {
		return m.Fail(StepCheck, fmt.Sprintf("Cannot read the DSCInitialization; nothing was changed: %v.%s", err, kube.TemplateHint(err)), kube.ErrorCodeFromK8sErr(err), "check failed")
	}
	if !found {
		m.Step(StepCheck, "success", "No DSCInitialization: nothing of this tool's setup is left.")
		return m.Done("Nothing to clean up: this cluster has no DSCInitialization.")
	}
	rec, ok, err := readRecord(d)
	if err != nil {
		return m.Fail(StepCheck, err.Error()+". Nothing was changed.", "prerequisites", "record unreadable")
	}
	if !ok {
		m.Step(StepCheck, "success", "This tool's setup changed nothing on this cluster's monitoring.")
		return m.Done("Nothing to clean up: DSCInitialization " + d.Meta.Name + " has no record of this tool's setup (annotation " + RecordAnnotation + "), so its monitoring was not set up by this tool and stays as it is.")
	}
	ns := d.Namespace()
	if !rec.Restored {
		v := &view{d: d, rec: rec, recOK: true, ns: ns}
		if _, _, blocked := v.cleanupPlan(nil); blocked != "" {
			return m.Fail(StepCheck, blocked+" Nothing was changed.", "conflict", "changed since setup")
		}
		r := readArgo(c, d)
		if r != "" {
			return m.Fail(StepCheck, r+" Nothing was changed.", kube.ErrorCodeGitOpsManaged, "gitops")
		}
	}
	m.Step(StepCheck, "success", "Clean up removes only what this tool's setup added.")

	// 1. The DSCInitialization fields, as they were.
	if !rec.Restored {
		m.Step(StepSettings, "running", fmt.Sprintf("Removing the monitoring fields this tool added to DSCInitialization %s", d.Meta.Name))
		monitoring := map[string]any{}
		for name, f := range rec.Added {
			var prev any
			if len(f.Previous) > 0 && string(f.Previous) != "null" {
				prev = f.Previous
			}
			switch name {
			case fieldMetricsStorage:
				monitoring["metrics"] = map[string]any{"storage": prev}
			case fieldUsageLogs:
				monitoring["usageLogs"] = prev
			}
		}
		rec.Restored = true
		answer, err := patchDSCI(c, d, map[string]any{
			"metadata": map[string]any{"annotations": map[string]any{RecordAnnotation: recordJSON(rec)}},
			"spec":     map[string]any{"monitoring": monitoring},
		}, false)
		if err != nil {
			code := serving.MaaSWriteCode(err)
			msg := fmt.Sprintf("Failed to change DSCInitialization %s: %v. Nothing was changed.%s", d.Meta.Name, err, kube.TemplateHint(err))
			if !kube.WriteRefused(err) {
				// It may have been applied: the fields gone and the record
				// Restored, so RHOAI's operator deletes the stack.
				msg = fmt.Sprintf("Failed to change DSCInitialization %s: %v. Whether its monitoring fields were put back is not known. Clean up again checks and continues.%s", d.Meta.Name, err, kube.TemplateHint(err))
			}
			if kube.IsK8sConflict(err) {
				msg = fmt.Sprintf("DSCInitialization %s changed while Clean up read it; nothing was changed. Clean up again.", d.Meta.Name)
			}
			return m.Fail(StepSettings, msg, code, "dsci patch failed")
		}
		d = answer
		m.Logs = append(m.Logs, "OK: DSCInitialization "+d.Meta.Name+" spec.monitoring as before")
		m.Step(StepSettings, "success", fmt.Sprintf("DSCInitialization %s is as before this tool's setup; RHOAI's operator deletes the stack.", d.Meta.Name))
	} else {
		m.Step(StepSettings, "success", fmt.Sprintf("DSCInitialization %s is as before this tool's setup already.", d.Meta.Name))
	}

	// 2. RHOAI's operator deletes the stack (what it still runs, though it
	// reports it not configured, is named at the end).
	rhoaiLeft, r, err := waitGone(m, ns, rec)
	if r != nil || err != nil {
		return r, err
	}

	// 3. What the stack left; what a pod still uses stays recorded.
	notes, inUse, r, err := deleteLeft(m, ns, rec, len(rhoaiLeft) > 0)
	if r != nil || err != nil {
		return r, err
	}

	// 4. The usage-logs storage (also of a setup that stopped before the
	// fields: its intent record).
	if _, ok := rec.Added[fieldUsageLogs]; ok || rec.Storage {
		nm := rec.names()
		if !nm.Complete() {
			return m.Fail(StepStorage, missingNamesText(rec, ns), "not_managed", "record without names")
		}
		secret := kube.FirstNonEmpty(rec.Secret, storage.UsageLogsSecret)
		m.Step(StepStorage, "running", fmt.Sprintf("Deleting Secret %s/%s, SeaweedFS user %s and bucket %s", ns, secret, nm.User, nm.Bucket))
		path := rhoai.NamespacedPath("v1", "secrets", ns, storage.UsageLogsSecret)
		sm, found, err := kube.ReadObjectMeta(c, path)
		if err != nil {
			return m.Fail(StepStorage, fmt.Sprintf("Cannot read Secret %s/%s: %v. Clean up again to continue.", ns, secret, err), kube.ErrorCodeFromK8sErr(err), "secret read failed")
		}
		// What this step saw, each part as it found it.
		var seen []string
		switch {
		case found && !serving.ToolOwned(sm):
			notes = append(notes, fmt.Sprintf("Secret %s/%s was not created by this tool, so it was kept.", ns, secret))
			seen = append(seen, fmt.Sprintf("Secret %s was kept: this tool did not create it", secret))
		case found:
			if _, err := kube.DeleteWithUID(c, path, sm.UID); err != nil && !kube.IsK8sNotFound(err) {
				return m.Fail(StepStorage, fmt.Sprintf("Failed to delete Secret %s/%s: %v. Clean up again to continue.", ns, secret, err), kube.ErrorCodeFromK8sErr(err), "secret delete failed")
			}
			m.Logs = append(m.Logs, fmt.Sprintf("OK: Secret %s/%s deleted", ns, secret))
			seen = append(seen, fmt.Sprintf("Secret %s is deleted", secret))
		default:
			seen = append(seen, fmt.Sprintf("Secret %s was already gone", secret))
		}
		s3 := storage.ObserveS3(c)
		switch {
		case s3.ReadErr != nil:
			// The record stays: Clean up again checks the bucket and user.
			return m.Fail(StepStorage, fmt.Sprintf("%s. Cannot read this tool's S3 storage, so SeaweedFS user %s and bucket %s were not checked: %v. Clean up again to check them.", strings.Join(seen, "; "), nm.User, nm.Bucket, s3.ReadErr), kube.ErrorCodeFromK8sErr(s3.ReadErr), "s3 read failed")
		case s3.State.Deployed:
			logs, err := storage.DeleteUsageLogsStorage(c, nm)
			m.Logs = append(m.Logs, logs...)
			if err != nil {
				return m.Fail(StepStorage, fmt.Sprintf("%v. Clean up again to continue.", err), "s3_keys", "usage-logs storage delete failed")
			}
			seen = append(seen, fmt.Sprintf("SeaweedFS user %s and bucket %s no longer exist", nm.User, nm.Bucket))
		case !s3.NamespaceExists:
			gone := fmt.Sprintf("Namespace %s does not exist, so SeaweedFS user %s and bucket %s are gone with this tool's S3 storage", storage.S3Namespace, nm.User, nm.Bucket)
			seen, notes = append(seen, gone), append(notes, gone+".")
		case s3.State.Terminating:
			going := fmt.Sprintf("Namespace %s is being deleted, so SeaweedFS user %s and bucket %s go with this tool's S3 storage", storage.S3Namespace, nm.User, nm.Bucket)
			seen, notes = append(seen, going), append(notes, going+".")
		case s3.DataPVC:
			// SeaweedFS keeps the user and bucket on its data PVC, so a
			// Repair of the S3 storage brings them back: the record that
			// names them stays until they are deleted or the PVC is gone.
			return m.Fail(StepStorage, fmt.Sprintf("%s. SeaweedFS is not deployed in namespace %s (no Deployment %s), but its data PVC %s remains, and SeaweedFS user %s and bucket %s are kept on it: they come back when the S3 storage is repaired. Repair the S3 storage on the Environment page so Clean up can delete them, or remove the S3 storage (its PVC goes with it), then Clean up again.", strings.Join(seen, "; "), storage.S3Namespace, storage.S3Deployment, storage.S3DataPVC, nm.User, nm.Bucket), "not_ready", "s3 storage not deployed")
		default:
			gone := fmt.Sprintf("SeaweedFS is not deployed in namespace %s and its data PVC %s is gone, so SeaweedFS user %s and bucket %s are gone with it", storage.S3Namespace, storage.S3DataPVC, nm.User, nm.Bucket)
			seen, notes = append(seen, gone), append(notes, gone+".")
		}
		m.Step(StepStorage, "success", strings.Join(seen, "; ")+".")
	}

	// 5. MaaS's user IDs setting: the consent to record user IDs was given
	// with these usage logs (MaaS Set up's Record user IDs), so it goes with
	// them. A later usage-logs setup on this tab asks nothing about user IDs
	// and must not record them again.
	if _, ok := rec.Added[fieldUsageLogs]; ok || rec.Storage {
		logs, problem := restoreCaptureUser(c, "capture-user-off-observability")
		m.Logs = append(m.Logs, logs...)
		if problem != "" {
			return m.Fail(StepStorage, problem+" Clean up again to continue.", "partial_failure", "capture user restore failed")
		}
		if len(logs) > 0 {
			notes = append(notes, "MaaS no longer records user IDs: its setting is as before this tool turned it on.")
		}
	}

	// 6. The record goes last: until then Clean up can continue. It stays
	// while it names an object a pod still uses (Clean up again deletes it).
	if len(inUse) == 0 {
		if err := dropRecord(c); err != nil {
			notes = append(notes, "Could not remove this tool's annotation from the DSCInitialization: "+err.Error()+"; Clean up again removes it.")
		}
	}
	if len(rhoaiLeft) > 0 || len(inUse) > 0 {
		msg := partlyCleanedText(ns, rhoaiLeft, inUse)
		if len(notes) > 0 {
			msg += " " + strings.Join(notes, " ")
		}
		slog.Info("observability partly cleaned up", "user", kube.GetUser(c))
		return m.Fail(StepGC, msg, "partial_failure", "stack still running")
	}
	slog.Info("observability cleaned up", "user", kube.GetUser(c))
	msg := "Usage logs and the dashboards this tool set up are removed, with their data. The Cluster Observability Operator, OpenTelemetry, the Loki Operator and cert-manager stay: other features share them."
	if len(notes) > 0 {
		msg += " " + strings.Join(notes, " ")
	}
	return m.Done(msg)
}

// readArgo is the refusal when Argo CD manages the DSCInitialization ("" none).
func readArgo(c *kube.Client, d dsci) string {
	app, note := argoOf(c, d)
	if app == "" {
		return ""
	}
	return argo.GitOpsRefusal("The DSCInitialization", app, "removing the monitoring fields") + note
}

// waitGone waits until RHOAI's operator deleted what the removed fields
// deployed: the Monitoring CR no longer reports them available, no stack
// object is left, and no pod uses a disk the record names. It does not
// wait for the stack objects RHOAI still runs though nothing asks for them
// (leftByRHOAI), which it returns, nor for the disks the pods that are not being deleted use while
// it does: Clean up names them at the end.
func waitGone(m *serving.Run, ns string, rec Record) ([]stackObject, *types.OperationResponse, error) {
	c := m.Client
	var conds []string
	if _, ok := rec.Added[fieldMetricsStorage]; ok {
		conds = append(conds, "MonitoringStackAvailable")
	}
	if _, ok := rec.Added[fieldUsageLogs]; ok {
		conds = append(conds, "UsageLogsLokiStackAvailable")
	}
	m.Step(StepGC, "running", "Waiting for RHOAI's operator to delete the stack (usually seconds)")
	last := ""
	var left []stackObject
	done, err := kube.WaitForGone(c, gcTimeout, pollInterval, func(cc *kube.Client) (bool, error) {
		left = nil
		mon, err := readMonitoring(cc)
		if err != nil {
			return false, err
		}
		d, dOK, err := readDSCI(cc)
		if err != nil {
			return false, err
		}
		var waiting []string
		for _, t := range conds {
			if cond, ok := mon.condition(t); ok && (cond.Status == "True" || !mon.current(cond)) {
				waiting = append(waiting, t+" is still True")
			}
		}
		objects, err := stackObjectsLeft(cc, ns, rec)
		if err != nil {
			return false, err
		}
		for _, o := range objects {
			if leftByRHOAI(o, d, dOK, mon) {
				left = append(left, o)
			} else {
				waiting = append(waiting, o.what())
			}
		}
		pods, err := podMountsOf(cc, ns, rec.Left.pvcs(), nil)
		if err != nil {
			return false, err
		}
		var users []string
		for _, p := range pods {
			if len(p.PVCs) > 0 && (len(left) == 0 || p.Terminating) {
				users = append(users, p.Name)
			}
		}
		if len(users) > 0 {
			waiting = append(waiting, "pods still use the disks: "+strings.Join(users, ", "))
		}
		if msg := strings.Join(waiting, "; "); msg != last && msg != "" {
			last = msg
			m.Step(StepGC, "running", "Waiting: "+msg)
		}
		return len(waiting) == 0, nil
	})
	switch {
	case err != nil:
		r, err := m.Fail(StepGC, fmt.Sprintf("Stopped waiting for the stack to go: %v. The DSCInitialization is as before; Clean up again to finish.", err), kube.FirstNonEmpty(kube.ErrorCodeFromK8sErr(err), "cancelled"), "gc wait failed")
		return nil, r, err
	case !done:
		r, err := m.Fail(StepGC, fmt.Sprintf("The stack is not gone after %s (%s). The DSCInitialization is as before; Clean up again to finish.", serving.ClockText(gcTimeout), last), "not_ready", "gc wait timed out")
		return nil, r, err
	}
	if len(left) > 0 {
		var whats []string
		for _, o := range left {
			whats = append(whats, o.what())
		}
		m.Step(StepGC, "success", fmt.Sprintf("RHOAI's operator deleted the stack, except what it reports not configured and still runs: %s.", kube.JoinTitles(whats)))
		return left, nil, nil
	}
	m.Step(StepGC, "success", "RHOAI's operator deleted the stack.")
	return nil, nil, nil
}

// stackObject is an object of the stack the removed fields deployed, as
// read: field is the DSCInitialization field that deploys it, cond the
// Monitoring CR condition that reports it.
type stackObject struct {
	Kind, Name  string
	field, cond string
	meta        kube.ObjectMeta
}

func (o stackObject) what() string { return o.Kind + " " + o.Name }

// leftByRHOAI: RHOAI's operator still runs o though nothing asks for it
// (RHOAI 3.7.0-ea.1 kept Perses and both OpenTelemetryCollectors for 18 to
// 34 minutes after the fields went, live on 2026-12-02, longer than Clean
// up's wait): the DSCInitialization (d, read: dOK) no longer sets the field
// that deploys o; the Monitoring CR reports o's condition False, for its
// latest spec, with a reason that says not configured (it ends in
// NotConfigured: MetricsNotConfigured, MetricsAndTracesNotConfigured,
// UsageLogsNotConfigured ...); and o is not being deleted. Anything else is
// waited for, and so is the usage-logs LokiStack on this tool's Secret
// whatever RHOAI reports: Clean up deletes that Secret and the bucket only
// once nothing stores usage logs with them. Clean up deletes none of
// RHOAI's objects either way.
func leftByRHOAI(o stackObject, d dsci, dOK bool, mon *monitoringCR) bool {
	if o.Kind == "LokiStack" || o.meta.DeletionTimestamp != "" || !dOK || d.field(o.field) != nil {
		return false
	}
	cond, ok := mon.condition(o.cond)
	return ok && mon.current(cond) && cond.Status == "False" && strings.HasSuffix(cond.Reason, "NotConfigured")
}

// partlyCleanedText is Clean up's outcome when RHOAI still runs stack
// objects or a pod still uses a recorded object (inUse, as said): what is
// left, that RHOAI removes its objects later, and the commands that remove
// them now.
func partlyCleanedText(ns string, left []stackObject, inUse []string) string {
	var items, cmds []string
	for _, k := range []struct{ kind, plural, resource string }{
		{"Perses", "Perses", "perses.perses.dev"},
		{"OpenTelemetryCollector", "OpenTelemetryCollectors", "opentelemetrycollectors.opentelemetry.io"},
		{"LokiStack", "LokiStacks", "lokistacks.loki.grafana.com"},
		{"MonitoringStack", "MonitoringStacks", "monitoringstacks.monitoring.rhobs"},
	} {
		var names []string
		for _, o := range left {
			if o.Kind == k.kind {
				names = append(names, o.Name)
			}
		}
		if len(names) == 0 {
			continue
		}
		sort.Strings(names)
		items = append(items, kube.Verb(len(names), k.kind, k.plural)+" "+kube.JoinTitles(names))
		cmds = append(cmds, fmt.Sprintf("oc delete %s -n %s %s", k.resource, kube.ShellQuote(ns), strings.Join(names, " ")))
	}
	items = append(items, inUse...)
	list := items[0]
	if len(items) > 1 {
		list = strings.Join(items[:len(items)-1], ", ") + ", and " + items[len(items)-1]
	}
	n := len(inUse)
	them := kube.Verb(n, "it", "them")
	disks := true
	for _, u := range inUse {
		disks = disks && strings.HasPrefix(u, "disk ")
	}
	if disks {
		them = kube.Verb(n, "the disk", "the disks")
	}
	if len(left) == 0 {
		return fmt.Sprintf("Clean up removed what this tool's setup added, except %s. Clean up again deletes %s once no pod uses %s.", list, them, kube.Verb(n, "it", "them"))
	}
	out := fmt.Sprintf("Clean up removed what this tool's setup added, except what RHOAI still runs: %s. RHOAI reports these not configured and removes them later (on RHOAI 3.7 this took about 20 to 30 minutes).", list)
	if n > 0 {
		return out + fmt.Sprintf(" Clean up again after that deletes the rest; to finish now, remove them: %s; then Clean up again.", strings.Join(cmds, "; "))
	}
	return out + fmt.Sprintf(" Nothing of this tool's setup is left to delete; to remove them now: %s.", strings.Join(cmds, "; "))
}

// The stack objects each field deploys, by the names RHOAI's monitoring
// gives them (odh-observability rhoai-3.7-ea.1 internal/controller/resources,
// and the n8 spike's rendered stack), read one by one, metadata only where
// the spec is not needed.
const (
	usageLogsLokiStack     = "data-science-usage-logs-lokistack"
	usageLogsCollector     = "data-science-usage-logs"
	metricsCollector       = "data-science-collector"
	metricsMonitoringStack = "data-science-monitoringstack"
	metricsPerses          = "data-science-perses"
)

// missingNamesText is Clean up's (and Set up's) refusal of a record that
// says this tool made the usage-logs storage but names no bucket or user
// (written by a build before the names were recorded): nothing proves which
// bucket and user are this tool's, so it deletes nothing, and says every
// step a cluster-admin takes instead, in order.
func missingNamesText(rec Record, ns string) string {
	secret := kube.FirstNonEmpty(rec.Secret, storage.UsageLogsSecret)
	var steps []string
	if !rec.Restored && len(rec.Added) > 0 {
		monitoring := map[string]any{}
		for name, f := range rec.Added {
			var prev any
			if len(f.Previous) > 0 && string(f.Previous) != "null" {
				prev = f.Previous
			}
			switch name {
			case fieldMetricsStorage:
				monitoring["metrics"] = map[string]any{"storage": prev}
			case fieldUsageLogs:
				monitoring["usageLogs"] = prev
			}
		}
		patch, _ := json.Marshal(map[string]any{"spec": map[string]any{"monitoring": monitoring}})
		steps = append(steps, fmt.Sprintf("remove the monitoring fields this tool added: oc patch dscinitialization --all --type=merge -p %s", kube.ShellQuote(string(patch))),
			"wait until RHOAI's operator deleted the stack: oc get lokistack,opentelemetrycollector,perses,monitoringstack -n "+kube.ShellQuote(ns)+" shows none of data-science-usage-logs-lokistack, data-science-usage-logs, data-science-collector, data-science-perses, data-science-monitoringstack")
	}
	if pvcs := sortedKeys(rec.Left.pvcs()); len(pvcs) > 0 {
		steps = append(steps, fmt.Sprintf("delete the disks the stack left: oc delete pvc -n %s %s", kube.ShellQuote(ns), strings.Join(pvcs, " ")))
	} else {
		steps = append(steps, fmt.Sprintf("delete the disks the stack left, once nothing uses them: oc get pvc -n %s, then oc delete pvc -n %s each of prometheus-data-science-monitoringstack-db-*, storage-data-science-perses-*, storage- and wal-data-science-usage-logs-lokistack-*", kube.ShellQuote(ns), kube.ShellQuote(ns)))
	}
	if secrets := sortedKeys(rec.Left.secrets()); len(secrets) > 0 {
		steps = append(steps, fmt.Sprintf("delete the certificate Secrets the stack left: oc delete secret -n %s %s", kube.ShellQuote(ns), strings.Join(secrets, " ")))
	} else {
		steps = append(steps, fmt.Sprintf("delete the certificate Secrets the stack left: oc get secret -n %s -o name, then oc delete those whose annotation cert-manager.io/certificate-name names a Certificate of the stack (data-science-collector-*), and prometheus-web-tls-ca", kube.ShellQuote(ns)))
	}
	steps = append(steps,
		fmt.Sprintf("read the bucket and key from this tool's Secret (oc extract secret/%s -n %s --keys=bucketnames,access_key_id --to=-), then delete it: oc delete secret -n %s %s", secret, kube.ShellQuote(ns), kube.ShellQuote(ns), secret),
		"in the SeaweedFS admin UI (S3 storage tab), delete that bucket with its objects, and the user that owns that access key (rnu-usage-logs)",
		fmt.Sprintf("remove this tool's record: oc annotate dscinitialization --all %s-", RecordAnnotation))
	out := fmt.Sprintf("This tool's record on the DSCInitialization (annotation %s) says it made usage-logs storage but names no bucket or user, so this tool deletes nothing. A cluster-admin does it by hand, in this order:", RecordAnnotation)
	for i, st := range steps {
		out += fmt.Sprintf(" (%d) %s;", i+1, st)
	}
	return strings.TrimSuffix(out, ";") + "."
}

// stackObjectsLeft lists the stack objects the removed fields deployed that
// are still there: the usage-logs LokiStack on this tool's Secret and the
// usage-logs collector (usageLogs); the metrics collector, MonitoringStack
// and Perses (metrics.storage).
func stackObjectsLeft(c *kube.Client, ns string, rec Record) ([]stackObject, error) {
	_, metrics := rec.Added[fieldMetricsStorage]
	_, logs := rec.Added[fieldUsageLogs]
	var out []stackObject
	there := func(o stackObject, meta kube.ObjectMeta, found bool, err error) error {
		switch {
		case err != nil && !kube.IsK8sNotFound(err):
			return fmt.Errorf("read %s: %w", o.what(), err)
		case found:
			o.meta = meta
			out = append(out, o)
		}
		return nil
	}
	if logs {
		var stack struct {
			Metadata kube.ObjectMeta `json:"metadata"`
			Spec     struct {
				Storage struct {
					Secret struct {
						Name string `json:"name"`
					} `json:"secret"`
				} `json:"storage"`
			} `json:"spec"`
		}
		found, err := c.GetIntoOptional(rhoai.NamespacedPath(lokiAPI(c), "lokistacks", ns, usageLogsLokiStack), &stack)
		if err != nil && !kube.IsK8sNotFound(err) {
			return nil, fmt.Errorf("read LokiStack %s: %w", usageLogsLokiStack, err)
		}
		if found && stack.Spec.Storage.Secret.Name == storage.UsageLogsSecret {
			out = append(out, stackObject{Kind: "LokiStack", Name: usageLogsLokiStack, field: fieldUsageLogs, cond: "UsageLogsLokiStackAvailable", meta: stack.Metadata})
		}
		meta, found, err := objectThere(c, rhoai.NamespacedPath(otelAPI(c), "opentelemetrycollectors", ns, usageLogsCollector))
		if err := there(stackObject{Kind: "OpenTelemetryCollector", Name: usageLogsCollector, field: fieldUsageLogs, cond: "UsageLogsCollectorAvailable"}, meta, found, err); err != nil {
			return nil, err
		}
	}
	if metrics {
		meta, found, err := objectThere(c, rhoai.NamespacedPath(otelAPI(c), "opentelemetrycollectors", ns, metricsCollector))
		if err := there(stackObject{Kind: "OpenTelemetryCollector", Name: metricsCollector, field: fieldMetricsStorage, cond: "OpenTelemetryCollectorAvailable"}, meta, found, err); err != nil {
			return nil, err
		}
		meta, found, err = objectThere(c, rhoai.NamespacedPath(monitoringStackAPI(c), "monitoringstacks", ns, metricsMonitoringStack))
		if err := there(stackObject{Kind: "MonitoringStack", Name: metricsMonitoringStack, field: fieldMetricsStorage, cond: "MonitoringStackAvailable"}, meta, found, err); err != nil {
			return nil, err
		}
		meta, found, err = objectThere(c, rhoai.NamespacedPath(persesAPI(c), "perses", ns, metricsPerses))
		if err := there(stackObject{Kind: "Perses", Name: metricsPerses, field: fieldMetricsStorage, cond: "PersesAvailable"}, meta, found, err); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// objectThere reads the metadata at path: whether the object exists.
func objectThere(c *kube.Client, path string) (kube.ObjectMeta, bool, error) {
	return kube.ReadObjectMeta(c.MetadataOnlyObject(), path)
}

// podMount is a pod of the monitoring namespace with the recorded objects
// it mounts.
type podMount struct {
	Name        string
	Terminating bool
	PVCs        []string
	Secrets     []string
}

// podMountsOf lists the pods of ns that mount one of pvcs or secrets (by
// name): a PersistentVolumeClaim volume, a Secret volume or a projected
// Secret.
func podMountsOf(c *kube.Client, ns string, pvcs, secrets map[string]string) ([]podMount, error) {
	if len(pvcs) == 0 && len(secrets) == 0 {
		return nil, nil
	}
	var pods []struct {
		Metadata kube.ObjectMeta `json:"metadata"`
		Spec     struct {
			Volumes []struct {
				PersistentVolumeClaim *struct {
					ClaimName string `json:"claimName"`
				} `json:"persistentVolumeClaim"`
				Secret *struct {
					SecretName string `json:"secretName"`
				} `json:"secret"`
				Projected *struct {
					Sources []struct {
						Secret *struct {
							Name string `json:"name"`
						} `json:"secret"`
					} `json:"sources"`
				} `json:"projected"`
			} `json:"volumes"`
		} `json:"spec"`
	}
	if err := c.ListInto(rhoai.NamespacedPath("v1", "pods", ns, ""), &pods); err != nil {
		return nil, fmt.Errorf("list the pods of %s: %w", ns, err)
	}
	var out []podMount
	for _, p := range pods {
		pm := podMount{Name: p.Metadata.Name, Terminating: p.Metadata.DeletionTimestamp != ""}
		addSecret := func(name string) {
			if _, ok := secrets[name]; ok && !slices.Contains(pm.Secrets, name) {
				pm.Secrets = append(pm.Secrets, name)
			}
		}
		for _, vol := range p.Spec.Volumes {
			if vol.PersistentVolumeClaim != nil {
				if _, ok := pvcs[vol.PersistentVolumeClaim.ClaimName]; ok && !slices.Contains(pm.PVCs, vol.PersistentVolumeClaim.ClaimName) {
					pm.PVCs = append(pm.PVCs, vol.PersistentVolumeClaim.ClaimName)
				}
			}
			if vol.Secret != nil {
				addSecret(vol.Secret.SecretName)
			}
			if vol.Projected != nil {
				for _, src := range vol.Projected.Sources {
					if src.Secret != nil {
						addSecret(src.Secret.Name)
					}
				}
			}
		}
		if len(pm.PVCs) > 0 || len(pm.Secrets) > 0 {
			out = append(out, pm)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// deleteLeft deletes what the record names that the stack left: each only
// with its recorded UID, made after the record's time and without an owner
// now. Without a record of them nothing is deleted: the disks made after
// this tool's change are listed with the commands that delete them. One a
// pod still uses is not deleted and stays in the record; inUse says which
// (Clean up again deletes it once no pod uses it). While RHOAI leaves stack
// objects running (rhoaiLeft), so is a certificate's Secret whose recorded
// Certificate is still there: cert-manager would issue it again, as a
// Secret no record names.
func deleteLeft(m *serving.Run, ns string, rec Record, rhoaiLeft bool) (notes, inUse []string, r *types.OperationResponse, err error) {
	c := m.Client
	m.Step(StepLeft, "running", "Deleting the disks and certificates the stack left")
	pvcs, err := listPVCMeta(c, ns)
	if err != nil {
		r, err := m.Fail(StepLeft, fmt.Sprintf("Cannot list the PersistentVolumeClaims of %s: %v. Clean up again to continue.", ns, err), kube.ErrorCodeFromK8sErr(err), "list failed")
		return nil, nil, r, err
	}
	secrets, err := listSecretMeta(c, ns)
	if err != nil {
		r, err := m.Fail(StepLeft, fmt.Sprintf("Cannot list the Secrets of %s: %v. Clean up again to continue.", ns, err), kube.ErrorCodeFromK8sErr(err), "list failed")
		return nil, nil, r, err
	}
	// The stack's disks made after this tool's change that it did not
	// record are listed, never deleted.
	var unrecorded []string
	for _, p := range pvcs {
		if _, ok := rec.Left.pvcs()[p.Metadata.Name]; !ok && rec.Before != nil && leftover(p.Metadata, rec.Before.PVCs, rec.At) && stackPVC(p.Metadata) {
			unrecorded = append(unrecorded, p.Metadata.Name)
		}
	}
	// Certificate Secrets and the web CA the stack made after this tool's
	// change that it could not tie to the stack (no Certificate with an
	// owner chain to the Monitoring CR): listed with the command, kept.
	var unrecordedSecrets []string
	for _, o := range secrets {
		_, recorded := rec.Left.secrets()[o.Metadata.Name]
		_, issued := o.Metadata.Annotations[certificateNameAnnotation]
		if !recorded && (issued || o.Metadata.Name == webCASecret) && rec.Before != nil && leftover(o.Metadata, rec.Before.Secrets, rec.At) {
			unrecordedSecrets = append(unrecordedSecrets, o.Metadata.Name)
		}
	}
	if len(unrecordedSecrets) > 0 {
		sort.Strings(unrecordedSecrets)
		notes = append(notes, fmt.Sprintf("These Secrets were made with the stack after this tool's change, but nothing ties them to it (no Certificate whose owners lead to RHOAI's Monitoring CR, or no owner at all), so they were kept; a cluster-admin deletes them once nothing needs them: oc delete secret -n %s %s", kube.ShellQuote(ns), strings.Join(unrecordedSecrets, " ")))
	}
	if len(unrecorded) > 0 {
		notes = append(notes, fmt.Sprintf("These disks of the stack were made after this tool's change but not recorded by it, so they were kept (they hold metrics and usage logs; a cluster-admin deletes them when nothing needs them): oc delete pvc -n %s %s", kube.ShellQuote(ns), strings.Join(unrecorded, " ")))
	}
	if rec.Left == nil {
		m.Step(StepLeft, "success", "Nothing recorded to delete.")
		return notes, nil, nil, nil
	}
	pods, err := podMountsOf(c, ns, rec.Left.PVCs, rec.Left.Secrets)
	if err != nil {
		r, err := m.Fail(StepLeft, fmt.Sprintf("Cannot check which pods use the recorded disks and Secrets: %v. Nothing of them was deleted; Clean up again to continue.", err), kube.ErrorCodeFromK8sErr(err), "list failed")
		return nil, nil, r, err
	}
	var liveCerts []certificate
	if rhoaiLeft && len(rec.Left.Certificates) > 0 {
		if err := c.ListInto(rhoai.NamespacedPath("cert-manager.io/v1", "certificates", ns, ""), &liveCerts); err != nil && !kube.IsK8sNotFound(err) {
			r, err := m.Fail(StepLeft, fmt.Sprintf("Cannot list the Certificates of %s: %v. Nothing of what the stack left was deleted; Clean up again to continue.", ns, err), kube.ErrorCodeFromK8sErr(err), "list failed")
			return nil, nil, r, err
		}
	}
	deleted := 0
	for _, pvc := range []bool{true, false} {
		title, recorded, live := "Secret", rec.Left.Secrets, secrets
		if pvc {
			title, recorded, live = "PersistentVolumeClaim", rec.Left.PVCs, pvcs
		}
		for _, name := range sortedKeys(recorded) {
			i := slices.IndexFunc(live, func(o meta) bool { return o.Metadata.Name == name })
			if i < 0 {
				continue
			}
			o := live[i].Metadata
			_, stack := rec.Left.Certificates[o.Annotations[certificateNameAnnotation]]
			if pvc {
				stack = stackPVC(o)
			}
			if o.UID != recorded[name] || len(o.OwnerReferences) > 0 || !leftover(o, nil, rec.At) || !stack {
				notes = append(notes, fmt.Sprintf("%s %s/%s was made again or changed owner since this tool's setup, so it was kept.", title, ns, name))
				continue
			}
			if users := podsUsing(pods, name, pvc); len(users) > 0 {
				what := "Secret " + name
				if pvc {
					what = "disk " + name
				}
				inUse = append(inUse, fmt.Sprintf("%s, which %s %s still %s", what, kube.Verb(len(users), "pod", "pods"), kube.JoinTitles(users), kube.Verb(len(users), "uses", "use")))
				m.Logs = append(m.Logs, fmt.Sprintf("Kept: %s %s/%s, which a pod still uses (%s); Clean up again deletes it", title, ns, name, strings.Join(users, ", ")))
				continue
			}
			if certName := o.Annotations[certificateNameAnnotation]; !pvc && slices.ContainsFunc(liveCerts, func(lc certificate) bool {
				return lc.Metadata.Name == certName && lc.Metadata.UID == rec.Left.Certificates[certName] && lc.Metadata.DeletionTimestamp == ""
			}) {
				inUse = append(inUse, fmt.Sprintf("Secret %s, which cert-manager issues again while Certificate %s exists", name, certName))
				m.Logs = append(m.Logs, fmt.Sprintf("Kept: Secret %s/%s, which cert-manager issues again while Certificate %s exists; Clean up again deletes it", ns, name, certName))
				continue
			}
			path := rhoai.NamespacedPath("v1", "secrets", ns, name)
			if pvc {
				path = rhoai.NamespacedPath("v1", "persistentvolumeclaims", ns, name)
			}
			if _, err := kube.DeleteWithUID(c, path, o.UID); err != nil && !kube.IsK8sNotFound(err) {
				r, err := m.Fail(StepLeft, fmt.Sprintf("Failed to delete %s %s/%s: %v. Clean up again to continue.", title, ns, name, err), kube.ErrorCodeFromK8sErr(err), "delete failed")
				return nil, nil, r, err
			}
			deleted++
			m.Logs = append(m.Logs, fmt.Sprintf("OK: %s %s/%s deleted", title, ns, name))
		}
	}
	msg := fmt.Sprintf("Deleted %d %s the stack left.", deleted, kube.Verb(deleted, "object", "objects"))
	if len(inUse) > 0 {
		msg += fmt.Sprintf(" Kept %d still in use: %s.", len(inUse), strings.Join(inUse, "; "))
	}
	m.Step(StepLeft, "success", msg)
	return notes, inUse, nil, nil
}

// podsUsing are the pods of pods that mount the recorded PVC (pvc) or
// Secret name.
func podsUsing(pods []podMount, name string, pvc bool) []string {
	var out []string
	for _, p := range pods {
		if (pvc && slices.Contains(p.PVCs, name)) || (!pvc && slices.Contains(p.Secrets, name)) {
			out = append(out, p.Name)
		}
	}
	return out
}

// dropRecord removes this tool's annotation from the DSCInitialization.
func dropRecord(c *kube.Client) error {
	for attempt := 0; attempt < 3; attempt++ {
		d, found, err := readDSCI(c)
		if err != nil || !found {
			return err
		}
		if _, ok := d.Meta.Annotations[RecordAnnotation]; !ok {
			return nil
		}
		_, err = patchDSCI(c, d, map[string]any{"metadata": map[string]any{"annotations": map[string]any{RecordAnnotation: nil}}}, false)
		if err == nil || !kube.IsK8sConflict(err) {
			return err
		}
	}
	return fmt.Errorf("the DSCInitialization kept changing")
}
