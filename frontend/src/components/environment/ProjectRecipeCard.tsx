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
import type { CatalogModel, ProjectRecipeStatus, ProjectRecipeStep, RecipeRunStep } from "../../types";
import { cancelOperation, cleanupProjectRecipe, getProjectRecipe, resumeProjectRecipe, runProjectRecipe, stopProjectRecipe, toApiError } from "../../services/api";
import { useLatestRequest } from "../../hooks/useLatestRequest";
import { useResourcePolling } from "./useResourceStatus";
import { useProjectCapability } from "./projectActions";
import { TooltipButton } from "../TooltipButton";
import { ConfirmActionModal } from "../ConfirmActionModal";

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
  model: string;
  checked: boolean;
  disabled: boolean;
  onChange: (checked: boolean) => void;
}> = ({ project, step, model, checked, disabled, onChange }) => {
  const { allowed, reason } = useProjectCapability(project, step.action, step.id === "model" ? model : undefined);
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
  onRunning: (running: boolean) => void;
  onRunEnd: () => void;
}> = ({ project, refreshKey, catalog, busy, onRunning, onRunEnd }) => {
  const [state, setState] = useState<{ project: string; status: ProjectRecipeStatus | null; error: string | null }>({ project: "", status: null, error: null });
  const [chosen, setChosen] = useState<string[]>([]);
  const [model, setModel] = useState("");
  const [actionError, setActionError] = useState<string | null>(null);
  const [acting, setActing] = useState(false);
  const [confirmCleanup, setConfirmCleanup] = useState(false);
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
  const defaultModel = catalog.find((m) => m.default)?.name ?? catalog[0]?.name ?? "";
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
  const canResume = !!run && !running && run.state !== "succeeded" && status.canControl;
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
                    <StepChoice project={project} step={step} model={chosenModel} checked={chosen.includes(step.id)} disabled={!!disabledWhy || acting}
                      onChange={(on) => toggle(step.id, on)} />
                  </StackItem>
                ))}
              </Stack>
            </StackItem>
          )}
          {!running && chosen.includes("model") && catalog.length > 1 && (
            <StackItem>
              <FormSelect id="project-recipe-model" aria-label="Model" value={chosenModel} onChange={(_e, v) => setModel(v)}>
                {catalog.map((m) => <FormSelectOption key={m.name} value={m.name} label={m.displayName} />)}
              </FormSelect>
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
                  <TooltipButton variant="primary" size="sm" disabledReason={disabledWhy ?? (ordered.length === 0 ? "Choose at least one part." : null)} isLoading={acting}
                    onClick={() => void act(() => runProjectRecipe(project, ordered, ordered.includes("model") ? chosenModel : undefined))}>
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
                  <TooltipButton size="sm" variant="danger" disabledReason={disabledWhy} onClick={() => setConfirmCleanup(true)}>Clean up</TooltipButton>
                </FlexItem>
              )}
            </Flex>
          </StackItem>
        </Stack>
        {confirmCleanup && run && (
          <ConfirmActionModal isOpen title="Clean up what the recipe created?" confirmLabel="Clean up" confirmVariant="danger"
            changesIntro={`This removes from project ${project} what the last recipe run created, each part as its own Delete does (storage volumes are kept):`}
            changes={(status.cleanup ?? []).map(titleOf)}
            onConfirm={() => { setConfirmCleanup(false); void act(() => cleanupProjectRecipe(project, run.id)); }}
            onCancel={() => setConfirmCleanup(false)} />
        )}
      </CardBody>
    </Card>
  );
};
