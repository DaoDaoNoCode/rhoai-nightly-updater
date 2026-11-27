import React, { useCallback, useEffect, useRef, useState } from "react";
import {
  Alert,
  Card,
  CardBody,
  CardHeader,
  CardTitle,
  Checkbox,
  Content,
  Flex,
  FlexItem,
  FormSelect,
  FormSelectOption,
  Label,
  Stack,
  StackItem,
  Title,
} from "@patternfly/react-core";
import type { CatalogModel, ConnectionWorkbench, ProjectRecipeCleanupPreview, ProjectRecipeStatus, ProjectRecipeStep, RecipeRunStep } from "../../types";
import { cancelOperation, cleanupProjectRecipe, getProjectRecipe, previewProjectRecipeCleanup, resumeProjectRecipe, runProjectRecipe, stopProjectRecipe, toApiError } from "../../services/api";
import { useLatestRequest } from "../../hooks/useLatestRequest";
import { useResourcePolling } from "./useResourceStatus";
import { useCapabilityTargets, useProjectCapability, type CapabilityTarget } from "./projectActions";
import { TooltipButton } from "../TooltipButton";
import { ConfirmActionModal } from "../ConfirmActionModal";

/** The model step is offered while any model may be deployed; the chosen one is checked again at Run. */
const ANY_MODEL = { any: true } as const;

/** How a run's step reads (its status), as a label. */
const STEP_LABEL: Record<RecipeRunStep["status"], { text: string; color: "green" | "blue" | "red" | "grey" }> = {
  pending: { text: "Waiting", color: "grey" },
  running: { text: "Running", color: "blue" },
  success: { text: "Done", color: "green" },
  skipped: { text: "Already set up", color: "green" },
  failed: { text: "Failed", color: "red" },
};

const RUN_STATE: Record<string, string> = {
  running: "Running",
  succeeded: "Done",
  failed: "Failed",
  stopped: "Stopped",
};

/** The project's own steps, as a user chooses them: each disabled with why when their role does not allow it. */
const StepChoice: React.FC<{
  project: string;
  step: ProjectRecipeStep;
  /** The model step's target: any model the user may deploy. */
  target?: CapabilityTarget;
  checked: boolean;
  disabled: boolean;
  /** Why the step cannot succeed in the project as it is, after what RBAC says. */
  blockedReason?: string | null;
  onChange: (checked: boolean) => void;
}> = ({ project, step, target, checked, disabled, blockedReason, onChange }) => {
  const cap = useProjectCapability(project, step.action, target);
  const allowed = cap.allowed && !blockedReason;
  const reason = cap.reason ?? blockedReason ?? null;
  // A step the user may not run is never kept chosen: the run would be refused.
  useEffect(() => {
    if (!allowed && checked) onChange(false);
  }, [allowed, checked, onChange]);
  return (
    <Checkbox id={`project-recipe-step-${step.id}`} label={step.title} isChecked={checked && allowed} isDisabled={disabled || !allowed}
      description={allowed ? undefined : reason} onChange={(_e, value) => onChange(value)} />
  );
};

/**
 * Run a recipe in this project (pkg/api project_recipe.go, B7): the user
 * chooses project steps, which run one after the other with their own
 * permissions, holding the project's lock; each passes the step's project
 * action gate again before it runs. The starter (or a cluster-admin) can
 * Stop after a step, Cancel, Resume and Clean up what the run created.
 */
export const ProjectRecipeCard: React.FC<{
  project: string;
  refreshKey: number;
  catalog: CatalogModel[];
  /** Another action of this page runs in the project. */
  busy: boolean;
  /** Why the playground step cannot succeed now (no chat model the playground can use), null when it can. */
  playgroundBlocked: string | null;
  /** The workbenches that use the project pipeline server's dashboard connection (its Delete confirms taking it off them). */
  connectionWorkbenches: ConnectionWorkbench[];
  onRunning: (running: boolean) => void;
  onRunEnd: () => void;
}> = ({ project, refreshKey, catalog, busy, playgroundBlocked, connectionWorkbenches, onRunning, onRunEnd }) => {
  const [state, setState] = useState<{ project: string; status: ProjectRecipeStatus | null; error: string | null }>({ project: "", status: null, error: null });
  const [chosen, setChosen] = useState<string[]>([]);
  const [model, setModel] = useState("");
  const [actionError, setActionError] = useState<string | null>(null);
  const [acting, setActing] = useState(false);
  const [confirmRun, setConfirmRun] = useState(false);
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
  const status = state.project === project ? state.status : null;
  const running = !!status?.running;
  const polling = useResourcePolling(fetchNow, running);
  const wasRunning = useRef(false);
  useEffect(() => {
    onRunning(running);
    if (wasRunning.current && !running) onRunEnd();
    wasRunning.current = running;
  }, [running, onRunning, onRunEnd]);
  // The models the user may deploy here (per-target capabilities); the
  // target defaults to a permitted one, the catalog's default first.
  const targets = useCapabilityTargets(project, "models.setup");
  const permitted = (name: string) => !targets || !!targets[name]?.allowed;
  const ordered0 = [...catalog.filter((m) => m.default), ...catalog.filter((m) => !m.default)];
  const defaultModel = ordered0.find((m) => permitted(m.name))?.name ?? ordered0[0]?.name ?? "";
  const chosenModel = model || defaultModel;
  const toggle = useCallback((id: string, on: boolean) => setChosen((c) => (on ? (c.includes(id) ? c : [...c, id]) : c.filter((x) => x !== id))), []);

  const act = async (what: () => Promise<unknown>) => {
    setActing(true);
    setActionError(null);
    try {
      await what();
    } catch (e) {
      setActionError(toApiError(e).message);
    } finally {
      setActing(false);
      polling.restart();
      void fetchNow();
    }
  };

  if (!status) {
    return (
      <Card component="section" aria-labelledby="user-env-recipe">
        <CardHeader><CardTitle><Title headingLevel="h2" size="lg" id="user-env-recipe">Run a recipe in this project</Title></CardTitle></CardHeader>
        <CardBody>{state.error ? <Alert variant="warning" isInline title="Cannot read this project's recipe run"><Content component="p">{state.error}</Content></Alert> : <Content component="p">Loading</Content>}</CardBody>
      </Card>
    );
  }
  const run = status.run;
  const titleOf = (id: string) => status.steps.find((s) => s.id === id)?.title ?? id;
  const ordered = status.steps.map((s) => s.id).filter((id) => chosen.includes(id));
  const disabledWhy = busy ? "Another action of this page is running in this project." : running ? "A recipe runs in this project." : null;
  // A Clean up that did not finish is offered as Clean up again (the
  // server's preview of what is left, and the connection confirmation),
  // never a bare Resume: what it still removes may need confirming anew.
  const canResume = !!run && !running && run.state !== "succeeded" && status.canControl && !run.projectRecipe?.cleanup;
  return (
    <Card component="section" aria-labelledby="user-env-recipe">
      <CardHeader><CardTitle><Title headingLevel="h2" size="lg" id="user-env-recipe">Run a recipe in this project</Title></CardTitle></CardHeader>
      <CardBody>
        <Stack hasGutter>
          <StackItem>
            <Content component="p" className="pf-v6-u-text-color-subtle">
              Sets up the parts you choose in {project}, one after the other, with your own permissions. Before each part runs, your permissions for it are checked again.
            </Content>
          </StackItem>
          {!running && (
            <StackItem>
              <Stack>
                {status.steps.map((step) => (
                  <StackItem key={step.id}>
                    <StepChoice project={project} step={step} target={step.id === "model" ? ANY_MODEL : undefined} checked={chosen.includes(step.id)} disabled={!!disabledWhy || acting}
                      blockedReason={step.id === "playground" ? playgroundBlocked : null}
                      onChange={(on) => toggle(step.id, on)} />
                  </StackItem>
                ))}
              </Stack>
            </StackItem>
          )}
          {!running && chosen.includes("model") && catalog.length > 0 && (
            <StackItem>
              <FormSelect id="project-recipe-model" aria-label="Model" value={chosenModel} onChange={(_e, v) => setModel(v)}>
                {ordered0.map((m) => (
                  <FormSelectOption key={m.name} value={m.name} isDisabled={!permitted(m.name)}
                    label={permitted(m.name) ? m.displayName : `${m.displayName} (${targets?.[m.name]?.reason ?? "not allowed"})`} />
                ))}
              </FormSelect>
            </StackItem>
          )}
          {!running && status.blockedByOtherRun && (
            <StackItem>
              <Alert variant="warning" isInline title="Another member's recipe run is not finished">
                <Content component="p">Its run stopped, failed or created parts that are not cleaned up yet. Whoever started it, or a cluster-admin, resumes or cleans it up before a new run can start here.</Content>
              </Alert>
            </StackItem>
          )}
          {actionError && <StackItem><Alert variant="danger" isInline title="The recipe did not start"><Content component="p">{actionError}</Content></Alert></StackItem>}
          {run && (
            <StackItem>
              <Stack hasGutter>
                <StackItem>
                  <Flex gap={{ default: "gapSm" }} alignItems={{ default: "alignItemsCenter" }}>
                    <FlexItem><strong>{run.projectRecipe?.cleanup ? "Last Clean up" : "Last run"}</strong></FlexItem>
                    <FlexItem><Label isCompact color={run.state === "succeeded" ? "green" : run.state === "failed" ? "red" : running ? "blue" : "grey"}>{status.interrupted ? "Interrupted" : RUN_STATE[run.state] ?? run.state}</Label></FlexItem>
                    {run.user && <FlexItem><Content component="small">started by {run.user}</Content></FlexItem>}
                    {run.runBy && <FlexItem><Content component="small">last run by {run.runBy}</Content></FlexItem>}
                    {status.stopRequested && <FlexItem><Content component="small">Stops after this step</Content></FlexItem>}
                  </Flex>
                </StackItem>
                <StackItem>
                  <Stack>
                    {run.steps.map((s) => {
                      const label = STEP_LABEL[s.status] ?? STEP_LABEL.pending;
                      const progress = status.progress?.[s.id]?.message;
                      return (
                        <StackItem key={s.id}>
                          <Flex gap={{ default: "gapSm" }} alignItems={{ default: "alignItemsCenter" }}>
                            <FlexItem><Label isCompact color={label.color}>{label.text}</Label></FlexItem>
                            <FlexItem>{s.title}</FlexItem>
                            {(progress || s.message) && <FlexItem><Content component="small" className="pf-v6-u-text-color-subtle">{progress || s.message}</Content></FlexItem>}
                          </Flex>
                        </StackItem>
                      );
                    })}
                  </Stack>
                </StackItem>
                {!running && run.stopReason && <StackItem><Content component="p">{run.stopReason}</Content></StackItem>}
              </Stack>
            </StackItem>
          )}
          <StackItem>
            <Flex gap={{ default: "gapSm" }}>
              {!running && (
                <FlexItem>
                  <TooltipButton variant="primary" size="sm" disabledReason={disabledWhy ?? (status.blockedByOtherRun ? "Another member's recipe run is not finished." : null) ?? (ordered.length === 0 ? "Choose at least one part." : null) ?? (ordered.includes("model") && !permitted(chosenModel) ? "Choose a model you may deploy." : null)} isLoading={acting}
                    onClick={() => setConfirmRun(true)}>
                    Run recipe
                  </TooltipButton>
                </FlexItem>
              )}
              {running && status.canControl && !status.remote && (
                <FlexItem>
                  <TooltipButton variant="secondary" size="sm" disabledReason={status.stopRequested ? "Stop was asked for: the run stops after this step." : null} onClick={() => void act(() => stopProjectRecipe(project))}>
                    Stop after this step
                  </TooltipButton>
                </FlexItem>
              )}
              {running && status.canControl && run && (
                <FlexItem>
                  <TooltipButton size="sm" variant="danger" disabledReason={null} onClick={() => void act(() => cancelOperation(run.operationId))}>
                    Cancel
                  </TooltipButton>
                </FlexItem>
              )}
              {canResume && (
                <FlexItem>
                  <TooltipButton variant="secondary" size="sm" disabledReason={disabledWhy} onClick={() => void act(() => resumeProjectRecipe(project, run.id))}>Resume</TooltipButton>
                </FlexItem>
              )}
              {!running && status.canControl && run && (status.cleanup?.length ?? 0) > 0 && (
                <FlexItem>
                  <TooltipButton size="sm" variant="danger" disabledReason={disabledWhy} isLoading={acting}
                    onClick={() => void act(async () => { setConnectionConfirmed(false); setCleanupPreview(await previewProjectRecipeCleanup(project, run.id)); })}>Clean up</TooltipButton>
                </FlexItem>
              )}
            </Flex>
          </StackItem>
        </Stack>
        {confirmRun && (
          <ConfirmActionModal isOpen title={`Run the recipe in ${project}?`} confirmLabel="Run recipe" confirmVariant="primary"
            changesIntro={`This changes project ${project}:`}
            changes={ordered.map((id) => id === "model" ? `${titleOf(id)} ${catalog.find((m) => m.name === chosenModel)?.displayName ?? chosenModel}, reached only inside the cluster` : titleOf(id))}
            onConfirm={() => { setConfirmRun(false); void act(() => runProjectRecipe(project, ordered, ordered.includes("model") ? chosenModel : undefined)); }}
            onCancel={() => setConfirmRun(false)}>
            <Content component="p">The parts are set up one after the other, with your own permissions.</Content>
          </ConfirmActionModal>
        )}
        {cleanupPreview && run && (() => {
          const needsConnection = cleanupPreview.remove.includes("project-pipeline-server") && connectionWorkbenches.length > 0;
          const unchanged = Object.entries(cleanupPreview.unchanged ?? {});
          const unresolved = Object.entries(cleanupPreview.unresolved ?? {});
          return (
            <ConfirmActionModal isOpen title="Clean up what the recipe created?" confirmLabel="Clean up" confirmVariant="danger"
              changesIntro={`This removes from project ${project} what the last recipe run created, each part as its own Delete does (storage volumes are kept):`}
              changes={cleanupPreview.remove.map(titleOf)}
              confirmDisabled={unresolved.length > 0 || cleanupPreview.remove.length === 0 || (needsConnection && !connectionConfirmed)}
              choice={needsConnection ? (
                <Checkbox id="project-recipe-cleanup-connection" isChecked={connectionConfirmed} onChange={(_e, v) => setConnectionConfirmed(v)}
                  label={`Take the dashboard connection off ${connectionWorkbenches.map((w) => w.name).join(", ")}${connectionWorkbenches.some((w) => w.running) ? " (a running workbench restarts)" : ""}`} />
              ) : undefined}
              onConfirm={() => {
                setCleanupPreview(null);
                const confirm = needsConnection ? Object.fromEntries(connectionWorkbenches.map((w) => [w.name, w.uid])) : undefined;
                void act(() => cleanupProjectRecipe(project, run.id, confirm));
              }}
              onCancel={() => setCleanupPreview(null)}>
              {unresolved.length > 0 && (
                <Alert variant="warning" isInline component="p" title="Cannot check now whether the run made some parts">
                  {unresolved.map(([id, why]) => `${titleOf(id)}: ${why.replace(/\.$/, "")}`).join("; ")}. Clean up waits until they can be checked: close this, then try again.
                </Alert>
              )}
              {unchanged.length > 0 && (
                <Content component="p">Left unchanged: {unchanged.map(([id, why]) => `${titleOf(id)} (${why.replace(/\.$/, "")})`).join("; ")}.</Content>
              )}
            </ConfirmActionModal>
          );
        })()}
      </CardBody>
    </Card>
  );
};
