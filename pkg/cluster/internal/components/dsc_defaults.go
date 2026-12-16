package components

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"gopkg.in/yaml.v3"
)

const dscSamplesBaseURL = "https://raw.githubusercontent.com/red-hat-data-services/rhods-operator/"

var dscVersionPattern = regexp.MustCompile(`(?i)^(?:rhoai-|v)?([0-9]+)\.([0-9]+)(?:\.[0-9]+)?(?:[-.]([a-z]+)(?:\.?([0-9]+))?)?(?:[+.-].*)?$`)

type DSCDefaults struct {
	Spec       map[string]any
	YAML       string
	Version    string // operator version
	APIVersion string // DataScienceCluster API version of Spec, e.g. "v3"
	Branch     string
	SourceURL  string // GitHub sample URL; empty when Source is "csv"
	// Source is "csv" (alm-examples of the installed CSV) or "github".
	Source            string
	SourceDescription string
}

// Store immutable YAML, keyed by branch and API version, so upgrades cannot reuse old defaults.
var dscDefaultsCache = struct {
	sync.RWMutex
	entries map[string]dscDefaultsCacheEntry
}{entries: make(map[string]dscDefaultsCacheEntry)}

type dscDefaultsCacheEntry struct {
	yaml string
	at   time.Time
}

func DSCBranchForVersion(version string) (string, error) {
	m := dscVersionPattern.FindStringSubmatch(strings.TrimSpace(version))
	if m == nil {
		return "", fmt.Errorf("cannot determine DSC sample branch from operator version %q", version)
	}
	branch := "rhoai-" + m[1] + "." + m[2]
	if m[3] != "" && !strings.EqualFold(m[3], "ga") {
		branch += "-" + strings.ToLower(m[3])
		if m[4] != "" {
			branch += "." + m[4]
		}
	}
	return branch, nil
}

// InstalledOperator is the installed RHOAI CSV as needed for DSC defaults
// and diagnostics.
type InstalledOperator struct {
	Name        string
	Version     string
	Phase       string
	ALMExamples string // metadata.annotations["alm-examples"], may be empty
	// ContainerImage and CreatedAt are the bundle's containerImage and
	// createdAt annotations: the operator build, as the catalog lists it.
	ContainerImage, CreatedAt string
	// Deployments are the operator Deployments the CSV installs (in SubNS).
	Deployments []string
	// OwnedCRDs are the CRDs the CSV owns (spec.customresourcedefinitions.owned):
	// the kinds the RHOAI operator itself reconciles.
	OwnedCRDs []string
}

// csvForDefaults is the part of a CSV the DSC defaults read.
type csvForDefaults struct {
	Metadata struct {
		Annotations map[string]string `json:"annotations"`
	} `json:"metadata"`
	Spec struct {
		Version                   string `json:"version"`
		CustomResourceDefinitions struct {
			Owned []struct {
				Name string `json:"name"`
			} `json:"owned"`
		} `json:"customresourcedefinitions"`
		Install struct {
			Spec struct {
				Deployments []struct {
					Name string `json:"name"`
				} `json:"deployments"`
			} `json:"spec"`
		} `json:"install"`
	} `json:"spec"`
	Status struct {
		Phase string `json:"phase"`
	} `json:"status"`
}

func readCSVForDefaults(c *kube.Client, name string) (*InstalledOperator, error) {
	var csv csvForDefaults
	if err := c.GetInto(rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "clusterserviceversions", rhoai.SubNS, name), &csv); err != nil {
		return nil, err
	}
	op := &InstalledOperator{Name: name, Version: csv.Spec.Version, Phase: csv.Status.Phase, ALMExamples: csv.Metadata.Annotations["alm-examples"],
		ContainerImage: csv.Metadata.Annotations["containerImage"], CreatedAt: csv.Metadata.Annotations["createdAt"]}
	for _, d := range csv.Spec.Install.Spec.Deployments {
		if d.Name != "" {
			op.Deployments = append(op.Deployments, d.Name)
		}
	}
	for _, crd := range csv.Spec.CustomResourceDefinitions.Owned {
		if crd.Name != "" {
			op.OwnedCRDs = append(op.OwnedCRDs, crd.Name)
		}
	}
	return op, nil
}

// ReadInstalledOperator reads the installed RHOAI CSV. The installedCSV of
// Subscription rhoai.InstallSubName is preferred over old CSVs remaining
// during an upgrade; both profiles read it, and their ServiceAccount may get
// that one only. A Subscription of another name (rhoai.FindSubscription) is
// not read: the CSV is then found from the list (rhoai.GetCSV).
func ReadInstalledOperator(c *kube.Client) (*InstalledOperator, error) {
	body, _, err := c.Get(rhoai.InstallSubscriptionPath())
	if err == nil {
		var sub struct {
			Status struct {
				InstalledCSV string `json:"installedCSV"`
			} `json:"status"`
		}
		if err := json.Unmarshal(body, &sub); err != nil {
			return nil, err
		}
		if sub.Status.InstalledCSV != "" {
			op, err := readCSVForDefaults(c, sub.Status.InstalledCSV)
			if err != nil {
				return nil, fmt.Errorf("reading installed CSV: %w", err)
			}
			if op.Version == "" {
				return nil, fmt.Errorf("installed CSV has no operator version")
			}
			return op, nil
		}
	} else if !kube.IsK8sNotFound(err) {
		return nil, err
	}
	csv, err := rhoai.GetCSV(c)
	if err != nil {
		return nil, err
	}
	if csv.Version == "" {
		return nil, fmt.Errorf("install the RHOAI operator before fetching DSC defaults")
	}
	op := &InstalledOperator{Name: csv.Name, Version: csv.Version, Phase: csv.Phase}
	// Read the CSV itself for alm-examples; without it the GitHub sample is used.
	if full, err := readCSVForDefaults(c, csv.Name); err == nil && full.Version == csv.Version {
		op.ALMExamples = full.ALMExamples
		op.Deployments, op.OwnedCRDs = full.Deployments, full.OwnedCRDs
		op.ContainerImage, op.CreatedAt = full.ContainerImage, full.CreatedAt
	}
	return op, nil
}

// dscExample is a usable DataScienceCluster example of alm-examples.
type dscExample struct {
	Spec map[string]any
	YAML string
}

// DSCExamplesFromALM returns the DataScienceCluster examples that the
// installed operator bundle ships in its CSV's alm-examples annotation, by
// API version ("v3"). They are the exact samples of the installed build
// (the GitHub branch can move ahead of it) and need no network access.
// Examples not named default-dsc or without components are left out.
func DSCExamplesFromALM(almExamples string) map[string]dscExample {
	out := map[string]dscExample{}
	if strings.TrimSpace(almExamples) == "" {
		return out
	}
	var examples []map[string]any
	if err := json.Unmarshal([]byte(almExamples), &examples); err != nil {
		return out
	}
	for _, example := range examples {
		if example["kind"] != "DataScienceCluster" {
			continue
		}
		apiVersion, _ := example["apiVersion"].(string)
		version, ok := DSCAPIVersion(apiVersion)
		if !ok || !isDefaultDSC(example, version) {
			continue
		}
		if _, dup := out[version]; dup {
			continue
		}
		meta, _ := example["metadata"].(map[string]any)
		// Keep only what a user would write; never carry status or server fields.
		cleanMeta := map[string]any{"name": "default-dsc"}
		if labels, ok := meta["labels"].(map[string]any); ok && len(labels) > 0 {
			cleanMeta["labels"] = labels
		}
		clean := map[string]any{
			"apiVersion": apiVersion,
			"kind":       "DataScienceCluster",
			"metadata":   cleanMeta,
			"spec":       example["spec"],
		}
		text, err := yaml.Marshal(clean)
		if err != nil {
			continue
		}
		// Return a map decoded from the YAML so callers get their own copy.
		var fresh map[string]any
		if err := yaml.Unmarshal(text, &fresh); err != nil {
			continue
		}
		out[version] = dscExample{Spec: fresh, YAML: string(text)}
	}
	return out
}

// DSCAPIVersion returns the version of a DataScienceCluster apiVersion
// ("datasciencecluster.opendatahub.io/v3" gives "v3").
func DSCAPIVersion(apiVersion string) (string, bool) {
	group, version, ok := strings.Cut(apiVersion, "/")
	if !ok || group != rhoai.DSCGroup || !rhoai.KubeVersionPattern.MatchString(version) {
		return "", false
	}
	return version, true
}

// isDefaultDSC reports whether a parsed sample is the default
// DataScienceCluster (default-dsc, with components) of the given version.
func isDefaultDSC(sample map[string]any, version string) bool {
	meta, _ := sample["metadata"].(map[string]any)
	spec, _ := sample["spec"].(map[string]any)
	components, _ := spec["components"].(map[string]any)
	return sample["kind"] == "DataScienceCluster" && sample["apiVersion"] == rhoai.DSCGroup+"/"+version &&
		meta["name"] == "default-dsc" && len(components) > 0
}

// MissingDefaultsError: the installed operator has no defaults in the API
// version the DataScienceCluster was read at. Defaults of another version
// are never used instead: component names differ between versions.
type MissingDefaultsError struct {
	Want            string   // "v2"
	Available       []string // the versions alm-examples has defaults for
	OperatorVersion string
	CSV             string // "" when alm-examples were not read (DSC_SAMPLE_REF)
	Branch          string
}

func (e *MissingDefaultsError) Error() string {
	var where []string
	if e.CSV != "" {
		where = append(where, "the alm-examples of "+e.CSV)
	}
	where = append(where, "branch "+e.Branch+" of rhods-operator")
	msg := fmt.Sprintf("operator %s has no DataScienceCluster %s defaults (none in %s)", e.OperatorVersion, e.Want, strings.Join(where, " or "))
	if len(e.Available) > 0 {
		msg += fmt.Sprintf("; it ships them as %s only", strings.Join(e.Available, ", "))
	}
	return msg
}

// FetchDefaultDSCSpec returns the installed operator's defaults in API
// version want ("v3"), or with want "" in the newest served version that
// has them.
func FetchDefaultDSCSpec(c *kube.Client, want string) (*DSCDefaults, error) {
	op, err := ReadInstalledOperator(c)
	if err != nil {
		return nil, err
	}
	return DefaultDSCSpecFor(c.Context(), op, rhoai.ServedVersions(c, rhoai.DSCGroup, rhoai.DSCFallbackVersions), want)
}

// defaultsOrder is the API versions to look for defaults in: want alone,
// else the served versions in order. When those are only the fallback
// (discovery failed), every version alm-examples has is added and all are
// tried newest first.
func defaultsOrder(versions rhoai.APIVersions, examples map[string]dscExample, want string) []string {
	if want != "" {
		return []string{want}
	}
	order := append([]string{}, versions.Versions...)
	if versions.Discovered {
		return order
	}
	for v := range examples {
		if !slices.Contains(order, v) {
			order = append(order, v)
		}
	}
	rhoai.SortAPIVersions(order)
	return order
}

// DefaultDSCSpecFor prefers the installed CSV's alm-examples and falls back
// to the sample on the matching rhods-operator branch, in the API versions
// of defaultsOrder. DSC_SAMPLE_REF forces the GitHub sample from that ref.
func DefaultDSCSpecFor(ctx context.Context, op *InstalledOperator, versions rhoai.APIVersions, want string) (*DSCDefaults, error) {
	return DefaultDSCSpecFrom(ctx, op, versions, want, FetchDSCSample)
}

// DSCSampleFetcher downloads a DataScienceCluster sample (FetchDSCSample).
type DSCSampleFetcher func(ctx context.Context, sourceURL, version string) (string, int, error)

// DefaultDSCSpecFrom is DefaultDSCSpecFor with the GitHub fallback given as
// fetchSample. With fetchSample nil (the gitops profile, which contacts no
// host but the API server) only the installed CSV's alm-examples are used,
// and DSC_SAMPLE_REF is ignored.
func DefaultDSCSpecFrom(ctx context.Context, op *InstalledOperator, versions rhoai.APIVersions, want string, fetchSample DSCSampleFetcher) (*DSCDefaults, error) {
	version := op.Version
	branch, err := DSCBranchForVersion(version)
	override := strings.TrimSpace(os.Getenv("DSC_SAMPLE_REF"))
	if fetchSample == nil {
		override = ""
	}
	examples := map[string]dscExample{}
	if override == "" {
		examples = DSCExamplesFromALM(op.ALMExamples)
	}
	order := defaultsOrder(versions, examples, want)
	for _, v := range order {
		if ex, ok := examples[v]; ok {
			return &DSCDefaults{Spec: ex.Spec, YAML: ex.YAML, Version: version, APIVersion: v, Branch: branch, Source: "csv",
				SourceDescription: "alm-examples of the installed CSV " + op.Name}, nil
		}
	}
	if fetchSample == nil {
		return nil, fmt.Errorf("operator %s has no DataScienceCluster %s defaults in the alm-examples of %s; the gitops profile does not read the GitHub sample",
			version, kube.NonEmpty(want, strings.Join(order, ", ")), kube.NonEmpty(op.Name, "its CSV"))
	}
	// An explicit ref can accommodate future naming conventions without a code change.
	if override != "" {
		branch = override
	} else if err != nil {
		return nil, err
	}
	// Only fall back within the same branch: a missing sample (404) moves
	// on to the next version, any other failure stops.
	for _, apiVersion := range order {
		sourceURL := dscSamplesBaseURL + url.PathEscape(branch) + "/config/rhoai/samples/datasciencecluster_" + apiVersion + "_datasciencecluster.yaml"
		body, status, err := fetchSample(ctx, sourceURL, apiVersion)
		if status == http.StatusNotFound {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("fetching DSC defaults for %s (%s): %w", version, sourceURL, err)
		}
		var spec map[string]any
		if err := yaml.Unmarshal([]byte(body), &spec); err != nil {
			return nil, fmt.Errorf("invalid DSC sample: %w", err)
		}
		if !isDefaultDSC(spec, apiVersion) {
			return nil, fmt.Errorf("upstream sample is not a valid default DataScienceCluster")
		}
		return &DSCDefaults{Spec: spec, YAML: body, Version: version, APIVersion: apiVersion, Branch: branch, SourceURL: sourceURL, Source: "github", SourceDescription: sourceURL}, nil
	}
	if want != "" {
		e := &MissingDefaultsError{Want: want, OperatorVersion: version, Branch: branch}
		if override == "" {
			e.CSV = op.Name
		}
		for v := range examples {
			e.Available = append(e.Available, v)
		}
		rhoai.SortAPIVersions(e.Available)
		return nil, e
	}
	return nil, fmt.Errorf("no DSC sample found for %s (DataScienceCluster %s)", branch, strings.Join(order, ", "))
}

// FetchDSCSample downloads a GitHub sample of DataScienceCluster apiVersion
// version. Only valid samples are cached.
func FetchDSCSample(ctx context.Context, sourceURL, version string) (string, int, error) {
	dscDefaultsCache.RLock()
	entry, ok := dscDefaultsCache.entries[sourceURL]
	dscDefaultsCache.RUnlock()
	if ok && time.Since(entry.at) < time.Hour {
		return entry.yaml, http.StatusOK, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sourceURL, nil)
	if err != nil {
		return "", 0, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", resp.StatusCode, fmt.Errorf("GitHub returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, (1<<16)+1))
	if err != nil {
		return "", resp.StatusCode, err
	}
	if len(body) > 1<<16 {
		return "", resp.StatusCode, fmt.Errorf("DSC sample is too large")
	}
	// Do not cache malformed responses.
	var sample map[string]any
	if err := yaml.Unmarshal(body, &sample); err != nil {
		return "", resp.StatusCode, err
	}
	if !isDefaultDSC(sample, version) {
		return "", resp.StatusCode, fmt.Errorf("invalid DSC sample")
	}
	dscDefaultsCache.Lock()
	dscDefaultsCache.entries[sourceURL] = dscDefaultsCacheEntry{yaml: string(body), at: time.Now()}
	dscDefaultsCache.Unlock()
	return string(body), resp.StatusCode, nil
}

// DefaultDSCYAML returns the defaults a "create" or "reset to defaults"
// would use: in the API version the existing DataScienceCluster is read
// at, or, without one, in the newest served version that has them.
func DefaultDSCYAML(c *kube.Client) (*DSCDefaults, error) {
	read, err := rhoai.ReadFirstDSC(c)
	if err != nil {
		return nil, err
	}
	want := ""
	if read.Object != nil {
		want = read.Version
	}
	return FetchDefaultDSCSpec(c, want)
}
