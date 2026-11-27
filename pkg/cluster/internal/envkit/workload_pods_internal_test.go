package envkit

import (
	"encoding/json"
	"testing"
)

// A pull that the waiting hook waits on is left out of the ranking before
// any pod is chosen: another pod's terminal issue shows, whichever pod the
// list names first. Without the hook, the first terminal issue wins (the
// pull, when its pod comes first), which is what the hook prevents.
func TestRankPodIssues_AWaitedPullHidesNoOtherPodsIssue(t *testing.T) {
	pod := func(raw string) podItem {
		var p podItem
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	pulling := pod(`{"spec":{"containers":[{"name":"main","image":"r/x@sha256:a"}]},"status":{"containerStatuses":[{"name":"main","image":"r/x@sha256:a","state":{"waiting":{"reason":"ImagePullBackOff","message":"manifest unknown"}}}]}}`)
	crashing := pod(`{"spec":{"containers":[{"name":"main","image":"r/x@sha256:a"}]},"status":{"containerStatuses":[{"name":"main","image":"r/x@sha256:a","state":{"waiting":{"reason":"CrashLoopBackOff","message":"back-off"}}}]}}`)
	waits := func(_ PodView, issue PodIssue) bool { return issue.Reason == "ImagePullBackOff" }
	for _, order := range [][]podItem{{pulling, crashing}, {crashing, pulling}} {
		if got := rankPodIssues(order, nil, waits); got.Reason != "CrashLoopBackOff" || got.Container != "main" {
			t.Errorf("order %s first: got %+v", order[0].Status.ContainerStatuses[0].State.Waiting.Reason, got)
		}
	}
	if got := rankPodIssues([]podItem{pulling, crashing}, nil, nil); got.Reason != "ImagePullBackOff" {
		t.Errorf("without the hook: got %+v", got)
	}
	// Only the pull: nothing is ranked.
	if got := rankPodIssues([]podItem{pulling}, nil, waits); got.Reason != "" {
		t.Errorf("only a waited pull: got %+v", got)
	}
	// keep leaves a pod out before anything else.
	if got := rankPodIssues([]podItem{crashing}, func(PodView) bool { return false }, nil); got.Reason != "" {
		t.Errorf("kept out: got %+v", got)
	}
}

// A pod's pull start is the latest of its creation, its start and the end
// of each finished init container.
func TestPodView_PullStart(t *testing.T) {
	var p podItem
	if err := json.Unmarshal([]byte(`{"metadata":{"creationTimestamp":"2026-11-27T10:00:00Z"},"spec":{"nodeName":"n1"},
		"status":{"startTime":"2026-11-27T10:00:05Z","initContainerStatuses":[{"name":"storage-initializer","state":{"terminated":{"finishedAt":"2026-11-27T10:04:00Z"}}}]}}`), &p); err != nil {
		t.Fatal(err)
	}
	v := p.view()
	if got := v.PullStart.UTC().Format("15:04:05"); got != "10:04:00" || v.Node != "n1" {
		t.Errorf("got %s on %q", got, v.Node)
	}
}
