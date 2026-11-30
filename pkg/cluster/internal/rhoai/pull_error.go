package rhoai

import (
	"regexp"
	"strings"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
)

// A kubelet's image pull message is never shown, logged or returned: a
// registry error can quote a redirect's signed URL (a presigned blob
// location with its credential and signature in the query). What is shown
// is the waiting reason, the image, the kind of error (PullErrorKind) and
// the command that shows the full answer to whoever may read the pod
// (PodDescribeCommand). Code may still read the message to decide.

// PullErrorKind is a display hint only: it names the kind of error a
// kubelet image pull message seems to describe, so the message itself is
// never shown. The kubelet's and the container runtime's wording is not an
// API and differs between versions and registries, so it is matched
// loosely, anything else is the neutral "pull error", and nothing is
// decided on it.
func PullErrorKind(message string) string {
	m := strings.ToLower(message)
	switch {
	case strings.Contains(m, "signature validation failed"):
		return "signature validation failed"
	case strings.Contains(m, "manifest unknown"):
		return "manifest unknown"
	case strings.Contains(m, "unauthorized"), strings.Contains(m, "authentication required"):
		return "unauthorized"
	case strings.Contains(m, "not found"):
		return "not found"
	case strings.Contains(m, "qps exceeded"):
		return "pull QPS exceeded"
	case strings.Contains(m, "toomanyrequests"), strings.Contains(m, "too many requests"):
		return "rate limited"
	case strings.Contains(m, "timeout"), strings.Contains(m, "deadline exceeded"):
		return "timeout"
	case strings.Contains(m, "no such host"), strings.Contains(m, "connection refused"):
		return "registry not reachable"
	case strings.Contains(m, "registry is unavailable"):
		return "registry unavailable"
	default:
		return "pull error"
	}
}

// IsImagePullReason reports a kubelet waiting reason of an image that
// cannot be pulled or inspected: the kubelet's image errors
// (kubernetes pkg/kubelet/images/types.go, v1.32 to v1.35: ImagePullBackOff,
// ImageInspectError, ErrImagePull, ErrImageNeverPull, InvalidImageName;
// on master since bfbc15c609 also the OCI security profile pulls:
// ErrSecurityProfilePull, SecurityProfileRejected and
// SecurityProfilePullBackOff, pkg/kubelet/container/sync_result.go), and
// the CRI's pull errors the kubelet passes on as the reason with the
// runtime's detail in the message (k8s.io/cri-api/pkg/errors:
// RegistryUnavailable, SignatureValidationFailed; image_manager.go
// evalCRIPullErr).
func IsImagePullReason(reason string) bool {
	switch reason {
	case "ErrImagePull", "ImagePullBackOff", "InvalidImageName", "ErrImageNeverPull", "ImageInspectError",
		"RegistryUnavailable", "SignatureValidationFailed",
		"ErrSecurityProfilePull", "SecurityProfileRejected", "SecurityProfilePullBackOff":
		return true
	}
	return false
}

// backOffLead starts the kubelet's back-off message, which is
// fmt.Sprintf("Back-off pulling image %q", image) and, since Kubernetes
// 1.32 (pkg/kubelet/images/image_manager.go), ": <previous pull error>"
// after it: the raw CRI error, which can carry a signed URL.
const backOffLead = `Back-off pulling image "`

// PullDetail is what may be shown of a failed pull's message: its kind
// (PullErrorKind); for InvalidImageName and ErrImageNeverPull, where the
// node asked no registry, a fixed text: their message quotes the image
// reference, and one the kubelet rejects can hold anything (a URL with a
// user and password); for the kubelet's back-off, its `Back-off pulling
// image "<image>"` and, when the kubelet added the previous pull error,
// that error's kind after a colon.
func PullDetail(reason, message string) string {
	switch {
	case reason == "InvalidImageName":
		return "the image reference is not valid"
	case reason == "ErrImageNeverPull":
		return "the image is not on the node and its pull policy is Never"
	case strings.HasPrefix(message, backOffLead):
		// The image reference is the pod spec's (%q quotes it, so it holds
		// no bare quote); everything after its closing quote is the
		// registry's answer and is never shown.
		end := strings.IndexByte(message[len(backOffLead):], '"')
		if end < 0 {
			break
		}
		lead := message[:len(backOffLead)+end+1]
		rest := message[len(lead):]
		if rest == "" {
			return kube.TruncateText(lead, 300)
		}
		return kube.TruncateText(lead, 300) + ": " + pullKind(rest)
	}
	return pullKind(message)
}

// ImageShown reports whether a failed pull's image may be shown: not for
// InvalidImageName, whose image is the reference the kubelet rejected,
// which can hold anything (PullDetail).
func ImageShown(reason string) bool { return reason != "InvalidImageName" }

// pullKind is PullErrorKind with the fact that the mirrors were tried too.
func pullKind(message string) string {
	kind := PullErrorKind(message)
	// containers/image joins the mirrors' attempts as "(Mirrors also
	// failed: [...]): <source>: <error>": that the mirrors were tried too is
	// a fact worth keeping.
	if strings.Contains(message, "(Mirrors also failed: ") {
		kind += ", mirrors also failed"
	}
	return kind
}

// PullFailureWords is "<reason>: <PullDetail>" for a failed pull (reason
// alone without a message).
func PullFailureWords(reason, message string) string {
	if message == "" {
		return reason
	}
	return reason + ": " + PullDetail(reason, message)
}

// PullFailureNote is what a status, an error or a log says of a failed
// pull: PullFailureWords, the image when those words do not name it (and
// ImageShown), and the command that shows the kubelet's full answer
// (PodDescribeCommand; left out unless pod and namespace are known).
func PullFailureNote(reason, message, image, pod, namespace string) string {
	s := PullFailureWords(reason, message)
	if image != "" && ImageShown(reason) && !strings.Contains(s, image) {
		s += " (image " + image + ")"
	}
	// The detail is cut, never the command.
	s = kube.TruncateText(s, 300)
	if cmd := PodDescribeCommand(pod, namespace); cmd != "" {
		s += "; the full answer: " + cmd
	}
	return s
}

// sandboxPullWording is what a FailedCreatePodSandBox event says when the
// runtime could not pull the pod sandbox (pause) image: its message then
// quotes the registry's answer.
var sandboxPullWording = regexp.MustCompile(`(?i)pull|manifest|unauthori[sz]ed|authenticat|registry|docker://|https?://`)

// EventDetail is what may be shown of an event's message. A kubelet event
// of a failed pull (reason Failed, or a pull waiting reason, with a
// message that speaks of a pull) and a FailedCreatePodSandBox event that
// speaks of a pull, a manifest, a registry or its authentication quote
// the registry's answer: they give its kind (PullErrorKind) and, when pod
// and namespace are known, the command that shows the full answer.
// Otherwise it is the message.
func EventDetail(reason, message, pod, namespace string) string {
	var kind string
	switch {
	// The kubelet's InspectFailed event quotes the image reference: one it
	// rejected (pkg/kubelet/images/image_manager.go, "Failed to apply
	// default image tag %q: %v") can hold anything, and an inspect error
	// quotes the runtime's answer. A fixed text for both.
	case strings.HasPrefix(message, "Failed to apply default image tag"):
		kind = PullDetail("InvalidImageName", message)
	case reason == "InspectFailed":
		kind = "the image cannot be inspected"
	case strings.Contains(strings.ToLower(message), "pull") && (reason == "Failed" || IsImagePullReason(reason)):
		kind = PullErrorKind(message)
	case reason == "FailedCreatePodSandBox" && sandboxPullWording.MatchString(message):
		kind = "the pod sandbox image cannot be pulled (" + PullErrorKind(message) + ")"
	default:
		return message
	}
	if cmd := PodDescribeCommand(pod, namespace); cmd != "" {
		kind += "; the full answer: " + cmd
	}
	return kind
}

// PodDescribeCommand shows a pod's full status and events, where the
// kubelet's answer is ("" unless both the pod and its namespace are known).
func PodDescribeCommand(pod, namespace string) string {
	if pod == "" || namespace == "" {
		return ""
	}
	return "oc describe pod " + pod + " -n " + namespace
}
