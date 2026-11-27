package record

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
	"github.com/juntwang/rhoai-nightly-updater/pkg/types"
)

// Project recipe run records (the non-admin design, section 5.4 and Q7):
// the last project recipe run of each project, under its own key
// ProjectRecipeRunKey(<namespace UID>) of the operation ConfigMap, next to
// the project's lock. Each is at most MaxProjectRecipeRunBytes; at most
// MaxProjectRecipeRuns are kept. A run that starts (SaveProjectRecipeRun
// with replace) prunes, in the same write, the records older than
// ProjectRecipeRunMaxAge, those whose project is gone (its namespace, read
// with the facts client, missing or of another UID), and those it cannot
// parse; then, beyond the cap, the oldest that do not run. A record runs
// only while a live project lock of its own operation and process (its
// operation and boot IDs) is there: a record that says running without
// one was interrupted, and counts as ended. So the records
// take at most 256 KiB of the ConfigMap's 1 MiB. They hold no token.

// ProjectRecipeRunPrefix starts the key of every project recipe run record.
const ProjectRecipeRunPrefix = "recipeRun.p."

// ProjectRecipeRunKey is the key of the record of the project with this
// namespace UID.
func ProjectRecipeRunKey(uid string) string { return ProjectRecipeRunPrefix + uid }

// The bounds of the project recipe run records.
const (
	MaxProjectRecipeRunBytes = 8 << 10
	MaxProjectRecipeRuns     = 32
	ProjectRecipeRunMaxAge   = 7 * 24 * time.Hour
)

// ErrProjectRecipeRunsFull: MaxProjectRecipeRuns records of runs that run
// are kept, so no other run may start.
var ErrProjectRecipeRunsFull = errors.New("the updater keeps the records of at most 32 project recipe runs, and that many are running")

// projectRunUID is the namespace UID of a project recipe run key.
func projectRunUID(key string) (string, bool) {
	uid, ok := strings.CutPrefix(key, ProjectRecipeRunPrefix)
	return uid, ok && uid != ""
}

// SaveProjectRecipeRun records run (a project recipe run: its
// ProjectRecipe names the project's UID) under its project's key. With
// replace it is written whatever the key holds (a run, or an attempt of
// one, that starts under the project's lock), and the other records are
// pruned and capped (see above); otherwise only while the key holds this
// very attempt (ErrRecipeRunReplaced), as SaveRecipeRun. The write is
// conditional on the ConfigMap's resourceVersion and retried on a
// conflict. Step messages are shortened until the run fits
// MaxProjectRecipeRunBytes.
func SaveProjectRecipeRun(c *kube.Client, run *types.RecipeRun, replace bool) error {
	if run.ProjectRecipe == nil || run.ProjectRecipe.ProjectUID == "" {
		return errors.New("save the project recipe run: the run names no project UID")
	}
	key := ProjectRecipeRunKey(run.ProjectRecipe.ProjectUID)
	value, err := encodeRecipeRunWithin(run, MaxProjectRecipeRunBytes)
	if err != nil {
		return err
	}
	// Whether a recorded project exists, asked once per save (a conflict
	// retries the write, not the reads).
	exists := map[string]bool{}
	err = operationWriter.do(c.Context(), func() error {
		return updateOperationRecord(c, func(rec *OperationRecord) (map[string]any, error) {
			current, err := projectRecipeRunOf(rec, key)
			if err != nil && !replace {
				return nil, err
			}
			if !replace && current != nil && (current.ID != run.ID || current.OperationID != run.OperationID || current.BootID != run.BootID) {
				return nil, ErrRecipeRunReplaced
			}
			data := map[string]any{key: value}
			if !replace {
				return data, nil
			}
			pruned, err := prunableProjectRuns(c, rec, key, kube.Clock().Now(), exists)
			if err != nil {
				return nil, err
			}
			for _, k := range pruned {
				data[k] = nil
			}
			return data, nil
		})
	})
	switch {
	case err == nil, errors.Is(err, ErrRecipeRunReplaced), errors.Is(err, ErrProjectRecipeRunsFull):
		return err
	}
	return fmt.Errorf("save the project recipe run: %w", err)
}

// prunableProjectRuns are the records of rec, other than keep's, that a
// run starting now removes (sorted): unreadable ones, those older than
// ProjectRecipeRunMaxAge (their newest start, resume or end), those whose
// project is gone, and beyond MaxProjectRecipeRuns (keep's included) the
// oldest that do not run. A project that cannot be read is kept (a failed
// read never removes a record). ErrProjectRecipeRunsFull when the cap is
// still exceeded by runs that run.
func prunableProjectRuns(c *kube.Client, rec *OperationRecord, keep string, now time.Time, exists map[string]bool) ([]string, error) {
	type entry struct {
		key     string
		last    time.Time
		running bool
	}
	var pruned []string
	var kept []entry
	keys := make([]string, 0, len(rec.values))
	for key := range rec.values {
		if _, ok := projectRunUID(key); ok && key != keep {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	for _, key := range keys {
		run, err := projectRecipeRunOf(rec, key)
		if err != nil || run == nil || run.ProjectRecipe == nil {
			pruned = append(pruned, key)
			continue
		}
		last := runLastTime(run)
		if now.Sub(last) > ProjectRecipeRunMaxAge {
			pruned = append(pruned, key)
			continue
		}
		uid, _ := projectRunUID(key)
		live, seen := exists[key]
		if !seen {
			ok, err := ProjectExists(c, RecordOwner{Project: run.ProjectRecipe.Project, ProjectUID: uid})
			if err != nil {
				slog.Debug("cannot read whether a project recipe run's project exists; its record is kept", "project", run.ProjectRecipe.Project, "error", err)
				ok = true
			}
			live, exists[key] = ok, ok
		}
		if !live {
			pruned = append(pruned, key)
			continue
		}
		kept = append(kept, entry{key: key, last: last, running: runsNow(rec, uid, run, now)})
	}
	// The cap counts keep's record too.
	over := len(kept) + 1 - MaxProjectRecipeRuns
	if over > 0 {
		sort.SliceStable(kept, func(i, j int) bool { return kept[i].last.Before(kept[j].last) })
		for _, e := range kept {
			if over == 0 {
				break
			}
			if e.running {
				continue
			}
			pruned = append(pruned, e.key)
			over--
		}
		if over > 0 {
			return nil, ErrProjectRecipeRunsFull
		}
	}
	sort.Strings(pruned)
	return pruned, nil
}

// runsNow: run says running and the project's lock is live and held by its
// operation in its process.
func runsNow(rec *OperationRecord, uid string, run *types.RecipeRun, now time.Time) bool {
	l := rec.ProjectLocks[uid]
	return run.State == types.RecipeRunRunning && l != nil && LeaseLive(l, now, LockTTL) && l.ID == run.OperationID && l.BootID == run.BootID
}

// runLastTime is the newest of a run's start, resume and end; the zero
// time when none can be read (so it counts as old).
func runLastTime(run *types.RecipeRun) time.Time {
	var last time.Time
	for _, s := range []string{run.StartedAt, run.ResumedAt, run.FinishedAt} {
		if t, err := time.Parse(time.RFC3339, s); err == nil && t.After(last) {
			last = t
		}
	}
	return last
}

// ReadProjectRecipeRun returns the recorded project recipe run of the
// project with this namespace UID, nil when none is recorded. A record
// that cannot be parsed is an error.
func ReadProjectRecipeRun(c *kube.Client, uid string) (*types.RecipeRun, error) {
	rec, err := ReadOperationRecord(c)
	if err != nil {
		return nil, err
	}
	return projectRecipeRunOf(rec, ProjectRecipeRunKey(uid))
}

func projectRecipeRunOf(rec *OperationRecord, key string) (*types.RecipeRun, error) {
	raw := rec.Value(key)
	if raw == "" {
		return nil, nil
	}
	var run types.RecipeRun
	if err := json.Unmarshal([]byte(raw), &run); err != nil {
		return nil, fmt.Errorf("parse the project recipe run record: %w", err)
	}
	return &run, nil
}
