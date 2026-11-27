package catalog

import (
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/record"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/registry"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
)

// Always scope and verify catalog identity: the stable and nightly catalogs
// both publish rhods-operator, so a by-name lookup is ambiguous.
func Channels(c *kube.Client, source string) ([]any, error) {
	path := rhoai.NamespacedPath("packages.operators.coreos.com/v1", "packagemanifests", rhoai.CatalogNS, "") +
		"?labelSelector=" + url.QueryEscape("catalog="+source) + "&fieldSelector=" + url.QueryEscape("metadata.name="+rhoai.SubName)
	var items []struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Status struct {
			PackageName string `json:"packageName"`
			Source      string `json:"catalogSource"`
			Namespace   string `json:"catalogSourceNamespace"`
			Channels    []any  `json:"channels"`
		} `json:"status"`
	}
	if err := c.ListInto(path, &items); err != nil {
		if kube.IsDecodeError(err) {
			return nil, fmt.Errorf("parse catalog packages: %w", err)
		}
		return nil, fmt.Errorf("catalog %s package lookup: %w", source, err)
	}
	for _, item := range items {
		if item.Metadata.Name == rhoai.SubName && item.Status.PackageName == rhoai.SubName && item.Status.Source == source && item.Status.Namespace == rhoai.CatalogNS {
			return item.Status.Channels, nil
		}
	}
	return nil, nil
}

// Labels on the temporary verification catalogs (with kube.ManagedByLabelKey),
// so leftovers from a crashed or killed operation can be found and removed
// later.
const (
	PurposeLabel     = "rhoai-nightly-updater/purpose"
	VerificationRole = "catalog-verification"
)

var (
	// staleVerificationAge is how old a verification catalog must be
	// before another operation removes it. A preflight takes at most
	// ReadyTimeout+PackageManifestPropagationWait (2.5 minutes).
	staleVerificationAge = 15 * time.Minute
	// imagePullGrace is how long a catalog pod may keep failing to
	// pull its image before the operation stops. Kubelet retries pulls with
	// a back-off, so a single ErrImagePull right after a pull secret change
	// is not fatal.
	imagePullGrace = 30 * time.Second
)

// Target is what the verified catalog would install: the channel and
// that channel's head CSV, which OLM installs for a new Subscription without
// startingCSV.
type Target struct {
	Channel string
	HeadCSV string
	// OwnedCRDs maps each CRD the head CSV owns to the versions it lists
	// (PackageManifest currentCSVDesc.customresourcedefinitions.owned);
	// nil when the catalog does not say.
	OwnedCRDs map[string][]string
	// Fingerprint identifies the head bundle's build (headFingerprint); ""
	// when the catalog does not say.
	Fingerprint string
}

// HeadFingerprint identifies the build of a PackageManifest channel's head
// CSV: its operator image and creation time (currentCSVDesc annotations
// containerImage and createdAt). Two nightly builds of the same version have
// the same CSV name but differ here. "" when neither annotation is set.
func HeadFingerprint(entry map[string]any) string {
	desc, _ := entry["currentCSVDesc"].(map[string]any)
	ann, _ := desc["annotations"].(map[string]any)
	image, _ := ann["containerImage"].(string)
	created, _ := ann["createdAt"].(string)
	return BuildFingerprint(image, created)
}

// BuildFingerprint is headFingerprint for a CSV's containerImage and
// createdAt annotations; "" when neither is set.
func BuildFingerprint(image, created string) string {
	if image == "" && created == "" {
		return ""
	}
	return image + " " + created
}

// OwnedCRDVersions reads currentCSVDesc.customresourcedefinitions.owned of
// a PackageManifest channel entry.
func OwnedCRDVersions(entry map[string]any) map[string][]string {
	desc, _ := entry["currentCSVDesc"].(map[string]any)
	crds, _ := desc["customresourcedefinitions"].(map[string]any)
	owned, _ := crds["owned"].([]any)
	if len(owned) == 0 {
		return nil
	}
	out := map[string][]string{}
	for _, o := range owned {
		m, _ := o.(map[string]any)
		name, _ := m["name"].(string)
		version, _ := m["version"].(string)
		if name != "" && version != "" && !slices.Contains(out[name], version) {
			out[name] = append(out[name], version)
		}
	}
	return out
}

func VerificationPrefix() string {
	name := strings.TrimRight(rhoai.CatalogName, "-")
	if len(name) > 35 {
		name = name[:35]
	}
	return name + "-verify-"
}

// A fresh temporary CatalogSource verifies the supplied image (including old
// pinned builds) before uninstall. Its unique identity avoids stale package
// metadata from the previous nightly build. No unrelated tag is resolved.
func PreflightReinstall(c *kube.Client, image, override string) (Target, error) {
	name, path, remove, err := CreateVerification(c, image)
	if err != nil {
		return Target{}, err
	}
	defer remove()
	deadline := kube.Clock().Now().Add(ReadyTimeout + PackageManifestPropagationWait)
	lastProblem := "the catalog has not reported its state yet"
	pull := NodePullWatch()
	for kube.Clock().Now().Before(deadline) {
		state, err := VerificationState(c, path)
		if err != nil {
			lastProblem = err.Error()
		} else if state != "READY" {
			lastProblem = "catalog state is " + state
			if pullErr := pull.Check(c, name, image); pullErr != nil {
				return Target{}, pullErr
			}
		} else if channels, channelErr := Channels(c, name); channelErr != nil {
			lastProblem = channelErr.Error()
		} else if len(channels) == 0 {
			lastProblem = "the catalog does not list the " + rhoai.SubName + " package yet"
		} else if override != "" {
			if entry := FindChannel(channels, override); entry != nil {
				head, _ := entry["currentCSV"].(string)
				return Target{Channel: override, HeadCSV: head, OwnedCRDs: OwnedCRDVersions(entry), Fingerprint: HeadFingerprint(entry)}, nil
			}
			lastProblem = fmt.Sprintf("channel %q is not in the catalog (available: %s)", override, strings.Join(ChannelNames(channels), ", "))
		} else if ch, err := BestChannel(channels, image); err != nil {
			lastProblem = err.Error()
		} else if ch != "" {
			entry := FindChannel(channels, ch)
			head, _ := entry["currentCSV"].(string)
			return Target{Channel: ch, HeadCSV: head, OwnedCRDs: OwnedCRDVersions(entry), Fingerprint: HeadFingerprint(entry)}, nil
		} else {
			lastProblem = fmt.Sprintf("no channel matches the image's release (available: %s)", strings.Join(ChannelNames(channels), ", "))
		}
		if err := kube.Clock().Sleep(c.Context(), PollInterval); err != nil {
			return Target{}, err
		}
	}
	return Target{}, fmt.Errorf("selected image did not publish a ready RHOAI catalog with a matching channel: %s", lastProblem)
}

// CreateVerification creates a temporary CatalogSource for image,
// labelled so that a leftover is found and removed later, after removing
// stale ones. remove deletes it (also after the operation's context ended).
func CreateVerification(c *kube.Client, image string) (name, path string, remove func(), err error) {
	cleanupStaleVerificationCatalogs(c)
	name = VerificationPrefix() + strconv.FormatInt(time.Now().UnixNano(), 36)
	path = rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "catalogsources", rhoai.CatalogNS, name)
	remove = func() {
		ctx, cancel := record.PostOperationContext(c, 30*time.Second)
		defer cancel()
		if _, err := c.WithContext(ctx).DeleteIfExists(path); err != nil {
			slog.Warn("failed to delete verification CatalogSource; the next operation removes it", "name", name, "error", err)
		}
	}
	spec := SourceSpec(image)
	meta := spec["metadata"].(map[string]any)
	meta["name"] = name
	meta["labels"] = map[string]any{kube.ManagedByLabelKey: kube.ManagedByLabelValue, PurposeLabel: VerificationRole}
	if _, _, err := c.Apply(path, spec); err != nil {
		// The apply may have created it before failing.
		remove()
		return "", "", nil, fmt.Errorf("create verification catalog: %w", err)
	}
	return name, path, remove, nil
}

// VerificationState reads a verification catalog's
// status.connectionState.lastObservedState ("unknown" while it has none).
func VerificationState(c *kube.Client, path string) (string, error) {
	var cs struct {
		Status struct {
			Connection struct {
				State string `json:"lastObservedState"`
			} `json:"connectionState"`
		} `json:"status"`
	}
	if err := c.GetInto(path, &cs); err != nil {
		if kube.IsDecodeError(err) {
			return "", fmt.Errorf("parse verification catalog: %w", err)
		}
		return "", fmt.Errorf("read verification catalog: %w", err)
	}
	if cs.Status.Connection.State == "" {
		return "unknown", nil
	}
	return cs.Status.Connection.State, nil
}

// FindChannel returns the PackageManifest channel entry with the given name.
func FindChannel(channels []any, name string) map[string]any {
	for _, entry := range channels {
		ch, _ := entry.(map[string]any)
		if ch["name"] == name {
			return ch
		}
	}
	return nil
}

// cleanupStaleVerificationCatalogs deletes verification catalogs left behind
// by an operation that was killed before its deferred cleanup ran. Unlabelled
// catalogs from older versions are recognised by their generated name. Young
// catalogs may belong to a running preflight and are kept.
func cleanupStaleVerificationCatalogs(c *kube.Client) {
	var items []struct {
		Metadata struct {
			Name              string            `json:"name"`
			Labels            map[string]string `json:"labels"`
			CreationTimestamp string            `json:"creationTimestamp"`
		} `json:"metadata"`
	}
	if err := c.ListInto(rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "catalogsources", rhoai.CatalogNS, ""), &items); err != nil {
		if kube.IsDecodeError(err) {
			slog.Warn("cannot parse CatalogSources to remove stale verification catalogs", "error", err)
			return
		}
		slog.Warn("cannot list CatalogSources to remove stale verification catalogs", "error", err)
		return
	}
	for _, item := range items {
		m := item.Metadata
		if m.Labels[PurposeLabel] != VerificationRole && !strings.HasPrefix(m.Name, VerificationPrefix()) {
			continue
		}
		created, err := time.Parse(time.RFC3339, m.CreationTimestamp)
		if err != nil || time.Since(created) < staleVerificationAge {
			continue
		}
		path := rhoai.NamespacedPath("operators.coreos.com/v1alpha1", "catalogsources", rhoai.CatalogNS, m.Name)
		if _, err := c.DeleteIfExists(path); err != nil {
			slog.Warn("failed to delete stale verification CatalogSource", "name", m.Name, "error", err)
			continue
		}
		slog.Info("deleted stale verification CatalogSource", "name", m.Name, "created", m.CreationTimestamp)
	}
}

// catalogImagePullError reports that a catalog pod cannot pull its image.
type catalogImagePullError struct {
	image string
	pull  PodPull
	// advice says which pull secret to check (pullFailureWatch.advice).
	advice string
	// lead, when set, is the plain explanation that comes before the
	// operation's message (WithPullFailureLead): Quay rejected the nodes'
	// login (PullFailureWatch.LoginLead).
	lead string
}

func (e *catalogImagePullError) Error() string {
	advice := e.advice
	if advice == "" {
		advice = "Check that the nodes' pull secret has access to quay.io/rhoai and that the image exists"
	}
	return fmt.Sprintf("the catalog image %s cannot be pulled (%s). %s", e.image, e.pull.Summary(), advice)
}

func IsImagePullError(err error) bool {
	var pullErr *catalogImagePullError
	return errors.As(err, &pullErr)
}

// WithPullFailureLead puts the plain explanation of err, a catalog image
// pull failure whose cause is clear (Quay rejected the nodes' login), before
// msg, the operation's full message, which follows unchanged as the details.
// It returns msg alone for any other error.
func WithPullFailureLead(err error, msg string) string {
	var pullErr *catalogImagePullError
	if !errors.As(err, &pullErr) || pullErr.lead == "" {
		return msg
	}
	if msg == "" {
		return pullErr.lead
	}
	// The wait after a fix is said once, after the lead's advice.
	if strings.Contains(pullErr.lead, rhoai.NodeRolloutWait) {
		msg = strings.Replace(msg, " "+rhoai.NodeRolloutWait, "", 1)
	}
	return pullErr.lead + " " + strings.ToUpper(msg[:1]) + msg[1:]
}

// NodePullWatch is the full profile's PullFailureWatch: its advice and lead
// depend on the control plane, and the lead quotes Quay's last verdict on
// the updater's saved token. The gitops profile, which reads no Secret and
// not the control plane, sets up its own.
func NodePullWatch() PullFailureWatch {
	return PullFailureWatch{Advice: rhoai.NodePullAdvice, LoginLead: nodeLoginLead}
}

// nodeLoginLead is the full profile's PullFailureWatch.LoginLead. Quay's
// verdict on the updater's saved token is the one the setup's own check
// recorded (registry.SavedLoginVerdict): wording an error reads no Secret
// and does not call Quay.
func nodeLoginLead(c *kube.Client, robot string) string {
	return rhoai.NodeLoginRejected(robot, rhoai.CachedControlPlane(c), registry.SavedLoginVerdict(c))
}

// PullFailureWatch tracks how long a catalog pod has been failing to pull.
type PullFailureWatch struct {
	Since time.Time
	// advice, when set, words what the error tells the user to check:
	// nodePullAdvice in the full profile (it depends on the control plane),
	// gitOpsProfilePullAdvice in the gitops profile. A function value, so
	// the gitops profile, which passes its own, never reaches the control
	// plane read (deploy/rbac-gitops.yaml does not grant it).
	Advice func(*kube.Client) string
	// LoginLead, when set, words the plain explanation of a pull that Quay
	// refused to log in (rhoai.QuayLoginRejected) for robot, the username
	// Quay named ("" for none): nodeLoginLead in the full profile. Without
	// it the explanation names no pull secret and checks no saved login.
	LoginLead func(c *kube.Client, robot string) string
}

// Check reads the pod OLM runs for the CatalogSource (label
// olm.catalogSource=<name>) and returns an error once its image pull has
// failed for imagePullGrace, or at once for an invalid image name.
func (w *PullFailureWatch) Check(c *kube.Client, source, image string) error {
	pull, failing := PodPullFailure(c, source)
	if !failing {
		w.Since = time.Time{}
		return nil
	}
	if w.Since.IsZero() {
		w.Since = kube.Clock().Now()
	}
	if pull.Reason == "InvalidImageName" || kube.Clock().Since(w.Since) >= imagePullGrace {
		err := &catalogImagePullError{image: image, pull: pull}
		if w.Advice != nil {
			err.advice = w.Advice(c)
		}
		if robot, rejected := rhoai.QuayLoginRejected(pull.Message); rejected {
			if w.LoginLead != nil {
				err.lead = w.LoginLead(c, robot)
			} else {
				err.lead = rhoai.NodeLoginRejected(robot, "", rhoai.SavedLogin{})
			}
		}
		return err
	}
	return nil
}

var imagePullFailureReasons = map[string]bool{
	"ErrImagePull":      true,
	"ImagePullBackOff":  true,
	"InvalidImageName":  true,
	"ErrImageNeverPull": true,
}

// PodPull is a container of a catalog pod that cannot pull its image.
type PodPull struct {
	// Pod is the pod's name ("" when the list did not carry it).
	Pod string
	// Reason is the kubelet's waiting reason (ErrImagePull, ...).
	Reason string
	// Message is the kubelet's message. It is matched (PullErrorKind,
	// rhoai.QuayLoginRejected), never shown, logged or returned: a
	// registry error can carry a signed URL, as BundleUnpackPullFailures
	// says.
	Message string
}

// Summary words the failure without the kubelet's message: the reason, the
// kind of error (PullErrorKind) and, when the pod is known, the command
// that shows the kubelet's full answer (its events outlive the temporary
// verification pod).
func (p PodPull) Summary() string {
	s := p.Reason
	if p.Message != "" {
		s += ": " + PullErrorKind(p.Message)
	}
	if p.Pod != "" {
		s += "; the kubelet's full answer: " + p.EventsCommand()
	}
	return s
}

// EventsCommand lists the pod's events, which hold the kubelet's full
// answer, for a user who can read events in the catalog namespace.
func (p PodPull) EventsCommand() string {
	return "oc get events -n " + rhoai.CatalogNS + " --field-selector involvedObject.name=" + p.Pod
}

// PodPullFailure returns the first container of the pod OLM runs for the
// CatalogSource source (label olm.catalogSource=<source>) that cannot pull
// its image; false when none fails. Lookup errors are ignored: the caller
// keeps polling the CatalogSource state.
func PodPullFailure(c *kube.Client, source string) (PodPull, bool) {
	path := rhoai.NamespacedPath("v1", "pods", rhoai.CatalogNS, "") + "?labelSelector=" + url.QueryEscape("olm.catalogSource="+source)
	var items []struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Status struct {
			InitContainerStatuses []containerWaitStatus `json:"initContainerStatuses"`
			ContainerStatuses     []containerWaitStatus `json:"containerStatuses"`
		} `json:"status"`
	}
	if c.ListInto(path, &items) != nil {
		return PodPull{}, false
	}
	for _, pod := range items {
		for _, cs := range append(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses...) {
			if waiting := cs.State.Waiting; waiting != nil && imagePullFailureReasons[waiting.Reason] {
				return PodPull{Pod: pod.Metadata.Name, Reason: waiting.Reason, Message: waiting.Message}, true
			}
		}
	}
	return PodPull{}, false
}

type containerWaitStatus struct {
	State struct {
		Waiting *struct {
			Reason  string `json:"reason"`
			Message string `json:"message"`
		} `json:"waiting"`
	} `json:"state"`
}

// ChannelNames lists the channel names of a PackageManifest, sorted.
func ChannelNames(channels []any) []string {
	var names []string
	for _, entry := range channels {
		ch, _ := entry.(map[string]any)
		if name, _ := ch["name"].(string); name != "" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}
