package rhoai

import (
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
	default:
		return "pull error"
	}
}

// IsImagePullReason reports a kubelet waiting reason of an image that
// cannot be pulled.
func IsImagePullReason(reason string) bool {
	switch reason {
	case "ErrImagePull", "ImagePullBackOff", "InvalidImageName", "ErrImageNeverPull":
		return true
	}
	return false
}

// PullDetail is what may be shown of a failed pull's message: its kind
// (PullErrorKind), or for InvalidImageName and ErrImageNeverPull, where the
// node asked no registry and the message names the image reference, the
// message itself.
func PullDetail(reason, message string) string {
	switch {
	case reason == "InvalidImageName" || reason == "ErrImageNeverPull":
		return kube.TruncateText(message, 300)
	case strings.HasPrefix(message, "Back-off pulling image "):
		// The kubelet's back-off names only the image (kuberuntime's
		// ErrImagePullBackOff message), no registry answer.
		return kube.TruncateText(message, 300)
	}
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

// PodDescribeCommand shows a pod's full status and events, where the
// kubelet's answer is ("" unless both the pod and its namespace are known).
func PodDescribeCommand(pod, namespace string) string {
	if pod == "" || namespace == "" {
		return ""
	}
	return "oc describe pod " + pod + " -n " + namespace
}
