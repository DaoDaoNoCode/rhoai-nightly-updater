import React, { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  ActionGroup,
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
import InProgressIcon from "@patternfly/react-icons/dist/esm/icons/in-progress-icon";
import LockIcon from "@patternfly/react-icons/dist/esm/icons/lock-icon";
import type { CatalogModel, ConnectionWorkbench, ProjectRecipeCleanupPreview, ProjectRecipeStatus, ProjectRecipeStep, RecipeRun, RecipeRunStep } from "../../types";
import { cancelOperation, cleanupProjectRecipe, getProjectRecipe, previewProjectRecipeCleanup, resumeProjectRecipe, runProjectRecipe, stopProjectRecipe, toApiError } from "../../services/api";
import { useLatestRequest } from "../../hooks/useLatestRequest";
import { useResourcePolling } from "./useResourceStatus";
import { useCapabilityTargets, useProjectCapability, type CapabilityTarget } from "./projectActions";
import { ConfirmActionModal } from "../ConfirmActionModal";
import { RelativeTime } from "../RelativeTime";
import { StatusLabel, type StatusKind } from "../StatusLabel";
import { formatDuration, usuallySentence } from "../recipes/recipeForm";

/** The card's heading ID: the page's "View progress" link scrolls to it. */
export const RECIPE_CARD_ID = "user-env-recipe";

/** The model step is offered while any model may be deployed; the chosen one is checked again at Run. */
const ANY_MODEL = { any: true } as const;

/** What a running project recipe does to the page's parts (by step ID), so each part can say so. */
export interface RecipeActivity {
  cleanup: boolean;
  steps: Record<string, "running" | "waiting">;
}

/** Why the playground step cannot succeed now: one line, and the longer why for a popover. */
export interface PlaygroundBlock {
  short: string;
  why: string;
}

/** What the last run is now, for its label and its outcome. */
type Phase = "running" | "stopping" | "cancelling" | "interrupted" | "succeeded" | "failed" | "stopped" | "cancelled";

function phaseOf(status: ProjectRecipeStatus, run: RecipeRun): Phase {
  if (status.running) return status.ending === "cancelled" ? "cancelling" : status.stopRequested ? "stopping" : "running";
  if (status.interrupted || run.state === "running") return "interrupted";
  if (run.state === "succeeded") return "succeeded";
  if (run.state === "failed") return "failed";
  return run.errorCode === "cancelled" ? "cancelled" : "stopped";
}

const PHASE_LABEL: Record<Phase, [StatusKind, string]> = {
  running: ["progress", "Running"],
  stopping: ["progress", "Stopping after this step"],
  cancelling: ["progress", "Cancelling"],
  interrupted: ["warning", "Interrupted"],
  succeeded: ["success", "Done"],
  failed: ["danger", "Failed"],
  stopped: ["warning", "Stopped"],
  cancelled: ["info", "Cancelled"],
};

/** A step's progress that only repeats its title ("Setting up Workbench") says nothing more. */
function ownProgress(step: RecipeRunStep, message: string | undefined): string | null {
  if (!message || message === `Setting up ${step.title}` || message === `Checking ${step.title}`) return null;
  return /[.!?]$/.test(message) ? message : `${message}.`;
}

/** How one step of a run reads: its stepper variant and its description. A step that never started in an ended run is "Not run". */
function stepView(step: RecipeRunStep, live: boolean, progress?: string): { variant: "default" | "pending" | "info" | "success" | "warning" | "danger"; current: boolean; description: string } {
  switch (step.status) {
    case "success":
      return { variant: "success", current: false, description: step.message || "Done." };
    case "skipped":
      return { variant: "success", current: false, description: step.message || "Already set up." };
    case "failed":
      return step.errorCode === "cancelled"
        ? { variant: "warning", current: false, description: step.message || "Cancelled during this step." }
        : { variant: "danger", current: false, description: step.message || "Failed." };
    case "running":
      if (!live) return { variant: "warning", current: false, description: "Was running when the updater stopped." };
      return { variant: "info", current: true, description: [ownProgress(step, progress), usuallySentence(step.typicalSeconds, step.maxSeconds)].filter(Boolean).join(" ") };
    default:
      return live
        ? { variant: "pending", current: false, description: usuallySentence(step.typicalSeconds, step.maxSeconds) }
        : { variant: "default", current: false, description: "Not run." };
  }
}

/** The run's outcome once it ended, as an inline alert: what happened, and the run's own words. */
function outcomeOf(phase: Phase, run: RecipeRun, canControl: boolean): { variant: "success" | "info" | "warning" | "danger"; title: string; body?: string } | null {
  const cleanup = !!run.projectRecipe?.cleanup;
  switch (phase) {
    case "succeeded":
      return { variant: "success", title: run.stopReason || (cleanup ? "Removed what the recipe set up." : "Every part you chose is set up.") };
    case "failed":
      return { variant: "danger", title: cleanup ? "The clean-up failed" : "The run failed", body: run.stopReason };
    case "stopped":
      return { variant: "warning", title: "Stopped", body: run.stopReason };
    case "cancelled":
      return { variant: "info", title: "Cancelled", body: run.stopReason };
    case "interrupted":
      return {
        variant: "warning", title: "The run was interrupted",
        body: canControl ? "The updater stopped while the run was running. Resume continues it, or Clean up removes what it set up." : "The updater stopped while the run was running. Whoever started it, or a cluster-admin, can resume it.",
      };
    default:
      return null;
  }
}

/** The steps of a run as a vertical progress stepper, the same look as the Recipes page's run (the compact variant shows only the current step's title). */
const RunSteps: React.FC<{ run: RecipeRun; live: boolean; progress?: ProjectRecipeStatus["progress"] }> = ({ run, live, progress }) => (
  <ProgressStepper isVertical aria-label={run.projectRecipe?.cleanup ? "Clean-up steps" : "Recipe steps"}>
    {run.steps.map((s) => {
      const v = stepView(s, live, progress?.[s.id]?.message);
      return (
        <ProgressStep key={s.id} id={`project-recipe-run-${s.id}`} titleId={`project-recipe-run-${s.id}-title`} variant={v.variant} isCurrent={v.current}
          aria-label={v.current ? `${s.title}: in progress` : undefined} description={v.description}
          icon={v.current ? <InProgressIcon /> : undefined}>
          {s.title}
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
  blocked?: PlaygroundBlock | null;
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
          {blocked.short}{" "}
          <Popover headerContent="Why the playground cannot be set up" bodyContent={blocked.why}>
            <Button variant="link" isInline>Why?</Button>
          </Popover>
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
  /** Why the playground step cannot succeed now (no chat model the playground can use), null when it can. */
  playgroundBlocked: PlaygroundBlock | null;
  /** The parts the project has already, by step ID (the page's own reads; unknown counts as not there). */
  present: Record<string, boolean>;
  /** The catalog models deployed in the project already. */
  deployedModels: string[];
  /** What a step sets up, in the project's own words, for the confirmation (by step ID); the step's description otherwise. */
  details: Record<string, string>;
  /** The workbenches that use the project pipeline server's dashboard connection (its Delete confirms taking it off them). */
  connectionWorkbenches: ConnectionWorkbench[];
  /** What a running run does to the parts; null while none runs. */
  onActivity: (activity: RecipeActivity | null) => void;
  onRunEnd: () => void;
}> = ({ project, refreshKey, catalog, busy, playgroundBlocked, present, deployedModels, details, connectionWorkbenches, onActivity, onRunEnd }) => {
  const [state, setState] = useState<{ project: string; status: ProjectRecipeStatus | null; error: string | null }>({ project: "", status: null, error: null });
  const [chosen, setChosen] = useState<string[]>([]);
  const [model, setModel] = useState("");
  const [actionError, setActionError] = useState<{ title: string; message: string } | null>(null);
  const [acting, setActing] = useState(false);
  const [confirmRun, setConfirmRun] = useState(false);
  const [triedRun, setTriedRun] = useState(false);
  const [allowedSteps, setAllowedSteps] = useState<Record<string, boolean>>({});
  const [cleanupPreview, setCleanupPreview] = useState<ProjectRecipeCleanupPreview | null>(null);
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
  useEffect(() => { setChosen([]); setTriedRun(false); setActionError(null); }, [project]);
  const status = state.project === project ? state.status : null;
  const running = !!status?.running;
  const polling = useResourcePolling(fetchNow, running);
  const wasRunning = useRef(false);
  useEffect(() => {
    if (wasRunning.current && !running) onRunEnd();
    wasRunning.current = running;
  }, [running, onRunEnd]);
  // What the running run does to the parts, told to the page once per change.
  const activityKey = running && status?.run
    ? JSON.stringify([!!status.run.projectRecipe?.cleanup, status.run.steps.filter((s) => s.status === "running" || s.status === "pending").map((s) => [s.id, s.status])])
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
  const permitted = (name: string) => !targets || !!targets[name]?.allowed;
  const orderedCatalog = [...catalog.filter((m) => m.default), ...catalog.filter((m) => !m.default)];
  const defaultModel = orderedCatalog.find((m) => permitted(m.name) && !deployedModels.includes(m.name))?.name ?? orderedCatalog.find((m) => permitted(m.name))?.name ?? orderedCatalog[0]?.name ?? "";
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

  const act = async (failTitle: string, what: () => Promise<unknown>, onDone?: () => void) => {
    setActing(true);
    setActionError(null);
    try {
      await what();
      onDone?.();
    } catch (e) {
      setActionError({ title: failTitle, message: toApiError(e).message });
    } finally {
      setActing(false);
      polling.restart();
      void fetchNow();
    }
  };

  const heading = <CardTitle><Title headingLevel="h2" size="lg" id={RECIPE_CARD_ID}>Run a recipe in this project</Title></CardTitle>;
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
    return allowedSteps[need] === false
      ? `Needs ${titleOf(need)} first, which an admin of ${project} sets up.`
      : `Needs ${titleOf(need)} first: choose it too.`;
  };
  const unmet = ordered.map((id) => [id, missingNeed(id)] as const).find(([, need]) => !!need);
  const problem = ordered.length === 0 ? "Choose at least one part to set up."
    : unmet ? `${titleOf(unmet[0])} needs ${titleOf(unmet[1] ?? "")} first: choose it too.`
      : ordered.includes("model") && !permitted(chosenModel) ? "Choose a model you may deploy."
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
  const phase = run ? phaseOf(status, run) : null;
  const told = run && phase ? outcomeOf(phase, run, status.canControl) : null;
  // An outcome with nothing to add to the run's label (another member sees no reason) is left out.
  const outcome = told && (told.body || told.variant === "success") ? told : null;
  const cleanupRun = !!run?.projectRecipe?.cleanup;
  const runTitle = running ? (cleanupRun ? "Current clean-up" : "Current run") : cleanupRun ? "Last clean-up" : "Last run";
  const live = phase === "running" || phase === "stopping" || phase === "cancelling";
  const runSteps = run && <RunSteps run={run} live={live} progress={status.progress} />;
  // The parts the run set up, by the titles of its own steps (the model's with its name), for the Clean up dialog.
  const partTitle = (id: string) => (!cleanupRun ? run?.steps.find((s) => s.id === id)?.title : undefined) ?? titleOf(id);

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
                <Content component="p">Ask them or a cluster-admin to resume or clean it up. Then you can start a new run here.</Content>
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
                      <FlexItem><StatusLabel status={PHASE_LABEL[phase][0]}>{PHASE_LABEL[phase][1]}</StatusLabel></FlexItem>
                      <FlexItem>
                        <Content component="small" className="pf-v6-u-text-color-subtle">
                          {run.user ? `Started by ${run.user}` : "Started"} <RelativeTime date={run.startedAt} size="inherit" />
                          {run.runBy && `, run by ${run.runBy}`}
                          {!running && run.finishedAt && <>; ended <RelativeTime date={run.finishedAt} size="inherit" /></>}
                        </Content>
                      </FlexItem>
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
                                <Button variant="secondary" size="sm" isAriaDisabled={status.stopRequested || status.ending === "cancelled"} onClick={() => void act("Stop was not accepted", () => stopProjectRecipe(project))}>
                                  Stop after this step
                                </Button>
                              </ActionListItem>
                            )}
                            <ActionListItem>
                              <Button variant="secondary" isDanger size="sm" isAriaDisabled={status.ending === "cancelled"} onClick={() => void act("Cancel was not accepted", () => cancelOperation(run.operationId))}>
                                Cancel
                              </Button>
                            </ActionListItem>
                          </ActionList>
                        </StackItem>
                        <StackItem>
                          <HelperText className="pf-v6-u-mt-sm">
                            <HelperTextItem>
                              {status.stopRequested ? "Stop was asked for: the run stops once this step ends." : status.ending === "cancelled" ? "Cancel was asked for: the step stops at its next safe point." : "Stop after this step lets the current part finish and keeps it. Cancel stops it at its next safe point; Clean up then removes what was made."}
                            </HelperTextItem>
                          </HelperText>
                        </StackItem>
                      </Stack>
                    </StackItem>
                  )}
                  {(canResume || canCleanup) && (
                    <StackItem>
                      <ActionList>
                        {canResume && (
                          <ActionListItem>
                            <Button variant="secondary" size="sm" isAriaDisabled={!!lockedWhy} onClick={() => void act("The run did not resume", () => resumeProjectRecipe(project, run.id))}>Resume</Button>
                          </ActionListItem>
                        )}
                        {canCleanup && (
                          <ActionListItem>
                            <Button variant="secondary" isDanger size="sm" isAriaDisabled={!!lockedWhy} isLoading={acting && !!cleanupPreview}
                              onClick={() => void act("Cannot check what Clean up removes", async () => { setConnectionConfirmed(false); setCleanupPreview(await previewProjectRecipeCleanup(project, run.id)); })}>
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
                    <StepChoice key={step.id} project={project} step={step} target={step.id === "model" ? ANY_MODEL : undefined} checked={chosen.includes(step.id)}
                      disabled={blockedByOther || acting} present={!!present[step.id]} blocked={step.id === "playground" ? playgroundBlocked : null}
                      needs={chosen.includes(step.id) ? needsText(step.id) : null} onChange={(on) => toggle(step.id, on)} onAllowed={allowedOf(step.id)}>
                      {step.id === "model" && catalog.length > 0 && (
                        <FormGroup label="Model" fieldId="project-recipe-model">
                          <FormSelect id="project-recipe-model" value={chosenModel} onChange={(_e, v) => { setTriedRun(false); setModel(v); }}
                            validated={triedRun && !permitted(chosenModel) ? "error" : "default"}>
                            {orderedCatalog.map((m) => (
                              <FormSelectOption key={m.name} value={m.name} isDisabled={!permitted(m.name)}
                                label={!permitted(m.name) ? `${m.displayName} (${targets?.[m.name]?.reason ?? "not allowed"})` : deployedModels.includes(m.name) ? `${m.displayName} (already in ${project})` : m.displayName} />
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
                <ActionGroup>
                  <Flex gap={{ default: "gapMd" }} alignItems={{ default: "alignItemsCenter" }}>
                    <FlexItem>
                      <Button variant="primary" type="submit" isLoading={acting && confirmRun === false && !cleanupPreview} isAriaDisabled={!!lockedWhy || blockedByOther || acting}>
                        Run recipe
                      </Button>
                    </FlexItem>
                    {(lockedWhy || (takes && !blockedByOther)) && (
                      <FlexItem>
                        <HelperText><HelperTextItem>{lockedWhy ?? takes}</HelperTextItem></HelperText>
                      </FlexItem>
                    )}
                  </Flex>
                </ActionGroup>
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
              void act("The recipe did not start", () => runProjectRecipe(project, ordered, ordered.includes("model") ? chosenModel : undefined), () => { setChosen([]); setModel(""); });
            }}
            onCancel={() => setConfirmRun(false)}>
            <Content component="p">The parts are set up one after the other, with your own permissions. {takes} You can leave this page; the run goes on.</Content>
          </ConfirmActionModal>
        )}
        {cleanupPreview && run && (() => {
          const needsConnection = cleanupPreview.remove.includes("project-pipeline-server") && connectionWorkbenches.length > 0;
          const unchanged = Object.entries(cleanupPreview.unchanged ?? {});
          const unresolved = Object.entries(cleanupPreview.unresolved ?? {});
          return (
            <ConfirmActionModal isOpen title="Clean up what the recipe set up?" confirmLabel="Clean up" confirmVariant="danger"
              changesIntro={`This removes from ${project}:`}
              changes={cleanupPreview.remove.map(partTitle)}
              confirmDisabled={unresolved.length > 0 || cleanupPreview.remove.length === 0 || (needsConnection && !connectionConfirmed)}
              choice={needsConnection ? (
                <Checkbox id="project-recipe-cleanup-connection" isChecked={connectionConfirmed} onChange={(_e, v) => setConnectionConfirmed(v)}
                  label={`Take the dashboard connection off ${connectionWorkbenches.map((w) => w.name).join(", ")}${connectionWorkbenches.some((w) => w.running) ? " (a running workbench restarts)" : ""}`} />
              ) : undefined}
              onConfirm={() => {
                setCleanupPreview(null);
                const confirm = needsConnection ? Object.fromEntries(connectionWorkbenches.map((w) => [w.name, w.uid])) : undefined;
                void act("Clean up did not start", () => cleanupProjectRecipe(project, run.id, confirm));
              }}
              onCancel={() => setCleanupPreview(null)}>
              <Stack hasGutter>
                <StackItem><Content component="p">Storage volumes and their files are kept.</Content></StackItem>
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
