import React, { createContext, useCallback, useContext, useEffect, useRef, useState } from "react";
import { Alert, Content, HelperText, HelperTextItem, Stack, StackItem } from "@patternfly/react-core";
import LockIcon from "@patternfly/react-icons/dist/esm/icons/lock-icon";
import type { MLflowSamplesRequest } from "../../services/api";
import type { PlaygroundRequest, ProjectCapabilities, ProjectTargetCapability, ProjectModelRequest, ProjectPipelineServerRequest, ProjectStorageRequest, UpdateStep, WorkbenchRequest } from "../../types";
import { getProjectCapabilities, streamMLflowSamples, streamPlayground, streamProjectModel, streamProjectPipelineServer, streamProjectStorage, streamWorkbench, toApiError, type ApiError } from "../../services/api";
import { isNotForUser } from "../../errors";
import { StepProgress, type StepState } from "./StepProgress";
import { TooltipButton } from "../TooltipButton";

/*
 * Actions scoped to a project for users who lack cluster-admin (non-admin
 * layout, B3): within a project they own they can configure and launch the
 * workbench, playground, and MLflow samples when RBAC permits. The backend
 * reports allowance per action (GET /api/resources/projects/capabilities);
 * controls the user cannot use stay disabled and show why, and each action
 * re-validates on its own.
 */

interface CapabilitiesValue {
  project: string;
  caps: ProjectCapabilities | null;
  error: ApiError | null;
  reload: () => void;
}

const CapabilitiesContext = createContext<CapabilitiesValue | null>(null);

/** Fetches permitted actions for the project whenever refreshKey moves or a run finishes. */
export const ProjectCapabilitiesProvider: React.FC<React.PropsWithChildren<{ project: string; refreshKey: number }>> = ({ project, refreshKey, children }) => {
  const [state, setState] = useState<{ project: string; caps: ProjectCapabilities | null; error: ApiError | null }>({ project: "", caps: null, error: null });
  const [attempt, setAttempt] = useState(0);
  useEffect(() => {
    const ctl = new AbortController();
    getProjectCapabilities(project, ctl.signal).then(
      (caps) => setState({ project, caps, error: null }),
      (e: unknown) => { if (!ctl.signal.aborted) setState({ project, caps: null, error: toApiError(e, "Could not check what you may do in this project") }); },
    );
    return () => ctl.abort();
  }, [project, refreshKey, attempt]);
  const reload = useCallback(() => setAttempt((n) => n + 1), []);
  const mine = state.project === project;
  return (
    <CapabilitiesContext.Provider value={{ project, caps: mine ? state.caps : null, error: mine ? state.error : null, reload }}>
      {children}
    </CapabilitiesContext.Provider>
  );
};

export const CAPABILITY_CHECKING = "Checking what you may do in this project.";
export const CAPABILITY_UNKNOWN = "What you may do in this project could not be checked, so changes are disabled. Refresh the page to try again.";

export interface ProjectCapabilityAnswer {
  allowed: boolean;
  /** Shown on a disabled control; null if the control is usable. */
  reason: string | null;
  /** The refusal's code from the capabilities ("missing_permissions", ...), when the backend gave one. */
  code?: string;
}

/** The workbench Delete's targets (its capabilities' choices): it keeps the storage, or deletes it too. */
export const WORKBENCH_KEEP_STORAGE = "keep-storage";
export const WORKBENCH_DELETE_STORAGE = "delete-storage";

/**
 * Which choice of an action a control makes: one target (a model's name, an MLflow sample, a workbench storage choice),
 * or any of them (an entry to choose one), limited to among when given (a model picker offers no retired model).
 */
/** Why a control limited to some choices is off when it has none (the catalog not read yet, or nothing offered). */
export const NO_CHOICE = "Nothing can be chosen here yet.";

export type CapabilityTarget = string | { any: true; among?: readonly string[] };

/**
 * Decides if action ("workbench.setup", ...) may run in project and supplies
 * the message for a disabled control. Denies by default: no permission while
 * the query is pending, after an error, or for an action absent from the
 * capability list. With target, an action that answers per target (a
 * model) uses that target's answer, or for { any: true } allows when any
 * target is allowed; without a per-target answer, the action's holds.
 */
export function useProjectCapability(project: string, action: string, target?: CapabilityTarget): ProjectCapabilityAnswer {
  return capabilityOf(useContext(CapabilitiesContext), project, action, target);
}

/** useProjectCapability for a list of actions that changes (a run's steps): the answer of any action and target in project. */
export function useCapabilityLookup(project: string): (action: string, target?: CapabilityTarget) => ProjectCapabilityAnswer {
  const value = useContext(CapabilitiesContext);
  return (action, target) => capabilityOf(value, project, action, target);
}

/** The answer of useProjectCapability, from the context's value. */
function capabilityOf(value: CapabilitiesValue | null, project: string, action: string, target?: CapabilityTarget): ProjectCapabilityAnswer {
  if (!value || value.project !== project) return { allowed: false, reason: CAPABILITY_UNKNOWN };
  if (value.error) {
    return { allowed: false, reason: isNotForUser(value.error) ? value.error.message : CAPABILITY_UNKNOWN };
  }
  if (!value.caps) return { allowed: false, reason: CAPABILITY_CHECKING };
  const cap = value.caps.actions[action];
  if (!cap) return { allowed: false, reason: CAPABILITY_UNKNOWN };
  // A control limited to some choices (a model picker offers no retired model) is allowed only by one of them, never by
  // the action's answer over every target: no choice (none offered, or the catalog not read yet), or none allowed, refuses it.
  if (target !== undefined && typeof target !== "string" && target.among) {
    const all = cap.targets ?? {};
    const choices = target.among.flatMap((n) => (all[n] ? [all[n]] : []));
    if (choices.some((t) => t.allowed)) return { allowed: true, reason: null };
    if (choices[0]) return { allowed: false, reason: choices[0].reason || CAPABILITY_UNKNOWN, code: choices[0].code };
    // The action refused as a whole (a prerequisite, a running operation, the project being deleted) comes without per-target
    // answers: its own reason says why. An allowed action without an answer for any choice still refuses (fail closed).
    if (!cap.allowed) return { allowed: false, reason: cap.reason || CAPABILITY_UNKNOWN, code: cap.code };
    return { allowed: false, reason: target.among.length === 0 ? NO_CHOICE : CAPABILITY_UNKNOWN };
  }
  if (cap.targets && target !== undefined) {
    if (typeof target !== "string") {
      if (Object.values(cap.targets).some((t) => t.allowed)) return { allowed: true, reason: null };
    } else {
      const t = cap.targets[target];
      if (t) return t.allowed ? { allowed: true, reason: null } : { allowed: false, reason: t.reason || CAPABILITY_UNKNOWN, code: t.code };
    }
  }
  if (!cap.allowed) return { allowed: false, reason: cap.reason || CAPABILITY_UNKNOWN, code: cap.code };
  return { allowed: true, reason: null };
}

/**
 * Why the user may not use some of a part's controls, said once under them
 * (not only in each disabled button's tooltip): the distinct refusals the
 * capabilities gave for actions, each with a lock, or, when every listed
 * action is refused for the same missing permissions, merged (one line).
 * When what the user may do could not be checked (an error, a 403), that
 * is said once. Controls still waiting for the answer, or that the user
 * may use, add nothing.
 */
export const CapabilityReasons: React.FC<{
  project: string;
  actions: { action: string; target?: CapabilityTarget }[];
  /** Other reasons a control of the part is disabled (the part's state), said first, without a lock. */
  notes?: (string | null | undefined | false)[];
  /** One line for the case every action is refused for missing permissions (the same role). */
  merged?: string;
}> = ({ project, actions, notes = [], merged }) => {
  const value = useContext(CapabilitiesContext);
  const said = notes.filter((n): n is string => !!n);
  const answers = actions.map((a) => capabilityOf(value, project, a.action, a.target));
  const refused = answers.filter((c) => !c.allowed && !!c.reason && c.reason !== CAPABILITY_CHECKING);
  const sameRole = !!merged && refused.length === answers.length && refused.length > 1 && refused.every((c) => c.code === "missing_permissions");
  const reasons = sameRole ? [merged] : [...new Set(refused.map((c) => c.reason as string))];
  if (said.length === 0 && reasons.length === 0) return null;
  // A StackItem of its own: nothing at all (no gap) when there is nothing to say.
  return (
    <StackItem>
      <HelperText>
        {said.map((n) => <HelperTextItem key={n}>{n}</HelperTextItem>)}
        {reasons.map((r) => <HelperTextItem key={r} icon={<LockIcon />}>{r}</HelperTextItem>)}
      </HelperText>
    </StackItem>
  );
};

/** The per-target answers of action in project (a model's), or null when there are none (yet). */
export function useCapabilityTargets(project: string, action: string): Record<string, ProjectTargetCapability> | null {
  const value = useContext(CapabilitiesContext);
  if (!value || value.project !== project) return null;
  return value.caps?.actions[action]?.targets ?? null;
}

/** Triggers a fresh capabilities fetch (e.g. once a run has altered the project). */
export function useReloadCapabilities(): () => void {
  const value = useContext(CapabilitiesContext);
  return value?.reload ?? (() => undefined);
}

export type ProjectRunRequest =
  | { kind: "workbench"; req: WorkbenchRequest }
  | { kind: "playground"; req: PlaygroundRequest }
  | { kind: "mlflow-samples"; req: MLflowSamplesRequest }
  | { kind: "project-s3"; req: ProjectStorageRequest }
  | { kind: "project-pipeline-server"; req: ProjectPipelineServerRequest }
  | { kind: "models"; req: ProjectModelRequest };

interface RunState {
  title: string;
  running: boolean;
  order: string[];
  states: Record<string, StepState>;
  outcome: { success: boolean; message: string } | null;
}

/**
 * Serializes project actions in this view: start(run) drives step streaming;
 * onEnd fires after completion (related data is re-fetched).
 */
export function useProjectRun(onEnd: () => void) {
  const [run, setRun] = useState<RunState | null>(null);
  const ctl = useRef<AbortController | null>(null);
  useEffect(() => () => ctl.current?.abort(), []);
  const start = useCallback((title: string, r: ProjectRunRequest) => {
    setRun({ title, running: true, order: [], states: {}, outcome: null });
    const onStep = (s: UpdateStep) => {
      if (s.step === "operation_complete") return;
      setRun((prev) => prev && {
        ...prev,
        order: prev.order.includes(s.step) ? prev.order : [...prev.order, s.step],
        states: { ...prev.states, [s.step]: { status: s.status, message: s.message } },
      });
    };
    const onDone = (success: boolean, error?: string, apiError?: ApiError) => {
      setRun((prev) => prev && { ...prev, running: false, outcome: { success, message: apiError?.message || error || (success ? "Done." : "The action failed.") } });
      onEnd();
    };
    switch (r.kind) {
      case "workbench": ctl.current = streamWorkbench(r.req, onStep, onDone); break;
      case "playground": ctl.current = streamPlayground(r.req, onStep, onDone); break;
      case "mlflow-samples": ctl.current = streamMLflowSamples(r.req, onStep, onDone); break;
      case "project-s3": ctl.current = streamProjectStorage(r.req, onStep, onDone); break;
      case "project-pipeline-server": ctl.current = streamProjectPipelineServer(r.req, onStep, onDone); break;
      case "models": ctl.current = streamProjectModel(r.req, onStep, onDone); break;
    }
  }, [onEnd]);
  return { run, start, running: !!run?.running, dismiss: () => setRun(null) };
}

/** Renders step progress and final outcome for the most recent run in the view. */
export const ProjectRunPanel: React.FC<{ run: RunState | null; idPrefix: string }> = ({ run, idPrefix }) => {
  if (!run) return null;
  return (
    <Stack hasGutter>
      <StackItem><Content component="p"><strong>{run.title}</strong></Content></StackItem>
      {run.order.length > 0 && (
        <StackItem>
          <StepProgress idPrefix={idPrefix} aria-label={run.title} running={run.running} shownElsewhere={run.outcome?.message}
            steps={run.order.map((id) => ({ id, title: id.charAt(0).toUpperCase() + id.slice(1) }))} states={run.states} />
        </StackItem>
      )}
      {run.outcome && (
        <StackItem>
          <Alert isInline variant={run.outcome.success ? "success" : "danger"} title={run.outcome.success ? "Done" : "Not done"} component="div">
            <Content component="p">{run.outcome.message}</Content>
          </Alert>
        </StackItem>
      )}
    </Stack>
  );
};

/** Project action trigger: blocked with an explanation when RBAC forbids it or another run from this view is active. */
export const ProjectActionButton: React.FC<{
  project: string;
  action: string;
  busy: boolean;
  variant?: "primary" | "secondary" | "danger" | "link";
  /** A removal: a secondary or link button in the danger style (the filled danger style is the confirmation's). */
  isDanger?: boolean;
  /** Why the action cannot work in the project's current state, after what RBAC says. */
  blockedReason?: string | null;
  /** The object it acts on, for an action that answers per target (useProjectCapability). */
  target?: CapabilityTarget;
  onClick: () => void;
  children: React.ReactNode;
}> = ({ project, action, busy, variant = "secondary", isDanger, blockedReason, target, onClick, children }) => {
  const { reason } = useProjectCapability(project, action, target);
  const disabledReason = reason ?? blockedReason ?? (busy ? "Another action of this page is running in this project." : null);
  // Link variant blends with text links (e.g. Open in MLflow): inline, without extra padding or muted disabled chrome.
  return <TooltipButton variant={variant} isDanger={isDanger} isInline={variant === "link"} size="sm" disabledReason={disabledReason} onClick={onClick}>{children}</TooltipButton>;
};