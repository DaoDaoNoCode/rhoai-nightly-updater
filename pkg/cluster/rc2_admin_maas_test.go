package cluster

import (
	"testing"
)

// rc.2 A3: a model published on the MaaS tab carries the reason Delete model
// refuses with, in the words of the teardown's refusal.
func TestModelItems_PublishedOnTheMaaSTabBlocksDelete(t *testing.T) {
	mc := publishedMaaSCluster(t)
	items := toolModelItems(t, mc)
	want := "qwen35-0-8b in proj is published to Models as a Service. Unpublish it on the MaaS tab first."
	if len(items) != 1 || items[0].TeardownBlockedReason != want {
		t.Fatalf("models status = %+v, want the reason %q", items, want)
	}
}

// A model set up through MaaS only is unpublished by its own teardown: no reason.
func TestModelItems_MaaSOnlyModelCanBeDeleted(t *testing.T) {
	mc := maasOnlyModel(t)
	items := toolModelItems(t, mc)
	if len(items) != 1 || !items[0].MaaSOnlySetup || items[0].TeardownBlockedReason != "" {
		t.Fatalf("models status = %+v", items)
	}
}
