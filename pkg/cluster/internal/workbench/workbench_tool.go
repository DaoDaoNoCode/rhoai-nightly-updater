package workbench

import (
	"fmt"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
)

// ToolNotebook reports whether project has the workbench (found), whether
// this tool's record owns it (by its UID), whether it is being deleted and
// its UID,
// with the reads its setup and teardown make (the Notebook with c, the
// signed-in user's client; the record with c's bookkeeper). For a project
// recipe's step (internal/recipe).
func ToolNotebook(c *kube.Client, project string) (found, owned, terminating bool, uid string, err error) {
	nb, found, err := readNotebook(c, project)
	if err != nil || !found {
		return false, false, false, "", err
	}
	rec, err := ReadRecord(c)
	if err != nil {
		return true, false, false, "", fmt.Errorf("read this tool's record of workbenches: %w", err)
	}
	return true, rec.OwnsNotebook(nb.Metadata), nb.Metadata.Terminating(), nb.Metadata.UID, nil
}
