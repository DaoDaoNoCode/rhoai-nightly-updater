package diagnostics

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/components"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/report"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
)

// The "Aggregated APIs" check: APIServices (apiregistration.k8s.io/v1)
// whose backing Service the API server reports unavailable. It is a check
// of its own, not part of "Webhook Services": an APIService is not an
// admission webhook, a down one does not reject requests but leaves API
// discovery incomplete, and the check reads no Service, only what the API
// server already decided.
//
// It lists the APIServices once and reads their Available condition, which
// kube-aggregator's availability controller sets for every APIService
// with spec.service (kubernetes release-1.33 b6c43fca,
// staging/src/k8s.io/kube-aggregator/pkg/controllers/status/remote/remote_available_controller.go;
// the same reasons on master):
//   - :162 an APIService without spec.service is served by the API server
//     itself and left to the local controller: not checked here;
//   - False: ServiceNotFound (:207), ServicePortError (:235),
//     EndpointsNotFound (:245), MissingEndpoints (:273, no address with
//     the port), FailedDiscoveryCheck (:351, the discovery call through
//     the Service failed);
//   - Unknown: ServiceAccessError (:214) and EndpointsAccessError (:252),
//     the aggregator could not read the Service or its endpoints.
//
// A reason it does not know is still reported, with fixed text. The raw
// reason and message are never shown: the message can carry addresses
// (FailedDiscoveryCheck quotes the URL it called).
//
// Why it matters: while a group's discovery fails, the namespace
// controller cannot finish deleting any namespace (kubernetes release-1.33
// pkg/controller/namespace/deletion/namespaced_resources_deleter.go:512-517,
// deleteAllContent keeps the discovery error, so the namespace stays
// Terminating with NamespaceDeletionDiscoveryFailure), and oc api-resources
// and other discovery clients report errors for that group.
//
// Owners: OLM labels the APIServices of a CSV with olm.owner
// (operator-lifecycle-manager 3c70ed26 pkg/controller/install/apiservice.go:72,
// ownerutil.AddOwnerLabels); that CSV is read as for "Webhook Services".
// Otherwise the app.kubernetes.io labels, the Helm release annotations
// and the owner references are shown when present. Removing a stale
// APIService is suggested only when its Service is gone and the CSV that
// made it is absent, never for one OpenShift manages. It only reads; it
// never deletes or changes anything.

const APIServicesCheckName = "Aggregated APIs"

// apiServiceObject is the part of an APIService the check decodes. The
// caBundle, insecureSkipTLSVerify, priorities and the condition's message
// are not decoded.
type apiServiceObject struct {
	Metadata kube.ObjectMeta `json:"metadata"`
	Spec     struct {
		Group   string `json:"group"`
		Version string `json:"version"`
		Service *struct {
			Namespace string `json:"namespace"`
			Name      string `json:"name"`
		} `json:"service"`
	} `json:"spec"`
	Status struct {
		Conditions []struct {
			Type               string `json:"type"`
			Status             string `json:"status"`
			Reason             string `json:"reason"`
			LastTransitionTime string `json:"lastTransitionTime"`
		} `json:"conditions"`
	} `json:"status"`
}

// unavailableAPI is one APIService whose Available condition is not True.
type unavailableAPI struct {
	name, group, version string
	service              string // namespace/name
	serviceNS            string
	status               string // False, Unknown, or "" when the condition is absent
	reason               string
	since                string
	labels               map[string]string
	annotations          map[string]string
	owners               []string
}

// apiServiceReasonText words the aggregator's reasons for Available=False.
// A reason not listed gets the generic text.
var apiServiceReasonText = map[string]string{
	"ServiceNotFound":      "its Service %s no longer exists",
	"ServicePortError":     "its Service %s does not listen on the port the APIService names",
	"EndpointsNotFound":    "its Service %s has no ready endpoints (no pod serves it)",
	"MissingEndpoints":     "its Service %s has no ready endpoints (no pod serves it)",
	"FailedDiscoveryCheck": "the API server cannot reach it through its Service %s",
}

func (a unavailableAPI) what() string {
	if a.status == "False" {
		if t, ok := apiServiceReasonText[a.reason]; ok {
			return fmt.Sprintf(t, a.service)
		}
		return "the API server reports it unavailable through its Service " + a.service
	}
	if a.status == "Unknown" {
		return "the API server could not tell whether it is available through its Service " + a.service
	}
	return "the API server has not reported whether it is available through its Service " + a.service
}

// sinceText is when the condition last changed status, and how long ago.
func (a unavailableAPI) sinceText(now time.Time) string {
	t, err := time.Parse(time.RFC3339, a.since)
	if err != nil {
		return ""
	}
	return fmt.Sprintf(", since %s (%s ago)", t.UTC().Format(time.RFC3339), components.FormatDuration(now.Sub(t)))
}

// platformManaged: OpenShift serves the group (*.openshift.io), or the
// Service lives in a platform namespace (openshift-*, kube-*), except
// openshift-operators, where OLM installs operators for all namespaces.
// Their removal is never suggested.
func (a unavailableAPI) platformManaged() bool {
	if strings.HasSuffix(a.group, ".openshift.io") || a.group == "openshift.io" {
		return true
	}
	for _, ns := range []string{a.serviceNS, a.labels["olm.owner.namespace"]} {
		if ns != "openshift-operators" && (strings.HasPrefix(ns, "openshift-") || strings.HasPrefix(ns, "kube-")) {
			return true
		}
	}
	return false
}

// ownerHints are the labels, annotations and owner references that say
// who made an APIService without olm.owner.
func (a unavailableAPI) ownerHints() []string {
	var out []string
	for _, k := range []string{"app.kubernetes.io/managed-by", "app.kubernetes.io/part-of", "app.kubernetes.io/name"} {
		if v := a.labels[k]; v != "" {
			out = append(out, fmt.Sprintf("label %s=%s", k, v))
		}
	}
	if rel := a.annotations["meta.helm.sh/release-name"]; rel != "" {
		out = append(out, "Helm release "+kube.NonEmpty(a.annotations["meta.helm.sh/release-namespace"], "?")+"/"+rel)
	}
	for _, o := range a.owners {
		out = append(out, "owned by "+o)
	}
	return out
}

// apiServicesListFailure is the check's detail when the list fails: the
// check cannot evaluate, which is not a pass. No API error text is shown.
func apiServicesListFailure(err error) string {
	var ke *kube.K8sError
	switch {
	case kube.IsK8sError(err, 403):
		return "Cannot evaluate: the updater's ServiceAccount may not list APIServices. Its ClusterRole lacks that rule, which the deployment template has since 5.0.0: " +
			"redeploy the updater from the current template (make upgrade, or on a GitOps install the chart's new release), then run Diagnostics again"
	case errors.As(err, &ke):
		return fmt.Sprintf("Cannot evaluate: listing the APIServices failed (HTTP %d)", ke.Status)
	case kube.IsDecodeError(err):
		return "Cannot evaluate: the API server's list of APIServices could not be read"
	}
	return "Cannot evaluate: the API server did not answer the list of APIServices"
}

func CheckAPIServices(c *kube.Client) CheckOutput {
	out := CheckOutput{Check: report.CheckResult{Name: APIServicesCheckName, Status: "pass"}}
	var items []apiServiceObject
	if err := c.ListInto(rhoai.ClusterPath("apiregistration.k8s.io/v1", "apiservices", ""), &items); err != nil {
		out.Check.Status, out.Check.Detail = "warn", apiServicesListFailure(err)
		return out
	}
	if len(items) == 0 {
		// Every API server registers its built-in groups as APIServices:
		// an empty answer is not "nothing is down".
		out.Check.Status, out.Check.Detail = "warn", "Cannot evaluate: the API server listed no APIService, not even its built-in ones"
		return out
	}

	var local, remote int
	var down, unknown []unavailableAPI
	for _, it := range items {
		svc := it.Spec.Service
		if svc == nil || svc.Name == "" || svc.Namespace == "" {
			local++
			continue
		}
		remote++
		a := unavailableAPI{
			name: it.Metadata.Name, group: it.Spec.Group, version: it.Spec.Version,
			service: svc.Namespace + "/" + svc.Name, serviceNS: svc.Namespace,
			labels: it.Metadata.Labels, annotations: it.Metadata.Annotations,
		}
		for _, o := range it.Metadata.OwnerReferences {
			a.owners = append(a.owners, o.Kind+" "+o.Name)
		}
		for _, cond := range it.Status.Conditions {
			if cond.Type == "Available" {
				a.status, a.reason, a.since = cond.Status, cond.Reason, cond.LastTransitionTime
			}
		}
		switch a.status {
		case "True":
		case "False":
			down = append(down, a)
		default:
			unknown = append(unknown, a)
		}
	}
	byName := func(s []unavailableAPI) {
		sort.Slice(s, func(i, j int) bool { return s[i].name < s[j].name })
	}
	byName(down)
	byName(unknown)

	// The CSVs named by the down APIServices' olm.owner, each read once;
	// not for those OpenShift manages, whose removal is never suggested.
	var csvRefs []csvRef
	for _, a := range down {
		if r, ok := olmOwnerRef(a.labels); ok && !a.platformManaged() && !slices.Contains(csvRefs, r) {
			csvRefs = append(csvRefs, r)
		}
	}
	states := make([]csvState, len(csvRefs))
	kube.ParallelFor(len(csvRefs), 8, func(i int) { states[i] = readWebhookCSV(c, csvRefs[i]) })
	csvs := make(map[csvRef]csvState, len(csvRefs))
	for i, r := range csvRefs {
		csvs[r] = states[i]
	}

	now := wallNow()
	if len(down) > 0 {
		evidence, affected, cmd := apiServiceEvidence(down, csvs, now)
		out.Problems = append(out.Problems, report.Problem{
			ID:       "apiservice-unavailable",
			Severity: "warning",
			Title:    fmt.Sprintf("%s unavailable%s", kube.CountNoun(len(down), "APIService is", "APIServices are"), apiServiceNames(down)),
			Description: "The API server forwards requests for these API groups to a Service, and reports that it cannot reach them. " +
				"While they are unavailable, API discovery is incomplete: oc api-resources and other clients report errors for these groups, " +
				"and a namespace being deleted stays Terminating until every group can be discovered again. " +
				"If one became unavailable only minutes ago (see since), its operator may be restarting or upgrading: run Diagnostics again in a few minutes.",
			Evidence:        evidence,
			AffectedObjects: affected,
			Fix:             apiServiceFix,
			LearnMore:       apiServiceLearnMore,
			TechnicalCmd:    cmd,
		})
	}
	if len(unknown) > 0 {
		evidence, affected, cmd := apiServiceEvidence(unknown, nil, now)
		out.Problems = append(out.Problems, report.Problem{
			ID:              "apiservice-availability-unknown",
			Severity:        "info",
			Title:           fmt.Sprintf("The API server has not decided whether %s available", kube.CountNoun(len(unknown), "APIService is", "APIServices are")),
			Description:     "These APIServices are served by a Service, and the API server has not confirmed that it can reach it (Available is Unknown or not set yet). This is not a failure by itself; it is listed so that a lasting state can be looked at.",
			Evidence:        evidence,
			AffectedObjects: affected,
			LearnMore:       apiServiceLearnMore,
			TechnicalCmd:    cmd,
		})
	}

	var details []string
	switch {
	case len(down) > 0:
		out.Check.Status = "fail"
		details = append(details, fmt.Sprintf("%d of %s served by a Service %s unavailable", len(down), kube.CountNoun(remote, "APIService", "APIServices"), kube.Verb(len(down), "is", "are")))
	case remote == 0:
		details = append(details, "No APIService is served by a Service")
	case len(unknown) == 0:
		details = append(details, fmt.Sprintf("Checked %s served by a Service: %s", kube.CountNoun(remote, "APIService", "APIServices"), kube.Verb(remote, "it is available", "all are available")))
	default:
		details = append(details, fmt.Sprintf("Checked %s served by a Service: none is reported unavailable", kube.CountNoun(remote, "APIService", "APIServices")))
	}
	if len(unknown) > 0 {
		details = append(details, fmt.Sprintf("%d %s not confirmed available yet", len(unknown), kube.Verb(len(unknown), "is", "are")))
	}
	details = append(details, fmt.Sprintf("%s served by the API server itself %s not checked", kube.CountNoun(local, "APIService", "APIServices"), kube.Verb(local, "is", "are")))
	out.Check.Detail = strings.Join(details, "; ")
	return out
}

// apiServiceNames names the APIServices for a title when there are few.
func apiServiceNames(as []unavailableAPI) string {
	if len(as) > 3 {
		return ""
	}
	var names []string
	for _, a := range as {
		names = append(names, a.name)
	}
	return ": " + strings.Join(names, ", ")
}

const apiServiceFix = "For each APIService, Observed says what the API server reports, since when, who made it and what to do. " +
	"Most often the operator that serves the API is not running: check its pods and, for an operator installed by OLM, its CSV. " +
	"Delete an APIService yourself only when Observed says its Service no longer exists and the CSV that made it is absent, after checking that no newer CSV of that operator exists: " +
	"oc delete apiservice <name>. Never delete an APIService that OpenShift manages; Observed says so for those. This check deletes nothing."

const apiServiceLearnMore = "An APIService registers an API group and version with the API server. When it names a Service, the API server forwards that group's requests there " +
	"and checks the Service, its endpoints and a discovery call; its Available condition and reason say what failed. " +
	"Removing an APIService removes its API group from the cluster, so do it only when the operator that served it is gone."

// apiServiceEvidence renders one line per APIService (what the API server
// reports, since when, its owner and what to do), the objects affected and
// the commands that inspect them. csvs is nil for the Unknown list, which
// gets no remedy.
func apiServiceEvidence(as []unavailableAPI, csvs map[csvRef]csvState, now time.Time) (evidence, affected []string, cmd string) {
	var cmds []string
	add := func(c string) {
		if !slices.Contains(cmds, c) {
			cmds = append(cmds, c)
		}
	}
	for _, a := range as {
		line := fmt.Sprintf("APIService %s: %s%s", a.name, a.what(), a.sinceText(now))
		ref, owned := olmOwnerRef(a.labels)
		platform := a.platformManaged()
		switch {
		case platform:
			line += "; OpenShift manages it: do not delete it, check its cluster operator and the pods of " + a.serviceNS
		case owned:
			line += "; made by the CSV " + ref.String() + " (olm.owner)" + apiServiceCSVText(csvs, ref)
		default:
			if hints := a.ownerHints(); len(hints) > 0 {
				line += "; " + strings.Join(hints, ", ")
			} else {
				line += "; no label or owner reference says who made it"
			}
		}
		if csvs != nil && !platform {
			if a.reason == "ServiceNotFound" && owned && csvs[ref].presence == csvAbsent {
				line += "; it is likely left over: if oc get csv -n " + ref.ns + " shows no newer CSV of that operator, delete it yourself with oc delete apiservice " + a.name
			} else {
				line += "; the backing service is down: check its pods in " + a.serviceNS
			}
		}
		evidence = append(evidence, line)
		affected = append(affected, "APIService "+a.name)
		add(fmt.Sprintf("oc get apiservice %s -o yaml", a.name))
		svcNS, svcName, _ := strings.Cut(a.service, "/")
		add(fmt.Sprintf("oc get service %s -n %s", svcName, svcNS))
		add("oc get pods -n " + svcNS)
		if owned {
			add("oc get csv -n " + ref.ns)
		}
		if platform {
			add("oc get clusteroperators")
		}
	}
	return evidence, affected, strings.Join(cmds, "\n")
}

// apiServiceCSVText says what the API server answered for the CSV named in
// olm.owner; "" when it was not read (the Unknown list). A read that
// failed is said without its error text.
func apiServiceCSVText(csvs map[csvRef]csvState, ref csvRef) string {
	st, ok := csvs[ref]
	if !ok {
		return ""
	}
	switch st.presence {
	case csvPresent:
		return fmt.Sprintf(", which is present (phase %s)", kube.NonEmpty(st.phase, "not set"))
	case csvTerminating:
		return ", which is being deleted"
	case csvAbsent:
		return ", which no longer exists"
	}
	return ", which could not be read"
}
