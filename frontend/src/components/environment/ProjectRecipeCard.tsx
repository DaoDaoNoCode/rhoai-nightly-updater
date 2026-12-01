import React, { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  ActionList,
  ActionListItem,
  Alert,
  Button,
  Card,
  CardBody,
  CardHeader,
  CardTitle,
  Checkbox,
  Content,
  Divider,
  ExpandableSection,
  Flex,
  FlexItem,
  Form,
  FormGroup,
  FormHelperText,
  FormSelect,
  FormSelectOption,
  HelperText,
  HelperTextItem,
  Popover,
  ProgressStep,
  ProgressStepper,
  Stack,
  StackItem,
  Title,
} from "@patternfly/react-core";
import BanIcon from "@patternfly/react-icons/dist/esm/icons/ban-icon";
import InProgressIcon from "@patternfly/react-icons/dist/esm/icons/in-progress-icon";
import LockIcon from "@patternfly/react-icons/dist/esm/icons/lock-icon";
import type { CatalogModel, ConnectionWorkbench, ProjectRecipeCleanupPreview, ProjectRecipeStatus, ProjectRecipeStep, RecipeRun, RecipeRunStep } from "../../types";
import { cancelOperation, cleanupProjectRecipe, getProjectRecipe, previewProjectRecipeCleanup, resumeProjectRecipe, runProjectRecipe, stopProjectRecipe, toApiError } from "../../services/api";
import { useLatestRequest } from "../../hooks/useLatestRequest";
import { useResourcePolling } from "./useResourceStatus";
import { CAPABILITY_CHECKING, CAPABILITY_UNKNOWN, useCapabilityLookup, useCapabilityTargets, useProjectCapability, type CapabilityTarget } from "./projectActions";
import { ConfirmActionModal } from "../ConfirmActionModal";
import { RelativeTime } from "../RelativeTime";
import { RunStatusLabel, runStateStatus, runStatusText, runStepStatus, type RunStatus } from "./resourceStatus";
import { formatDuration, usuallySentence } from "../recipes/recipeForm";
import { HEADING_FOCUS_STYLE, PART_HEADING } from "./partHeadings";

/** The card's heading ID: a project recipe's View progress (GlobalBanners) lands on it. */
const RECIPE_CARD_ID = PART_HEADING.recipe;

/** The model step is offered while any model may be deployed; the chosen one is checked again at Run. */

/** What a running project recipe does to the page's parts (by step ID), so each part can say so. */
export interface RecipeActivity {
  cleanup: boolean;
  steps: Record<string, "running" | "waiting">;
}

/** Why a step cannot succeed now (the page's own reads): one line, and the longer why for a popover when there is more to say. */
export interface StepBlock {
  short: string;
  why?: { heading: string; body: string };
  /** The page has no answer yet for what decides it (still reading, or its read failed): the step waits, and nothing is claimed about why it would fail. */
  checking?: boolean;
  /** Reads it again, for a read that failed (Try again, as the part below offers). */
  retry?: () => void;
  /** Clean up skips the part's removal in this state (it cannot be reached; MLflow is not deployed) instead of stopping at it. */
  cleanupSkips?: boolean;
}

/** What the last run is now, for its label and its outcome. */
type Phase = "running" | "stopping" | "cancelling" | "interrupted" | "succeeded" | "failed" | "stopped" | "cancelled";

function phaseOf(status: ProjectRecipeStatus, run: RecipeRun): Phase {
  if (status.running) return status.cancelRequested || status.ending === "cancelled" ? "cancelling" : status.stopRequested ? "stopping" : "running";
  if (status.interrupted || run.state === "running") return "interrupted";
  if (run.state === "succeeded") return "succeeded";
  if (run.state === "failed") return "failed";
  return run.errorCode === "cancelled" ? "cancelled" : "stopped";
}

/** Each phase in the app's run vocabulary (RunStatusLabel), with its longer text where it has one. */
const PHASE_LABEL: Record<Phase, [RunStatus, string?]> = {
  running: [runStateStatus("running")],
  stopping: ["stopping", "Stopping after this step"],
  cancelling: ["cancelling"],
  interrupted: ["interrupted"],
  succeeded: [runStateStatus("succeeded")],
  failed: [runStateStatus("failed")],
  stopped: [runStateStatus("stopped")],
  cancelled: [runStateStatus("cancelled")],
};

/** The stepper's look of each state of the run vocabulary. */
const STEP_VARIANT: Record<RunStatus, "default" | "pending" | "info" | "success" | "warning" | "danger"> = {
  waiting: "pending",
  running: "info",
  stopping: "info",
  cancelling: "info",
  done: "success",
  "already-set-up": "success",
  skipped: "default",
  failed: "danger",
  stopped: "warning",
  interrupted: "warning",
  cancelled: "default",
  "not-run": "default",
  "will-not-run": "default",
};

/** A step's progress that only repeats its title ("Setting up Workbench") says nothing more. */
function ownProgress(step: RecipeRunStep, message: string | undefined): string | null {
  if (!message || message === `Setting up ${step.title}` || message === `Checking ${step.title}`) return null;
  return /[.!?]$/.test(message) ? message : `${message}.`;
}

/**
 * How one step of a run reads, in the run vocabulary (runStepStatus): its
 * status, the stepper's look and its description. A step that never
 * started reads "Not run" once the run ended, "Will not run" while a Stop
 * or a cancel ends the run after the running step.
 */
function stepView(step: RecipeRunStep, live: boolean, progress?: string, stopping = false, cleanup = false): { status: RunStatus; variant: "default" | "pending" | "info" | "success" | "warning" | "danger"; current: boolean; description: string } {
  const status = runStepStatus(step.status, !live, { errorCode: step.errorCode, ending: stopping, cleanup });
  const view = (description: string) => ({ status, variant: STEP_VARIANT[status], current: status === "running", description });
  switch (status) {
    case "running":
      return view([ownProgress(step, progress), usuallySentence(step.typicalSeconds, step.maxSeconds)].filter(Boolean).join(" "));
    case "waiting":
      return view(usuallySentence(step.typicalSeconds, step.maxSeconds));
    case "interrupted":
      return view("Was running when the updater stopped.");
    case "will-not-run":
      return view("Will not run: the run ends once the current step does.");
    case "not-run":
      return view("Not run.");
    case "cancelled":
      return view(step.message || "Cancelled during this step.");
    default:
      return view(step.message || `${runStatusText(status)}.`);
  }
}

/** The run's outcome once it ended, as an inline alert: what happened, and the run's own words. */
function outcomeOf(phase: Phase, run: RecipeRun, canControl: boolean): { variant: "success" | "info" | "warning" | "danger"; title: string; body?: string } | null {
  const cleanup = !!run.projectRecipe?.cleanup;
  switch (phase) {
    case "succeeded":
      return { variant: "success", title: run.stopReason || (cleanup ? "Removed what the recipe set up." : "Every part you chose was set up.") };
    case "failed":
      return { variant: "danger", title: cleanup ? "The clean-up failed" : "The run failed", body: run.stopReason };
    case "stopped":
      return { variant: "warning", title: "Stopped", body: run.stopReason };
    case "cancelled":
      return { variant: "info", title: "Cancelled", body: run.stopReason };
    case "interrupted":
      return {
        variant: "warning", title: cleanup ? "The clean-up was interrupted" : "The run was interrupted",
        body: !canControl ? "The updater stopped while the run was running. Whoever started it, or a cluster-admin, can go on with it."
          : cleanup ? "The updater stopped while the clean-up was running. Clean up again removes what is left."
            : "The updater stopped while the run was running. Resume continues it, or Clean up removes what it set up.",
      };
    default:
      return null;
  }
}

/** The steps of a run as a vertical progress stepper, the same look as the Recipes page's run (the compact variant shows only the current step's title). */
const RunSteps: React.FC<{ run: RecipeRun; live: boolean; stopping: boolean; progress?: ProjectRecipeStatus["progress"] }> = ({ run, live, stopping, progress }) => (
  <ProgressStepper isVertical aria-label={run.projectRecipe?.cleanup ? "Clean-up steps" : "Recipe steps"}>
    {run.steps.map((s) => {
      const v = stepView(s, live, progress?.[s.id]?.message, stopping, !!run.projectRecipe?.cleanup);
      return (
        <ProgressStep key={s.id} id={`project-recipe-run-${s.id}`} titleId={`project-recipe-run-${s.id}-title`} variant={v.variant} isCurrent={v.current}
          description={v.description} icon={v.current ? <InProgressIcon /> : v.status === "cancelled" ? <BanIcon /> : undefined}>
          {s.title}
          {/* The icon alone carries the state; its word is read out with the title. */}
          <span className="pf-v6-screen-reader">{`: ${runStatusText(v.status)}`}</span>
        </ProgressStep>
      );
    })}
  </ProgressStepper>
);

/** One part a new run may set up: disabled with why when the user may not, or when it is there already. */
const StepChoice: React.FC<{
  project: string;
  step: ProjectRecipeStep;
  /** The model step's target: any model the user may deploy. */
  target?: CapabilityTarget;
  checked: boolean;
  disabled: boolean;
  /** The part is in the project already (the page's own reads). */
  present: boolean;
  /** Why the part cannot succeed in the project as it is (after what RBAC says), or null. */
  blocked?: StepBlock | null;
  /** The parts it needs first that are neither chosen nor there, as a sentence; null when none. */
  needs: string | null;
  onChange: (checked: boolean) => void;
  onAllowed: (allowed: boolean) => void;
  /** Shown under the checked part (the model's choice). */
  children?: React.ReactNode;
}> = ({ project, step, target, checked, disabled, present, blocked, needs, onChange, onAllowed, children }) => {
  const cap = useProjectCapability(project, step.action, target);
  const allowed = cap.allowed && !present && !blocked;
  // A part the user may not run, or that is there already, is never kept chosen.
  useEffect(() => {
    if (!allowed && checked) onChange(false);
  }, [allowed, checked, onChange]);
  useEffect(() => onAllowed(cap.allowed), [cap.allowed, onAllowed]);
  let description: React.ReactNode;
  if (present) {
    description = <HelperText><HelperTextItem variant="success">Already set up in {project}.</HelperTextItem></HelperText>;
  } else if (!cap.allowed) {
    description = <HelperText><HelperTextItem icon={cap.code ? <LockIcon /> : undefined}>{cap.reason}</HelperTextItem></HelperText>;
  } else if (blocked) {
    description = (
      <HelperText>
        <HelperTextItem variant="warning">
          {blocked.short}
          {blocked.why && (
            <>
              {" "}
              <Popover headerContent={blocked.why.heading} bodyContent={blocked.why.body}>
                <Button variant="link" isInline>Why?</Button>
              </Popover>
            </>
          )}
          {blocked.retry && (
            <>
              {" "}
              <Button variant="link" isInline onClick={blocked.retry}>Try again</Button>
            </>
          )}
        </HelperTextItem>
      </HelperText>
    );
  } else {
    description = (
      <Stack>
        <StackItem>{step.description}{step.typicalSeconds > 0 && ` Usually ${formatDuration(step.typicalSeconds)}.`}</StackItem>
        {needs && <StackItem><HelperText><HelperTextItem>{needs}</HelperTextItem></HelperText></StackItem>}
      </Stack>
    );
  }
  return (
    <Checkbox id={`project-recipe-step-${step.id}`} label={step.title} isChecked={checked && allowed} isDisabled={disabled || !allowed}
      description={description} body={checked && allowed ? children : undefined} onChange={(_e, value) => onChange(value)} />
  );
};

/**
 * Run a recipe in this project (pkg/api project_recipe.go, B7): the user
 * chooses project parts, which run one after the other with their own
 * permissions, holding the project's lock; each passes the part's project
 * action gate again before it runs. The card has two zones: the current or
 * last run (its steps, outcome and its own actions: Stop and Cancel while
 * it runs, Resume and Clean up after), then the form of a new run with
 * Run recipe, the card's one primary action.
 */
export const ProjectRecipeCard: React.FC<{
  project: string;
  refreshKey: number;
  catalog: CatalogModel[];
  /** Another action of this page runs in the project. */
  busy: boolean;
  /** Why a step cannot succeed now, by step ID (the playground without a chat model it can use, MLflow not available); null or absent when it can. */
  blocked: Record<string, StepBlock | null>;
  /** The parts the project has already, by step ID (the page's own reads; unknown counts as not there). */
  present: Record<string, boolean>;
  /** The catalog models deployed in the project already. */
  deployedModels: string[];
  /** The catalog models in the project that the model step would refuse to set up again (another shape, not this tool's, being deleted), with why. */
  modelBlocked: Record<string, string>;
  /** What a step sets up, in the project's own words, for the confirmation (by step ID); the step's description otherwise. */
  details: Record<string, string>;
  /** The workbenches that use the project pipeline server's dashboard connection (its Delete confirms taking it off them). */
  connectionWorkbenches: ConnectionWorkbench[];
  /** What Clean up of a part keeps (its storage) and deletes besides the part (its data), by step ID, in the project's own words. */
  cleanupNotes: { kept: Record<string, string>; deleted: Record<string, string> };
  /** What a running run does to the parts; null while none runs. */
  onActivity: (activity: RecipeActivity | null) => void;
  onRunEnd: () => void;
}> = ({ project, refreshKey, catalog, busy, blocked, present, deployedModels, modelBlocked, details, connectionWorkbenches, cleanupNotes, onActivity, onRunEnd }) => {
  const [state, setState] = useState<{ project: string; status: ProjectRecipeStatus | null; error: string | null }>({ project: "", status: null, error: null });
  const [chosen, setChosen] = useState<string[]>([]);
  const [model, setModel] = useState("");
  const [actionError, setActionError] = useState<{ title: string; message: string } | null>(null);
  // The action in flight ("run", "stop", "cancel", "resume", "cleanup"), so only its button spins.
  const [acting, setActing] = useState<string | null>(null);
  const [confirmRun, setConfirmRun] = useState(false);
  const [triedRun, setTriedRun] = useState(false);
  const [allowedSteps, setAllowedSteps] = useState<Record<string, boolean>>({});
  // A Clean up's preview, bound to the project and run it was asked for: shown only for them.
  const [cleanupPreview, setCleanupPreview] = useState<{ project: string; runId: string; preview: ProjectRecipeCleanupPreview } | null>(null);
  const projectNow = useRef(project);
  projectNow.current = project;
  const [connectionConfirmed, setConnectionConfirmed] = useState(false);
  const latest = useLatestRequest();
  const fetchNow = useCallback(async () => {
    const ticket = latest.start();
    try {
      const status = await getProjectRecipe(project, ticket.signal);
      if (ticket.isLatest()) setState({ project, status, error: null });
    } catch (e) {
      if (ticket.isLatest()) setState((s) => ({ project, status: s.project === project ? s.status : null, error: toApiError(e).message }));
    }
  }, [project, latest]);
  useEffect(() => { void fetchNow(); }, [fetchNow, refreshKey]);
  useEffect(() => { setChosen([]); setModel(""); setTriedRun(false); setActionError(null); setConfirmRun(false); setCleanupPreview(null); setConnectionConfirmed(false); setAllowedSteps({}); }, [project]);
  const status = state.project === project ? state.status : null;
  const running = !!status?.running;
  const polling = useResourcePolling(fetchNow, running);
  const wasRunning = useRef(false);
  useEffect(() => {
    if (wasRunning.current && !running) onRunEnd();
    wasRunning.current = running;
  }, [running, onRunEnd]);
  // What the running run does to the parts, told to the page once per change.
  // Once a Stop or a cancel is asked for, the parts still waiting will not be set up by this run: only the running one is told.
  const ending = !!status && (status.stopRequested || status.cancelRequested || !!status.ending);
  const activityKey = running && status?.run
    ? JSON.stringify([!!status.run.projectRecipe?.cleanup, status.run.steps.filter((s) => s.status === "running" || (s.status === "pending" && !ending)).map((s) => [s.id, s.status])])
    : "";
  useEffect(() => {
    if (!activityKey) {
      onActivity(null);
      return;
    }
    const [cleanup, steps] = JSON.parse(activityKey) as [boolean, [string, string][]];
    onActivity({ cleanup, steps: Object.fromEntries(steps.map(([id, s]) => [id, s === "running" ? "running" : "waiting"])) });
  }, [activityKey, onActivity]);
  // The models the user may deploy here (per-target capabilities); the
  // target defaults to a permitted one, the catalog's default first.
  const targets = useCapabilityTargets(project, "models.setup");
  // What the user may run now, for each step of a recorded run (Resume checks them all again).
  const capabilityOf = useCapabilityLookup(project);
  const permitted = (name: string) => !targets || !!targets[name]?.allowed;
  // A model the user may deploy and the model step would not refuse.
  const deployable = (name: string) => permitted(name) && !modelBlocked[name];
  // New runs take the models offered; a recorded run may name a retired one.
  const offered = catalog.filter((m) => !m.retired);
  // The Model step is enabled by the models a new run may take, never a retired one.
  const offeredTarget = useMemo(() => ({ any: true as const, among: catalog.filter((m) => !m.retired).map((m) => m.name) }), [catalog]);
  const orderedCatalog = [...offered.filter((m) => m.default), ...offered.filter((m) => !m.default)];
  const defaultModel = orderedCatalog.find((m) => deployable(m.name) && !deployedModels.includes(m.name))?.name ?? orderedCatalog.find((m) => deployable(m.name))?.name ?? orderedCatalog[0]?.name ?? "";
  const chosenModel = model || defaultModel;
  const modelName = (name: string) => catalog.find((m) => m.name === name)?.displayName ?? name;
  const toggle = useCallback((id: string, on: boolean) => {
    setTriedRun(false);
    setChosen((c) => (on ? (c.includes(id) ? c : [...c, id]) : c.filter((x) => x !== id)));
  }, []);
  const allowedOf = useMemo(() => {
    const cache: Record<string, (allowed: boolean) => void> = {};
    return (id: string) => (cache[id] ??= (allowed: boolean) => setAllowedSteps((a) => (a[id] === allowed ? a : { ...a, [id]: allowed })));
  }, []);

  const act = async (key: string, failTitle: string, what: () => Promise<unknown>, onDone?: () => void) => {
    setActing(key);
    setActionError(null);
    try {
      await what();
      onDone?.();
    } catch (e) {
      setActionError({ title: failTitle, message: toApiError(e).message });
    } finally {
      setActing(null);
      polling.restart();
      void fetchNow();
    }
  };

  const heading = <CardTitle><Title headingLevel="h2" size="lg" id={RECIPE_CARD_ID} tabIndex={-1} style={HEADING_FOCUS_STYLE}>Run a recipe in this project</Title></CardTitle>;
  if (!status) {
    return (
      <Card component="section" aria-labelledby={RECIPE_CARD_ID}>
        <CardHeader>{heading}</CardHeader>
        <CardBody>{state.error ? <Alert variant="warning" isInline title="Cannot read this project's recipe run"><Content component="p">{state.error}</Content></Alert> : <Content component="p">Loading</Content>}</CardBody>
      </Card>
    );
  }
  const run = status.run;
  const steps = status.steps;
  const stepOf = (id: string) => steps.find((s) => s.id === id);
  const titleOf = (id: string) => stepOf(id)?.title ?? id;
  const ordered = steps.map((s) => s.id).filter((id) => chosen.includes(id));
  const blockedByOther = !running && !!status.blockedByOtherRun;
  // Why no run can start now that no choice fixes (shown under Run recipe); the choices themselves are checked on Run.
  const lockedWhy = busy ? "Another action runs in this project: a run can start once it ends." : null;
  const missingNeed = (id: string) => (stepOf(id)?.needs ?? []).find((n) => !present[n] && !chosen.includes(n));
  const needsText = (id: string): string | null => {
    const need = missingNeed(id);
    if (!need) return null;
    // A part the recipe cannot set up now cannot be chosen: its own line says why.
    if (blocked[need] && !blocked[need]?.checking) return `Needs ${titleOf(need)} first, which cannot be set up now (see it above).`;
    return allowedSteps[need] === false
      ? `Needs ${titleOf(need)} first, which an admin of ${project} sets up.`
      : `Needs ${titleOf(need)} first: choose it too.`;
  };
  const unmet = ordered.map((id) => [id, missingNeed(id)] as const).find(([, need]) => !!need);
  const problem = ordered.length === 0 ? "Choose at least one part to set up."
    : unmet ? `${titleOf(unmet[0])} needs ${titleOf(unmet[1] ?? "")} first: choose it too.`
      : ordered.includes("model") && !deployable(chosenModel) ? "Choose a model you may deploy."
        : null;
  const typical = ordered.reduce((n, id) => n + (stepOf(id)?.typicalSeconds ?? 0), 0);
  const most = ordered.reduce((n, id) => n + (stepOf(id)?.maxSeconds ?? 0), 0);
  const takes = typical > 0 ? `Usually takes ${formatDuration(typical)}, at most ${formatDuration(most)}.` : null;
  const tryRun = () => {
    if (problem) {
      setTriedRun(true);
      return;
    }
    setConfirmRun(true);
  };

  // A Clean up that did not finish is offered as Clean up again (the
  // server's preview of what is left, and the connection confirmation),
  // never a bare Resume: what it still removes may need confirming anew.
  const canResume = !!run && !running && run.state !== "succeeded" && status.canControl && !run.projectRecipe?.cleanup;
  const canCleanup = !!run && !running && status.canControl && (status.cleanup?.length ?? 0) > 0;
  const partTitleOf = (id: string) => (!run?.projectRecipe?.cleanup ? run?.steps.find((s) => s.id === id)?.title : undefined) ?? titleOf(id);
  // A step Resume runs again (not done before) that cannot succeed now is said next to Resume; one still being checked is not.
  const resumeSteps = canResume ? run.steps.filter((s) => s.status !== "success" && s.status !== "skipped") : [];
  const resumeBlocked = resumeSteps.flatMap((s) => {
    const b = blocked[s.id];
    if (b && !b.checking) return [`Resume cannot set up ${s.title} now. ${b.short}`];
    const model = s.id === "model" ? run?.projectRecipe?.model : undefined;
    return model && modelBlocked[model] ? [`Resume cannot set up ${s.title} now. ${modelBlocked[model]}`] : [];
  });
  // When every step Resume would run cannot be set up now, it would only fail again: the note above it says why.
  const resumeAllBlocked = resumeSteps.length > 0 && resumeBlocked.length === resumeSteps.length;
  // Resume checks every step of the run again with the user's role (pkg/api
  // projectRecipeRefusal), done ones too, and refuses the whole run for any
  // step refused now: such a step disables Resume, with why. A step whose
  // answer is still unknown claims nothing.
  const resumeRefused = canResume ? run.steps.flatMap((s) => {
    const action = stepOf(s.id)?.action;
    if (!action) return [];
    const a = capabilityOf(action, s.id === "model" ? run.projectRecipe?.model : undefined);
    if (a.allowed || !a.reason || a.reason === CAPABILITY_CHECKING || a.reason === CAPABILITY_UNKNOWN) return [];
    // A cluster-admin's step they do not set up themselves passes when the run did it already.
    if (a.code === "not_for_cluster_admins" && (s.status === "success" || s.status === "skipped")) return [];
    return [`${s.title}: ${/[.!?]$/.test(a.reason) ? a.reason : `${a.reason}.`}`];
  }) : [];
  // Clean up removes MLflow sample data first (the steps in reverse): while it cannot, the clean-up would stop there and remove nothing.
  const samplesBlock = blocked["mlflow-samples"];
  const cleanupBlocked = canCleanup && (status.cleanup ?? []).includes("mlflow-samples") && samplesBlock && !samplesBlock.checking && !samplesBlock.cleanupSkips
    ? `Clean up cannot remove ${partTitleOf("mlflow-samples")} now. ${samplesBlock.short} Clean up starts with it, so it would remove nothing.`
    : null;
  const phase = run ? phaseOf(status, run) : null;
  const told = run && phase ? outcomeOf(phase, run, status.canControl) : null;
  // An outcome with nothing to add to the run's label (another member sees no reason) is left out.
  const outcome = told && (told.body || told.variant === "success") ? told : null;
  const cleanupRun = !!run?.projectRecipe?.cleanup;
  const runTitle = running ? (cleanupRun ? "Current clean-up" : "Current run") : cleanupRun ? "Last clean-up" : "Last run";
  const live = phase === "running" || phase === "stopping" || phase === "cancelling";
  const runSteps = run && <RunSteps run={run} live={live} stopping={phase === "stopping" || phase === "cancelling"} progress={status.progress} />;
  // The parts the run set up, by the titles of its own steps (the model's with its name), for the Clean up dialog.
  const partTitle = partTitleOf;

  return (
    <Card component="section" aria-labelledby={RECIPE_CARD_ID}>
      <CardHeader>
        {heading}
        <Content component="p" className="pf-v6-u-text-color-subtle pf-v6-u-mt-xs">
          Sets up the parts you choose in {project}, one after the other, with your own permissions.
        </Content>
      </CardHeader>
      <CardBody>
        <Stack hasGutter>
          {blockedByOther && (
            <StackItem>
              <Alert variant="warning" isInline title="Another member's recipe run isn't finished">
                <Content component="p">Whoever started it (a member of this project) or a cluster-admin can resume it or clean it up. Then you can start a new run here.</Content>
              </Alert>
            </StackItem>
          )}
          {run && phase && (
            <StackItem>
              <section aria-labelledby="project-recipe-run-title">
                <Stack hasGutter>
                  <StackItem>
                    <Flex gap={{ default: "gapSm" }} alignItems={{ default: "alignItemsCenter" }}>
                      <FlexItem><Title headingLevel="h3" size="md" id="project-recipe-run-title">{runTitle}</Title></FlexItem>
                      <FlexItem><RunStatusLabel status={PHASE_LABEL[phase][0]} text={PHASE_LABEL[phase][1]} /></FlexItem>
                      {/* Another member sees the run's states only: no names, no times. */}
                      {status.canControl && (
                        <FlexItem>
                          <Content component="small" className="pf-v6-u-text-color-subtle">
                            {run.user ? `Started by ${run.user}` : "Started"} <RelativeTime date={run.startedAt} size="inherit" />
                            {run.runBy && `, run by ${run.runBy}`}
                            {!running && run.finishedAt && <>; ended <RelativeTime date={run.finishedAt} size="inherit" /></>}
                          </Content>
                        </FlexItem>
                      )}
                    </Flex>
                  </StackItem>
                  {outcome && (
                    <StackItem>
                      <Alert variant={outcome.variant} isInline isPlain={!outcome.body} title={outcome.title} component="div">
                        {outcome.body && <Content component="p">{outcome.body}</Content>}
                      </Alert>
                    </StackItem>
                  )}
                  <StackItem>
                    {phase === "succeeded" ? (
                      <ExpandableSection toggleTextCollapsed={`Show the ${run.steps.length === 1 ? "step" : `${run.steps.length} steps`}`} toggleTextExpanded="Hide the steps">
                        {runSteps}
                      </ExpandableSection>
                    ) : runSteps}
                  </StackItem>
                  {running && status.canControl && (
                    <StackItem>
                      <Stack>
                        <StackItem>
                          <ActionList>
                            {!status.remote && (
                              <ActionListItem>
                                <Button variant="secondary" size="sm" isAriaDisabled={!!acting || status.stopRequested || phase === "cancelling"} isLoading={acting === "stop"} onClick={() => void act("stop", "Stop was not accepted", () => stopProjectRecipe(project))}>
                                  Stop after this step
                                </Button>
                              </ActionListItem>
                            )}
                            <ActionListItem>
                              <Button variant="secondary" isDanger size="sm" isAriaDisabled={!!acting || phase === "cancelling"} isLoading={acting === "cancel"} onClick={() => void act("cancel", "Cancel was not accepted", () => cancelOperation(run.operationId))}>
                                Cancel
                              </Button>
                            </ActionListItem>
                          </ActionList>
                        </StackItem>
                        <StackItem>
                          <HelperText className="pf-v6-u-mt-sm">
                            <HelperTextItem>
                              {phase === "cancelling" ? "Cancel was asked for: the step stops at its next safe point, or finishes first. What it made by then stays." : status.stopRequested ? "Stop was asked for: the run stops once this step ends." : "Stop after this step lets the current part finish and keeps it. Cancel stops it at its next safe point and keeps what it made by then."}
                            </HelperTextItem>
                          </HelperText>
                        </StackItem>
                      </Stack>
                    </StackItem>
                  )}
                  {canResume && run.projectRecipe?.model && catalog.some((m) => m.name === run.projectRecipe?.model && m.retired) && (
                    <StackItem>
                      <Content component="p">This run sets up {modelName(run.projectRecipe.model)}, which is retired from the catalog: Resume finishes only where this tool already has that model in {project}.</Content>
                    </StackItem>
                  )}
                  {resumeRefused.length > 0 && (
                    <StackItem>
                      <Content component="p">Resume cannot run now: every step of the run is checked again, and some are refused. {resumeRefused.join(" ")}</Content>
                    </StackItem>
                  )}
                  {resumeRefused.length === 0 && resumeBlocked.length > 0 && (
                    <StackItem>
                      <Content component="p">{resumeBlocked.join(" ")}</Content>
                    </StackItem>
                  )}
                  {cleanupBlocked && (
                    <StackItem>
                      <Content component="p">{cleanupBlocked}</Content>
                    </StackItem>
                  )}
                  {(canResume || canCleanup) && (
                    <StackItem>
                      <ActionList>
                        {canResume && (
                          <ActionListItem>
                            <Button variant="secondary" size="sm" isAriaDisabled={!!lockedWhy || !!acting || resumeRefused.length > 0 || resumeAllBlocked} isLoading={acting === "resume"} onClick={() => void act("resume", "The run did not resume", () => resumeProjectRecipe(project, run.id))}>Resume</Button>
                          </ActionListItem>
                        )}
                        {canCleanup && (
                          <ActionListItem>
                            <Button variant="secondary" isDanger size="sm" isAriaDisabled={!!lockedWhy || !!acting || !!cleanupBlocked} isLoading={acting === "cleanup"}
                              onClick={() => void act("cleanup", "Cannot check what Clean up removes", async () => {
                                const asked = { project, runId: run.id };
                                setConnectionConfirmed(false);
                                const preview = await previewProjectRecipeCleanup(asked.project, asked.runId);
                                // An answer for a project no longer shown is dropped.
                                if (projectNow.current === asked.project) setCleanupPreview({ ...asked, preview });
                              })}>
                              Clean up
                            </Button>
                          </ActionListItem>
                        )}
                      </ActionList>
                      {lockedWhy && <HelperText className="pf-v6-u-mt-sm"><HelperTextItem>{lockedWhy}</HelperTextItem></HelperText>}
                    </StackItem>
                  )}
                  {actionError && running && <StackItem><Alert variant="danger" isInline title={actionError.title}><Content component="p">{actionError.message}</Content></Alert></StackItem>}
                </Stack>
              </section>
            </StackItem>
          )}
          {run && !running && <StackItem><Divider /></StackItem>}
          {!running && (
            <StackItem>
              <Form onSubmit={(e) => { e.preventDefault(); tryRun(); }} aria-labelledby={run ? "project-recipe-new-title" : RECIPE_CARD_ID}>
                {run && <Title headingLevel="h3" size="md" id="project-recipe-new-title">New run</Title>}
                <FormGroup role="group" isStack label="Parts to set up" fieldId="project-recipe-parts">
                  {steps.map((step) => (
                    <StepChoice key={step.id} project={project} step={step} target={step.id === "model" ? offeredTarget : undefined} checked={chosen.includes(step.id)}
                      disabled={blockedByOther || !!acting} present={!!present[step.id]} blocked={blocked[step.id] ?? null}
                      needs={chosen.includes(step.id) ? needsText(step.id) : null} onChange={(on) => toggle(step.id, on)} onAllowed={allowedOf(step.id)}>
                      {step.id === "model" && catalog.length > 0 && (
                        <FormGroup label="Model" fieldId="project-recipe-model">
                          <FormSelect id="project-recipe-model" value={chosenModel} onChange={(_e, v) => { setTriedRun(false); setModel(v); }}
                            validated={triedRun && !deployable(chosenModel) ? "error" : "default"}>
                            {orderedCatalog.map((m) => (
                              <FormSelectOption key={m.name} value={m.name} isDisabled={!deployable(m.name)}
                                label={!permitted(m.name) ? `${m.displayName} (${targets?.[m.name]?.reason ?? "not allowed"})` : modelBlocked[m.name] ? `${m.displayName} (${modelBlocked[m.name]})`
                                  : deployedModels.includes(m.name) ? `${m.displayName} (already in ${project})` : m.displayName} />
                            ))}
                          </FormSelect>
                        </FormGroup>
                      )}
                    </StepChoice>
                  ))}
                  {triedRun && problem && (
                    <FormHelperText>
                      <HelperText><HelperTextItem variant="error">{problem}</HelperTextItem></HelperText>
                    </FormHelperText>
                  )}
                </FormGroup>
                {actionError && !running && <Alert variant="danger" isInline title={actionError.title}><Content component="p">{actionError.message}</Content></Alert>}
                {/* Not an ActionGroup: its extra top margin left a blank band under the parts; the form's gap spaces the button. */}
                <Flex gap={{ default: "gapMd" }} alignItems={{ default: "alignItemsCenter" }}>
                  <FlexItem>
                    <Button variant="primary" type="submit" isLoading={acting === "run"} isAriaDisabled={!!lockedWhy || blockedByOther || !!acting}>
                      Run recipe
                    </Button>
                  </FlexItem>
                  {(lockedWhy || (takes && !blockedByOther)) && (
                    <FlexItem>
                      <HelperText><HelperTextItem>{lockedWhy ?? takes}</HelperTextItem></HelperText>
                    </FlexItem>
                  )}
                </Flex>
              </Form>
            </StackItem>
          )}
        </Stack>
        {confirmRun && (
          <ConfirmActionModal isOpen title={`Run the recipe in ${project}?`} confirmLabel="Run recipe" confirmVariant="primary"
            changesIntro={`This sets up in ${project}:`}
            changes={ordered.map((id) => id === "model"
              ? `Model ${modelName(chosenModel)}. Reachable only inside the cluster: the Gen AI playground cannot use it.`
              : details[id] ?? `${titleOf(id)}: ${stepOf(id)?.description ?? ""}`)}
            onConfirm={() => {
              setConfirmRun(false);
              void act("run", "The recipe did not start", () => runProjectRecipe(project, ordered, ordered.includes("model") ? chosenModel : undefined), () => { setChosen([]); setModel(""); });
            }}
            onCancel={() => setConfirmRun(false)}>
            <Content component="p">The parts are set up one after the other, with your own permissions. {takes} You can leave this page; the run goes on.</Content>
          </ConfirmActionModal>
        )}
        {cleanupPreview && run && cleanupPreview.project === project && cleanupPreview.runId === run.id && (() => {
          const shown = cleanupPreview;
          const preview = shown.preview;
          const needsConnection = preview.remove.includes("project-pipeline-server") && connectionWorkbenches.length > 0;
          const unchanged = Object.entries(preview.unchanged ?? {});
          const unresolved = Object.entries(preview.unresolved ?? {});
          const kept = preview.remove.map((id) => cleanupNotes.kept[id]).filter((n): n is string => !!n);
          const deleted = preview.remove.map((id) => cleanupNotes.deleted[id]).filter((n): n is string => !!n);
          // Every part left is skipped (gone, or MLflow sample data while MLflow is not deployed): the clean-up
          // removes nothing, ends cleaned up and drops them from the run, so it is the way to close the run.
          const skipsOnly = preview.remove.length === 0 && unresolved.length === 0 && unchanged.length > 0;
          return (
            <ConfirmActionModal isOpen title="Clean up what the recipe set up?" confirmLabel="Clean up" confirmVariant="danger"
              changesIntro={`This removes from ${project}:`}
              changes={preview.remove.map(partTitle)}
              summary={skipsOnly ? <Content component="p">{`Nothing can be removed from ${project} right now: each part below is gone or cannot be reached. Clean up checks them again when it runs: if one can be removed by then, it stops and asks you to review Clean up again; otherwise it skips them and finishes, so it is no longer offered for this run.`}</Content> : undefined}
              confirmDisabled={unresolved.length > 0 || (preview.remove.length === 0 && !skipsOnly) || (needsConnection && !connectionConfirmed)}
              dataLoss={deleted.length > 0 ? deleted.join(" ") : undefined}
              choice={needsConnection ? (
                <Checkbox id="project-recipe-cleanup-connection" isChecked={connectionConfirmed} onChange={(_e, v) => setConnectionConfirmed(v)}
                  label={`Take the dashboard connection off ${connectionWorkbenches.map((w) => w.name).join(", ")}${connectionWorkbenches.some((w) => w.running) ? " (a running workbench restarts)" : ""}`} />
              ) : undefined}
              onConfirm={() => {
                setCleanupPreview(null);
                const confirm = needsConnection ? Object.fromEntries(connectionWorkbenches.map((w) => [w.name, w.uid])) : undefined;
                // What this dialog listed to remove: the server removes no other part (one that became removable since refuses).
                void act("cleanup", "Clean up did not start", () => cleanupProjectRecipe(shown.project, shown.runId, preview.remove, confirm));
              }}
              onCancel={() => setCleanupPreview(null)}>
              <Stack hasGutter>
                {kept.length > 0 && <StackItem><Content component="p">{kept.join(" ")}</Content></StackItem>}
                {unresolved.length > 0 && (
                  <StackItem>
                    <Alert variant="warning" isInline component="p" title="Cannot check now whether the run made some parts">
                      {unresolved.map(([id, why]) => `${partTitle(id)}: ${why.replace(/\.$/, "")}`).join("; ")}. Clean up waits until they can be checked: close this, then try again.
                    </Alert>
                  </StackItem>
                )}
                {unchanged.length > 0 && (
                  <StackItem><Content component="p">Left unchanged: {unchanged.map(([id, why]) => `${partTitle(id)} (${why.replace(/\.$/, "")})`).join("; ")}.</Content></StackItem>
                )}
              </Stack>
            </ConfirmActionModal>
          );
        })()}
      </CardBody>
    </Card>
  );
};
