import React from "react";
import { Spinner } from "@patternfly/react-core";
import BanIcon from "@patternfly/react-icons/dist/esm/icons/ban-icon";
import LockIcon from "@patternfly/react-icons/dist/esm/icons/lock-icon";
import PendingIcon from "@patternfly/react-icons/dist/esm/icons/pending-icon";
import type { RecipeRunState, RecipeStepStatus, ResourceState } from "../../types";
import { StatusLabel, TagLabel } from "../StatusLabel";
import { isTerminating, terminalReason } from "./resourceRow";

/**
 * The Environment page's status vocabulary: one health status per
 * resource, the same words on every card, goal step and drawer. Who
 * created a resource is not a health: a server someone else made can be
 * Ready. Ownership is shown apart (NotManagedLabel) and only decides
 * whether this tool may change or delete it.
 * - not-set-up (grey): nothing of it exists.
 * - setting-up (blue, spinner): it is starting, or this page runs its setup.
 * - deleting (blue, spinner): it is being deleted.
 * - ready (green): it works.
 * - needs-attention (orange): it needs an action the tool offers (Repair,
 *   Migrate storage); the drawer says why.
 * - error (red): it cannot start without a change; the drawer says why.
 * - unknown (grey): its health is not reported.
 */
export type EnvStatus = "not-set-up" | "setting-up" | "deleting" | "ready" | "needs-attention" | "error" | "unknown";

export interface EnvStatusOptions {
  /** An action from this page is changing it now. */
  busy?: "setting-up" | "deleting" | null;
  /** It needs the user's action although its state reads fine (storage of an earlier version to migrate). */
  attention?: boolean;
}

/** The status of one resource. */
export function envStatus(state: ResourceState | undefined, { busy, attention }: EnvStatusOptions = {}): EnvStatus {
  if (busy) return busy;
  if (!state) return "not-set-up";
  if (isTerminating(state)) return "deleting";
  // Exists, but reports nothing this tool can read: unknown, never a failure.
  if (state.healthUnknown && !state.ready && !state.terminalError) return "unknown";
  if (attention) return "needs-attention";
  if (state.ready) return state.repairNeeded || state.warning ? "needs-attention" : "ready";
  if (!state.deployed) return "not-set-up";
  if (terminalReason(state)) return state.repairNeeded && state.managedByTool !== false ? "needs-attention" : "error";
  return "setting-up";
}

const TEXT: Record<EnvStatus, string> = {
  "not-set-up": "Not set up",
  "setting-up": "Setting up",
  deleting: "Deleting",
  ready: "Ready",
  "needs-attention": "Needs attention",
  error: "Error",
  unknown: "Unknown",
};

export const envStatusText = (status: EnvStatus) => TEXT[status];

/** The one status label of a resource; text replaces the status word (for example "Ready in juntao-test"). */
export const EnvStatusLabel: React.FC<{ status: EnvStatus; text?: string }> = ({ status, text }) => {
  switch (status) {
    case "not-set-up":
      return <StatusLabel status="neutral">{text ?? TEXT[status]}</StatusLabel>;
    case "setting-up":
    case "deleting":
      // The label's text names the state; the spinner only shows it moves.
      return <StatusLabel status="progress" icon={<Spinner isInline aria-hidden />}>{text ?? TEXT[status]}</StatusLabel>;
    case "ready":
      return <StatusLabel status="success">{text ?? TEXT[status]}</StatusLabel>;
    case "needs-attention":
      return <StatusLabel status="warning">{text ?? TEXT[status]}</StatusLabel>;
    case "error":
      return <StatusLabel status="danger">{text ?? TEXT[status]}</StatusLabel>;
    case "unknown":
      return <StatusLabel status="neutral">{text ?? TEXT[status]}</StatusLabel>;
  }
};

/**
 * Something with the tool's name exists but this tool did not create it
 * (the backend also says managedByTool false when nothing exists: that is
 * not shown).
 */
export function notManaged(state: ResourceState | undefined): boolean {
  return state?.managedByTool === false && (state.deployed || isTerminating(state) || !!state.setupBlockedReason);
}

/** Ownership, beside the status: an outline label, not a status color. */
export const NotManagedLabel: React.FC = () => <TagLabel icon={<LockIcon />}>Not managed by this tool</TagLabel>;

/** A resource that can be used: ready, whoever created it. */
export function usable(state: ResourceState | undefined): boolean {
  return !!state?.ready && !isTerminating(state);
}

/**
 * The run vocabulary: one word, colour and icon per state of a run or of
 * one of its steps, meant for every view of a run. The admin Recipes page
 * (RecipeRunCard: its run label and its steps) and the user Environment
 * page's project recipe card (ProjectRecipeCard: its run label and its
 * steps) use it. A resource's health uses EnvStatus instead: a step is
 * "Done", the part it set up is "Ready".
 * - waiting (grey, pending icon): not started yet; it will run.
 * - running (blue, spinner): running now.
 * - stopping (blue, spinner): running, and the run ends after it.
 * - cancelling (blue, spinner): running, its cancel was asked for; it ends at its next safe point.
 * - done (green): finished, and set up what it should.
 * - already-set-up (green): found what it sets up already there.
 * - skipped (grey): a clean-up step that removed nothing (its part gone already, or out of reach; its message says which).
 * - failed (red): ended with an error.
 * - stopped (orange): ended before its end, and needs the user (Resume or Clean up).
 * - interrupted (orange): the updater stopped while it ran.
 * - cancelled (grey, ban icon): the user cancelled it.
 * - not-run (grey): never started, and will not (the run ended first).
 * - will-not-run (grey): not started, and will not (a Stop or a cancel ends the run after the running step).
 */
export type RunStatus = "waiting" | "running" | "stopping" | "cancelling" | "done" | "already-set-up" | "skipped" | "failed" | "stopped" | "interrupted" | "cancelled" | "not-run" | "will-not-run";

const RUN_TEXT: Record<RunStatus, string> = {
  waiting: "Waiting",
  running: "Running",
  stopping: "Stopping",
  cancelling: "Cancelling",
  done: "Done",
  "already-set-up": "Already set up",
  skipped: "Skipped",
  failed: "Failed",
  stopped: "Stopped",
  interrupted: "Interrupted",
  cancelled: "Cancelled",
  "not-run": "Not run",
  "will-not-run": "Will not run",
};

export const runStatusText = (status: RunStatus) => RUN_TEXT[status];

/**
 * A step's status from its record: a step that never started reads "Not
 * run" once its run has ended (it will not run), "Will not run" while the
 * run goes on but ends after the running step (ending: a Stop or a cancel
 * was asked for), "Waiting" otherwise. A failed step whose errorCode is
 * "cancelled" (a project run's step its cancel stopped) reads "Cancelled",
 * and a skipped step of a clean-up (cleanup) "Skipped": it removed nothing.
 */
export function runStepStatus(status: RecipeStepStatus, runEnded: boolean, { errorCode, ending = false, cleanup = false }: { errorCode?: string; ending?: boolean; cleanup?: boolean } = {}): RunStatus {
  switch (status) {
    case "pending":
      return runEnded ? "not-run" : ending ? "will-not-run" : "waiting";
    case "running":
      return runEnded ? "interrupted" : "running";
    case "success":
      return "done";
    case "skipped":
      return cleanup ? "skipped" : "already-set-up";
    case "failed":
      return errorCode === "cancelled" ? "cancelled" : "failed";
  }
}

/** A whole run's status from its recorded state ("cancelled" where the backend records one). */
export function runStateStatus(state: RecipeRunState | "cancelled"): RunStatus {
  switch (state) {
    case "running":
      return "running";
    case "succeeded":
      return "done";
    case "failed":
      return "failed";
    case "stopped":
      return "stopped";
    case "cancelled":
      return "cancelled";
  }
}

/** The one label of a run or a run step; text replaces the status word ("Stopped: sign in again"). */
export const RunStatusLabel: React.FC<{ status: RunStatus; text?: string }> = ({ status, text }) => {
  const words = text ?? RUN_TEXT[status];
  switch (status) {
    case "waiting":
      return <StatusLabel status="neutral" icon={<PendingIcon />}>{words}</StatusLabel>;
    case "running":
    case "stopping":
    case "cancelling":
      return <StatusLabel status="progress" icon={<Spinner isInline aria-hidden />}>{words}</StatusLabel>;
    case "done":
    case "already-set-up":
      return <StatusLabel status="success">{words}</StatusLabel>;
    case "failed":
      return <StatusLabel status="danger">{words}</StatusLabel>;
    case "stopped":
    case "interrupted":
      return <StatusLabel status="warning">{words}</StatusLabel>;
    case "cancelled":
      return <StatusLabel status="neutral" icon={<BanIcon />}>{words}</StatusLabel>;
    case "skipped":
    case "not-run":
    case "will-not-run":
      return <StatusLabel status="neutral">{words}</StatusLabel>;
  }
};
