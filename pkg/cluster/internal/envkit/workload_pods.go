package envkit

import (
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/rhoai"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// PodIssue is the most relevant reason a workload's pods are not ready.
// For a container's waiting reason, Container, Init and Image name that
// container (an init container when Init) and its image.
type PodIssue struct {
	Reason    string
	Message   string
	Terminal  bool
	Container string
	Init      bool
	Image     string
	// Pod and Namespace name the pod, for the command that shows a
	// failed pull's full answer (ApplyPodIssue).
	Pod, Namespace string
}

// terminalWaitingReasons are kubelet container waiting reasons that do not
// clear without a change (image, config or crash fix). ErrImagePull is not
// included: kubelet retries it and moves to ImagePullBackOff when it persists.
var terminalWaitingReasons = map[string]bool{
	"ImagePullBackOff":           true,
	"InvalidImageName":           true,
	"ErrImageNeverPull":          true,
	"CrashLoopBackOff":           true,
	"CreateContainerConfigError": true,
	"CreateContainerError":       true,
	"RunContainerError":          true,
}

// InspectPods returns why the pods matching selector are not ready, preferring
// terminal reasons. An empty Reason means nothing specific was found. When
// wantImage is set, only pods with a container running that image count.
func InspectPods(c *kube.Client, namespace, selector, wantImage string) (PodIssue, error) {
	var keep func(PodView) bool
	if wantImage != "" {
		keep = func(p PodView) bool {
			for _, image := range p.Images {
				if image == wantImage {
					return true
				}
			}
			return false
		}
	}
	return InspectPodsBy(c, namespace, selector, keep, nil)
}

// PodView is a pod as an InspectPodsBy hook sees it: its node, the images
// of its containers by name (its spec), and the earliest time its current
// image pulls can have started: the latest of its creation, its start and
// the end of each init container that finished (a container's waiting
// state has no time of its own; zero when none is known).
type PodView struct {
	Node      string
	Images    map[string]string
	PullStart time.Time
}

// InspectPodsBy is InspectPods for the pods keep accepts (nil: every
// pod). Each container's failing image pull (ErrImagePull,
// ImagePullBackOff) is given to waiting first (nil: none is): one that
// waiting says is still to be waited on is left out of the ranking, so it
// hides no other container's or pod's issue.
func InspectPodsBy(c *kube.Client, namespace, selector string, keep func(PodView) bool, waiting func(PodView, PodIssue) bool) (PodIssue, error) {
	var items []podItem
	if err := c.ListInto(rhoai.NamespacedPath("v1", "pods", namespace, "")+"?labelSelector="+url.QueryEscape(selector), &items); err != nil {
		if kube.IsDecodeError(err) {
			return PodIssue{}, fmt.Errorf("parse pod list: %w", err)
		}
		return PodIssue{}, err
	}
	return rankPodIssues(items, keep, waiting), nil
}

// podItem is a pod as InspectPodsBy reads it.
type podItem struct {
	Metadata kube.ObjectMeta `json:"metadata"`
	Spec     struct {
		NodeName   string `json:"nodeName"`
		Containers []struct {
			Name  string `json:"name"`
			Image string `json:"image"`
		} `json:"containers"`
	} `json:"spec"`
	Status struct {
		StartTime  string `json:"startTime"`
		Conditions []struct {
			Type    string `json:"type"`
			Status  string `json:"status"`
			Reason  string `json:"reason"`
			Message string `json:"message"`
		} `json:"conditions"`
		InitContainerStatuses []containerStatus `json:"initContainerStatuses"`
		ContainerStatuses     []containerStatus `json:"containerStatuses"`
	} `json:"status"`
}

// view is what InspectPodsBy's hooks see of the pod.
func (pod podItem) view() PodView {
	v := PodView{Node: pod.Spec.NodeName, Images: map[string]string{}}
	for _, ctr := range pod.Spec.Containers {
		v.Images[ctr.Name] = ctr.Image
	}
	times := []string{pod.Metadata.CreationTimestamp, pod.Status.StartTime}
	for _, cs := range pod.Status.InitContainerStatuses {
		if t := cs.State.Terminated; t != nil {
			times = append(times, t.FinishedAt)
		}
	}
	for _, raw := range times {
		if t, err := time.Parse(time.RFC3339, raw); err == nil && t.After(v.PullStart) {
			v.PullStart = t
		}
	}
	return v
}

// rankPodIssues is InspectPodsBy's choice among the listed pods: the first
// terminal issue, else the first issue.
func rankPodIssues(items []podItem, keep func(PodView) bool, waiting func(PodView, PodIssue) bool) PodIssue {
	var best PodIssue
	consider := func(p PodIssue) {
		if p.Reason == "" {
			return
		}
		if best.Reason == "" || (p.Terminal && !best.Terminal) {
			best = p
		}
	}
	for _, pod := range items {
		if pod.Metadata.Terminating() {
			continue
		}
		view := pod.view()
		if keep != nil && !keep(view) {
			continue
		}
		for _, cond := range pod.Status.Conditions {
			if cond.Type == "PodScheduled" && cond.Status == "False" {
				consider(PodIssue{Reason: kube.FirstNonEmpty(cond.Reason, "Unschedulable"), Message: cond.Message})
			}
		}
		statuses := append(append([]containerStatus{}, pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...)
		for i, cs := range statuses {
			if w := cs.State.Waiting; w != nil && w.Reason != "" {
				msg := w.Message
				if t := cs.LastState.Terminated; t != nil && w.Reason == "CrashLoopBackOff" {
					msg = strings.TrimSpace(fmt.Sprintf("%s (last exit: %s, code %d)", msg, t.Reason, t.ExitCode))
				}
				issue := PodIssue{Reason: w.Reason, Message: msg, Terminal: terminalWaitingReasons[w.Reason], Container: cs.Name, Init: i < len(pod.Status.InitContainerStatuses), Image: cs.Image, Pod: pod.Metadata.Name, Namespace: pod.Metadata.Namespace}
				if waiting != nil && (w.Reason == "ErrImagePull" || w.Reason == "ImagePullBackOff") && waiting(view, issue) {
					continue
				}
				consider(issue)
			}
		}
	}
	return best
}

type containerStatus struct {
	Name  string `json:"name"`
	Image string `json:"image"`
	State struct {
		Waiting *struct {
			Reason  string `json:"reason"`
			Message string `json:"message"`
		} `json:"waiting"`
		Terminated *struct {
			FinishedAt string `json:"finishedAt"`
		} `json:"terminated"`
	} `json:"state"`
	LastState struct {
		Terminated *struct {
			Reason   string `json:"reason"`
			ExitCode int    `json:"exitCode"`
		} `json:"terminated"`
	} `json:"lastState"`
}

// ApplyPodIssue copies a pod issue into a resource state.
func ApplyPodIssue(state *types.ResourceState, issue PodIssue) {
	if issue.Reason == "" {
		return
	}
	state.WaitingReason = issue.Reason
	state.TerminalError = issue.Terminal
	state.Message = issue.Words()
}

// Words is what may be shown of the issue ("" without a reason): the
// reason and the message, but for a failed pull the reason, the kind of
// error, the image and the command that shows the kubelet's full answer,
// never the kubelet's message: a registry error can carry a signed URL
// (rhoai.PullFailureNote).
func (i PodIssue) Words() string {
	switch {
	case i.Reason == "":
		return ""
	case rhoai.IsImagePullReason(i.Reason):
		return rhoai.PullFailureNote(i.Reason, i.Message, i.Image, i.Pod, i.Namespace)
	case i.Message != "":
		return i.Reason + ": " + kube.TruncateText(i.Message, 300)
	}
	return i.Reason
}
