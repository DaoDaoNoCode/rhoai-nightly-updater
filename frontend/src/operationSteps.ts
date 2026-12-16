import type { ReactNode } from "react";

/** Operator operations that stream progress from the backend. */
export type OperationKind =
  | "update"
  | "reinstall_stable"
  | "reinstall_nightly"
  | "refresh";

/** Reconciliation tracking groups both reinstall kinds together. */
export type ReconcileKind = "update" | "refresh" | "reinstall";

export function reconcileKindFor(kind: OperationKind): ReconcileKind {
  return kind === "reinstall_stable" || kind === "reinstall_nightly" ? "reinstall" : kind;
}

export interface PipelineStepDef {
  id: string;
  label: string;
  /** Text, or text with a link (a recipe's blocked step links the page that fixes it). */
  description: ReactNode;
  /** How the preview draws it (default pending): a recipe's plan marks what is set up or blocked. */
  variant?: "pending" | "success" | "danger" | "default";
}

// Pipeline step definitions. They mirror the order and the step ids that
// pkg/cluster/internal/operator/operations.go emits (UpdateStreamWithOptions,
// ReinstallStreamWithOptions, RefreshStreamWithOptions), so the
// confirmation dialogs and the progress view describe what really runs.

const UPDATE_STEPS: PipelineStepDef[] = [
  { id: "validate_prerequisites", label: "Check prerequisites", description: "Pull secret, image mirror and OperatorGroup; verify the image in a temporary catalog; refuse an older build" },
  { id: "save_snapshot", label: "Save snapshot", description: "Record the current deployments to show what changed afterwards" },
  { id: "apply_catalog_source", label: "Replace the nightly catalog", description: "Remove the Subscription (the operator keeps running) and point the nightly CatalogSource at the new image" },
  { id: "wait_catalog_ready", label: "Wait for the catalog", description: "The catalog pod pulls the image and starts serving it" },
  { id: "detect_channel", label: "Detect the channel", description: "Pick the channel that carries this build" },
  { id: "delete_csv", label: "Remove the old operator version", description: "Delete the old CSV and InstallPlan so OLM installs the new build" },
  { id: "apply_subscription", label: "Create the Subscription", description: "Same settings as before (config, approval mode), new catalog and channel" },
  { id: "verify_installplan", label: "Wait for the operator install", description: "OLM installs the new CSV; this usually takes a few minutes (the tool waits up to 8)" },
];

/**
 * Update when Argo CD manages the catalog or Subscription (pkg/cluster
 * updateUnderGitOps): the same step ids, but the catalog stays as Git sets
 * it and nothing Argo CD manages is deleted for longer than one request.
 */
export const GITOPS_UPDATE_STEPS: PipelineStepDef[] = UPDATE_STEPS.map((step) => {
  const description: Record<string, string> = {
    validate_prerequisites: "Pull secret, image mirror and OperatorGroup; verify that the catalog's image has the channel Git sets; refuse an older build",
    apply_catalog_source: "Leave the nightly CatalogSource as Git sets it; the Subscription stays",
    wait_catalog_ready: "Wait until the catalog lists this build (OLM may still be replacing the catalog pod after a change in Git). Stops if the image changes meanwhile",
    detect_channel: "Keep the channel Git sets",
    delete_csv: "Delete the old CSV and InstallPlan so OLM installs the build the catalog serves",
    apply_subscription: "Delete and at once recreate the Subscription with Git's settings and Argo CD's tracking",
  };
  const label: Record<string, string> = {
    apply_catalog_source: "Keep the nightly catalog",
    apply_subscription: "Recreate the Subscription",
  };
  return description[step.id] ? { ...step, label: label[step.id] ?? step.label, description: description[step.id] } : step;
});

const REINSTALL_COMMON_STEPS: PipelineStepDef[] = [
  { id: "save_snapshot", label: "Save snapshot", description: "Record the current deployments to show what changed afterwards" },
  { id: "delete_catalog_source", label: "Remove the nightly catalog", description: "Delete the nightly CatalogSource, if there is one" },
  { id: "delete_subscription", label: "Remove the Subscription", description: "Delete the operator Subscription" },
  { id: "delete_csv", label: "Remove the operator", description: "Delete the installed CSV; OLM removes the operator Deployment" },
  { id: "cleanup_webhooks", label: "Remove dead webhooks", description: "Remove webhook configurations whose service or operator no longer exists" },
  { id: "patch_crds", label: "Check CRD conversions", description: "Switch DSC/DSCI conversion to None only if no operator serves it any more" },
  { id: "wait_propagation", label: "Wait for cleanup", description: "Give the API server time to finish the deletions" },
];

const REINSTALL_STABLE_STEPS: PipelineStepDef[] = [
  { id: "validate_target", label: "Check the target", description: "Find the stable release in the cluster catalog and compare it with the installed version" },
  ...REINSTALL_COMMON_STEPS,
  { id: "create_subscription", label: "Create the Subscription", description: "Subscribe to the stable channel with the previous settings" },
  { id: "verify_installplan", label: "Wait for the operator install", description: "OLM installs the stable CSV; this usually takes a few minutes" },
];

const REINSTALL_NIGHTLY_STEPS: PipelineStepDef[] = [
  { id: "validate_target", label: "Check the target", description: "Verify the image in a temporary catalog and compare it with the installed version" },
  ...REINSTALL_COMMON_STEPS,
  { id: "create_catalog_source", label: "Create the nightly catalog", description: "Point the nightly CatalogSource at the selected image" },
  { id: "wait_catalog_ready", label: "Wait for the catalog", description: "The catalog pod pulls the image and starts serving it" },
  { id: "detect_channel", label: "Detect the channel", description: "Pick the channel that carries this build" },
  { id: "create_subscription", label: "Create the Subscription", description: "Subscribe to the nightly catalog with the previous settings" },
  { id: "verify_installplan", label: "Wait for the operator install", description: "OLM installs the new CSV; this usually takes a few minutes" },
];

const REFRESH_STEPS: PipelineStepDef[] = [
  { id: "verify_csv", label: "Check the operator", description: "Find the installed CSV" },
  { id: "save_snapshot", label: "Save snapshot", description: "Record the current deployments to show what changed afterwards" },
  { id: "get_subscription", label: "Read the Subscription", description: "Keep its catalog, channel, config and approval mode" },
  { id: "delete_subscription", label: "Remove the Subscription", description: "The operator keeps running meanwhile" },
  { id: "delete_csv", label: "Remove the operator", description: "Delete the installed CSV" },
  { id: "wait_cleanup", label: "Wait for cleanup", description: "Wait until the CSV is gone" },
  { id: "recreate_subscription", label: "Recreate the Subscription", description: "Same catalog, channel and settings as before" },
  { id: "verify_installplan", label: "Wait for the operator install", description: "OLM installs the same version again" },
];

/**
 * Shown after the regular steps when the backend undoes a failed attempt
 * (pkg/cluster/internal/operator/operator_recovery.go RestoreStepName).
 */
export const RESTORE_STEP: PipelineStepDef = {
  id: "restore_previous_operator",
  label: "Restore the previous state",
  description: "Undo this attempt's changes after the failure",
};

/**
 * steps with the Subscription named ("Remove Subscription rhoai-operator-dev")
 * when the status knows its name: the operations keep the name RHOAI's
 * Subscription has, which need not be rhods-operator. Unchanged without one.
 */
export function withSubscriptionName(steps: PipelineStepDef[], name: string | undefined): PipelineStepDef[] {
  if (!name) return steps;
  const named = (text: string) => text.replace(/\bthe (operator )?Subscription\b/, () => `Subscription ${name}`);
  return steps.map((s) => ({ ...s, label: named(s.label), description: typeof s.description === "string" ? named(s.description) : s.description }));
}

/** Map operation type to its step definitions. */
export const STEP_SETS: Record<OperationKind, PipelineStepDef[]> = {
  update: UPDATE_STEPS,
  reinstall_stable: REINSTALL_STABLE_STEPS,
  reinstall_nightly: REINSTALL_NIGHTLY_STEPS,
  refresh: REFRESH_STEPS,
};

/** Map operation type to a human-readable pipeline title. */
export const PIPELINE_TITLES: Record<OperationKind, string> = {
  update: "Update",
  reinstall_stable: "Install a different build (GA release)",
  reinstall_nightly: "Install a different build (nightly)",
  refresh: "Re-deploy operator",
};

/** Short operation names for status messages. */
export const OPERATION_NAMES: Record<OperationKind, string> = {
  update: "Update",
  reinstall_stable: "Install a different build (GA release)",
  reinstall_nightly: "Install a different build (nightly)",
  refresh: "Operator re-deploy",
};

export function stepLabel(kind: OperationKind, stepId: string): string {
  if (stepId === RESTORE_STEP.id) return RESTORE_STEP.label;
  return STEP_SETS[kind].find((s) => s.id === stepId)?.label ?? stepId.replace(/_/g, " ");
}

/**
 * The streamed operation kind of a backend operation (GET /api/operation
 * `type`, pkg/api operationTypes), or null for operations without steps
 * (Dashboard Dev deploys, test resources, fixes...). A reinstall's target is
 * "stable" or "nightly <image>" / "custom <image>" (HandleReinstallStream).
 */
export function operationKindForServerType(type: string, target?: string): OperationKind | null {
  switch (type) {
    case "update":
      return "update";
    case "refresh":
      return "refresh";
    case "reinstall":
      return target?.startsWith("stable") ? "reinstall_stable" : "reinstall_nightly";
    default:
      return null;
  }
}

/** The server type of a recipe run (pkg/api operationTypes "/api/recipes/run" and resume). */
export const RECIPE_OPERATION_TYPE = "recipe";

/**
 * A recipe run's target, "<recipe>: step k of n (<title>)" (pkg/api
 * recipeTarget), as its recipe name and "step 4 of 8, Pipeline server";
 * null for another target.
 */
export function recipeTarget(target?: string): { recipe: string; step: string } | null {
  const m = /^(.+): step (\d+) of (\d+)(?: \((.+)\))?$/.exec(target ?? "");
  if (!m) return null;
  return { recipe: m[1], step: `step ${m[2]} of ${m[3]}${m[4] ? `, ${m[4]}` : ""}` };
}
