package types

// Project recipes (the non-admin design, section 1, row "Project recipe";
// build step B7): one run of project steps in an existing data science
// project, by a signed-in user, or by a cluster-admin acting in the
// project. Each step is a project action of the Environment page (project
// S3 storage, its pipeline server, the workbench, a catalog model, the
// playground, the MLflow samples); cluster steps (install, the
// DataScienceCluster, project creation, Kueue, MaaS, shared S3, MLflow
// setup, the model registry, the inference gateway) belong to environment
// recipes, which only cluster-admins run.

// ProjectRecipe is what a project recipe run does, as recorded.
type ProjectRecipe struct {
	// Project is the data science project the run acts in.
	Project string `json:"project"`
	// ProjectUID is the project's namespace UID when the run started: the
	// key of its lock and of its record.
	ProjectUID string `json:"projectUid"`
	// Steps are the run's steps by ID, in run order.
	Steps []string `json:"steps"`
	// Model is the catalog model of the model step ("" is the catalog's
	// default).
	Model string `json:"model,omitempty"`
	// Cleanup: the run removes what an earlier run of the project created
	// (CleanupOf, that run's ID): each step is a part's removal. Samples
	// are the MLflow samples the earlier run added.
	Cleanup   bool     `json:"cleanup,omitempty"`
	CleanupOf string   `json:"cleanupOf,omitempty"`
	Samples   []string `json:"samples,omitempty"`
	// SampleIdentities are, for a Clean up, the identities of Samples as
	// the earlier run added them (sample ID to SampleStatus Identity): a
	// sample is removed only while it is still that one. A sample without
	// one (a run recorded before 5.0.0-alpha.4, or an MLflow that does not
	// tell) is left unchanged, saying so.
	SampleIdentities map[string]string `json:"sampleIdentities,omitempty"`
	// Parts are, for a Clean up, the parts the earlier run created, each
	// with the UID of the object it made: a part is removed only while
	// that very object is there.
	Parts []RecipeCreatedPart `json:"parts,omitempty"`
	// ConfirmWorkbenches, for a Clean up, are the workbenches (name to the
	// UID reviewed) the user confirmed taking the pipeline server's
	// dashboard connection off, as the pipeline server's Delete asks.
	ConfirmWorkbenches map[string]string `json:"confirmWorkbenches,omitempty"`
}

// ProjectRecipeRequest is the body of POST /api/recipes/project/run.
type ProjectRecipeRequest struct {
	Project string   `json:"project"`
	Steps   []string `json:"steps"`
	Model   string   `json:"model,omitempty"`
}

// ProjectRecipeRunRequest names the recorded run of a project: the body of
// POST /api/recipes/project/{resume,stop,cleanup}. Stop needs no RunID.
type ProjectRecipeRunRequest struct {
	Project string `json:"project"`
	RunID   string `json:"runId,omitempty"`
	// ConfirmWorkbenches (Clean up): as ProjectRecipe.ConfirmWorkbenches.
	ConfirmWorkbenches map[string]string `json:"confirmWorkbenches,omitempty"`
	// Preview (Clean up): change nothing, answer what Clean up would
	// leave unchanged (ProjectRecipeCleanupPreview).
	Preview bool `json:"preview,omitempty"`
	// ConfirmRemove (Clean up): the steps the user reviewed as removed
	// (the preview's Remove; [] when it removed nothing). When set, Clean
	// up refuses, and its steps stop, before removing a part of any other
	// step. Absent (nil): an earlier client; no such check. Kept in memory
	// for this Clean up only, never in the run's record.
	ConfirmRemove []string `json:"confirmRemove,omitempty"`
}

// ProjectRecipeCleanupPreview answers a Clean up's preview: the parts it
// removes (step IDs), and those it leaves unchanged with why (gone, or
// not the object the run created). A step can be in both: the MLflow
// samples step removes the samples that are still the ones the run added
// (Remove) and leaves the others, saying which and why (Unchanged).
type ProjectRecipeCleanupPreview struct {
	Remove    []string          `json:"remove"`
	Unchanged map[string]string `json:"unchanged,omitempty"`
	// Unresolved are the steps whose part the run may have made (a create
	// left pending) that cannot be checked now, with why: Clean up refuses
	// until they can.
	Unresolved map[string]string `json:"unresolved,omitempty"`
}

// ProjectRecipeStep is a step a project recipe offers: its ID, its title,
// the project action it runs (the capability that allows it), what it
// sets up in plain words, how long it usually takes and at most, and the
// steps whose parts it needs first (Needs, step IDs).
type ProjectRecipeStep struct {
	ID             string   `json:"id"`
	Title          string   `json:"title"`
	Action         string   `json:"action"`
	Description    string   `json:"description"`
	TypicalSeconds int      `json:"typicalSeconds"`
	MaxSeconds     int      `json:"maxSeconds"`
	Needs          []string `json:"needs,omitempty"`
}

// ProjectRecipeStatus is GET /api/recipes/project/run?project=: the
// project's last recorded project recipe run, and the steps a run offers.
type ProjectRecipeStatus struct {
	Project string `json:"project"`
	// Steps are the steps a run may choose, in run order.
	Steps []ProjectRecipeStep `json:"steps"`
	// Run is the last run in the project, nil when none is recorded. For
	// a user who did not start it and is not a cluster-admin its user is
	// left out.
	Run *RecipeRun `json:"run,omitempty"`
	// Running: the run runs, in this updater pod or (Remote) another one.
	Running bool `json:"running"`
	Remote  bool `json:"remote,omitempty"`
	// Interrupted: the record says running, and no updater pod runs it.
	Interrupted   bool   `json:"interrupted,omitempty"`
	StopRequested bool   `json:"stopRequested,omitempty"`
	Ending        string `json:"ending,omitempty"`
	// CancelRequested: the run's cancel was asked for in the updater pod
	// that runs it; the running step finishes or stops at its next safe
	// point, then the run ends.
	CancelRequested bool `json:"cancelRequested,omitempty"`
	// Progress is the latest progress of each running step, by step ID.
	Progress map[string]UpdateStepEvent `json:"progress,omitempty"`
	// CanControl: the signed-in user started the run or is a
	// cluster-admin, so they may Stop, Resume, Cancel and Clean up. Who
	// may not sees the steps' titles, states and error codes only.
	CanControl bool `json:"canControl"`
	// BlockedByOtherRun: the recorded run is another member's that
	// stopped, failed or created parts not cleaned up, so this user may
	// not start a run here (its owner or a cluster-admin resumes or
	// cleans it up first).
	BlockedByOtherRun bool `json:"blockedByOtherRun,omitempty"`
	// Cleanup are the parts Clean up removes (step IDs of what the run
	// created), none while it runs or when it created nothing.
	Cleanup []string `json:"cleanup,omitempty"`
}
