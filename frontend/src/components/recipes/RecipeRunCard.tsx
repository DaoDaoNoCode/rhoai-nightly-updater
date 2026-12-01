import React, { useEffect, useState } from "react";
import {
  ActionList,
  ActionListItem,
  Alert,
  AlertActionLink,
  Card,
  CardBody,
  CardHeader,
  CardTitle,
  Checkbox,
  Content,
  ExpandableSection,
  Flex,
  FlexItem,
  HelperText,
  HelperTextItem,
  Stack,
  StackItem,
  Title,
} from "@patternfly/react-core";
import { useNavigate } from "react-router-dom";
import { resumeRecipe, stopRecipe, toApiError, type ApiError } from "../../services/api";
import type { RecipeRun, RecipeRunStatus, RecipeRunStep } from "../../types";
import { ConfirmActionModal } from "../ConfirmActionModal";
import { OutcomeAlert } from "../OutcomeAlert";
import { RelativeTime } from "../RelativeTime";
import { RunStatusLabel, runStatusText, runStepStatus, type RunStatus } from "../environment/resourceStatus";
import { TooltipButton } from "../TooltipButton";
import { StepProgress, type StepState } from "../environment/StepProgress";
import { shortDigest } from "../../build";
import { formatClock, listText, resumeStep, usually, usuallySentence } from "./recipeForm";
import { RecipeProblems, refusalOf } from "./RecipeReviewModal";

/** Ticks once a second while `active`, so elapsed times stay current. */
function useNow(active: boolean): number {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    if (!active) return;
    setNow(Date.now());
    const id = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(id);
  }, [active]);
  return now;
}

/** The sign-in codes a run stops with before a step (pkg/api sessionProblem). */
const SIGN_IN_CODES = new Set(["sign_in_again", "session_expired"]);

/** A refused Resume started no step; the run's earlier attempts may have done some, which stay. */
const RESUME_PROBLEMS_TITLE = "The run did not resume: this resume started no steps, and what earlier attempts set up stays. Fix this, then resume it.";

/** What the run is now, for its label and its alert. */
export type RunPhase = "running" | "stopping" | "interrupted" | "succeeded" | "failed" | "stopped" | "sign-in";

export function runPhase(status: RecipeRunStatus, run: RecipeRun): RunPhase {
  if (status.running) return status.stopRequested ? "stopping" : "running";
  if (status.interrupted) return "interrupted";
  if (run.state === "running") return "interrupted";
  if (run.state === "succeeded") return "succeeded";
  if (run.state === "failed") return "failed";
  return SIGN_IN_CODES.has(run.errorCode ?? "") ? "sign-in" : "stopped";
}

/** Each phase in the app's run vocabulary (RunStatusLabel), with its longer text where it has one. */
const LABELS: Record<RunPhase, [RunStatus, string?]> = {
  running: ["running"],
  stopping: ["stopping", "Stopping after this step"],
  interrupted: ["interrupted"],
  succeeded: ["done"],
  failed: ["failed"],
  stopped: ["stopped"],
  "sign-in": ["stopped", "Stopped: sign in again"],
};

/** "4 of 8" for a step. */
function stepNumber(run: RecipeRun, step: RecipeRunStep): string {
  return `${run.steps.indexOf(step) + 1} of ${run.steps.length}`;
}

/** "step 4 of 8, S3 storage" for one step; "S3 storage and MLflow" for several. */
function stepsText(run: RecipeRun, steps: RecipeRunStep[]): string {
  return steps.length === 1 ? `step ${stepNumber(run, steps[0])}, ${steps[0].title}` : listText(steps.map((s) => s.title));
}

/**
 * The last recipe run: its steps as they ran, the running step's latest
 * progress and elapsed time, and what to do next. Running: Stop after this
 * step. Ended: the outcome, Resume (it continues where the run stopped;
 * what is set up stays) and Clean up.
 */
export const RecipeRunCard: React.FC<{
  status: RecipeRunStatus;
  run: RecipeRun;
  /** Why a change cannot start now (Resume, Clean up), or null. */
  blocker: string | null;
  /** Why this user cannot change the cluster at all (Stop), or null. */
  permissionReason: string | null;
  onChanged: () => void;
  onClusterBusy: (res: { errorCode?: string }) => void;
  onCleanup: (() => void) | null;
}> = ({ status, run, blocker, permissionReason, onChanged, onClusterBusy, onCleanup }) => {
  // Resume's own refusal of the run's retired model, from the run's status, keeps Resume (not Clean up) off with its reason.
  const resumeBlocker = blocker ?? status.retiredModelProblem ?? null;
  const navigate = useNavigate();
  const phase = runPhase(status, run);
  const live = phase === "running" || phase === "stopping";
  const now = useNow(live);
  const [stopOpen, setStopOpen] = useState(false);
  const [stopping, setStopping] = useState(false);
  const [stopError, setStopError] = useState<ApiError | null>(null);
  const [resumeOpen, setResumeOpen] = useState(false);
  const [resuming, setResuming] = useState(false);
  const [resumeError, setResumeError] = useState<ApiError | null>(null);
  const [reresolve, setReresolve] = useState(false);
  const [doneOpen, setDoneOpen] = useState(false);

  // Steps that do not depend on each other run at the same time (up to three).
  const runningSteps = run.steps.filter((s) => s.status === "running");
  const current = runningSteps[0] ?? null;
  const several = runningSteps.length > 1;
  const failedSteps = run.steps.filter((s) => s.status === "failed");
  const failed = failedSteps[0] ?? null;
  const doneCount = run.steps.filter((s) => s.status === "success" || s.status === "skipped").length;
  const stopLabel = several ? "Stop after the running steps" : "Stop after this step";
  const next = resumeStep(run);
  const name = run.recipe.metadata.name;

  const states: Record<string, StepState> = {};
  for (const s of run.steps) {
    // The run vocabulary (runStepStatus): once the run ended, a step that never started is "Not run", a step still marked running "Interrupted".
    const rs = runStepStatus(s.status, !live);
    if (rs === "waiting") continue;
    if (rs === "not-run") {
      states[s.id] = { status: "skipped", message: runStatusText(rs) };
      continue;
    }
    let message = s.message ?? "";
    if (s.status === "running" && live) {
      const started = s.startedAt ? Date.parse(s.startedAt) : NaN;
      // One line: the current phase, the time so far, one estimate. A clock the
      // phase's own message carries ("(3:10 so far, ...)") is dropped: the line has its own.
      // Each running step's own progress. Without it (another pod's run), the run's latest when it is this row's: only one step
      // runs, and the latest is not another step's end (the runner reports a step's end under that step's ID).
      const latest = status.step;
      const attributable = runningSteps.length === 1 && !!latest && !run.steps.some((o) => o.id === latest.step && o.id !== s.id);
      const own = status.progress?.[s.id]?.message || (attributable ? latest.message : "");
      const fallback = status.remote ? `Running on updater pod ${status.pod || "(unknown)"}` : "The step is starting";
      const progress = (own || fallback).replace(/\s*\([^)]*\d+:\d\d[^)]*\)/g, "").trim();
      const phaseText = /[.!?]$/.test(progress) ? progress : `${progress}.`;
      message = Number.isFinite(started)
        ? `${phaseText} ${formatClock(now - started)} so far; ${usually(s.typicalSeconds, s.maxSeconds)}.`
        : `${phaseText} ${usuallySentence(s.typicalSeconds, s.maxSeconds)}`;
    } else if (s.status === "running") {
      // An interrupted run's record: the step that was running when its updater pod stopped.
      message = `${runStatusText("interrupted")}: it was running when the updater stopped.`;
    }
    // A step found already set up is drawn as done and says so.
    if (rs === "already-set-up" && !message.startsWith(runStatusText(rs))) message = message ? `${runStatusText(rs)}: ${message}` : runStatusText(rs);
    states[s.id] = { status: rs === "failed" || rs === "interrupted" ? "failed" : rs === "running" ? "running" : "success", message };
  }

  const stop = async () => {
    setStopping(true);
    setStopError(null);
    try {
      await stopRecipe();
      setStopOpen(false);
      onChanged();
    } catch (e) {
      setStopError(toApiError(e));
    } finally {
      setStopping(false);
    }
  };

  const resume = async () => {
    setResuming(true);
    setResumeError(null);
    try {
      await resumeRecipe(run.id, reresolve);
      setResumeOpen(false);
      onChanged();
    } catch (e) {
      const err = toApiError(e);
      onClusterBusy(err);
      setResumeError(err);
    } finally {
      setResuming(false);
    }
  };

  // The run starts no other step and ends once the running ones finished (pkg/types RecipeRunStatus ending).
  const ending = live ? status.ending ?? "" : "";
  const [phaseStatus, phaseLabel] = LABELS[phase];
  const labelStatus: RunStatus = ending === "failed" ? "stopping" : phaseStatus;
  const labelText = ending === "failed" ? "Stopping: a step failed" : phase === "stopping" && several ? "Stopping after the running steps" : phaseLabel;
  const runStarted = Date.parse(run.resumedAt || run.startedAt);
  const stopReason = ending ? `No other step starts: the run stops ${runningSteps.length > 0 ? "once the running steps finish" : "now"}.` : phase === "stopping" ? `Stop was asked for: the run stops after ${several ? "the running steps" : "the current step"}.` : status.remote
    ? `Updater pod ${status.pod || "(unknown)"} runs it; only that pod can stop it, and it does when it shuts down.`
    : permissionReason;
  const resumeButton = next && (
    <TooltipButton variant="primary" onClick={() => { setResumeError(null); setReresolve(false); setResumeOpen(true); }} disabledReason={resumeBlocker}>
      Resume
    </TooltipButton>
  );
  // Resume runs every step that is not set up (the steps of independent lanes side by side).
  const notSetUp = listText(run.steps.filter((s) => s.status !== "success" && s.status !== "skipped").map((s) => s.title));
  const continuesAt = next ? `Resume runs the steps that are not set up: ${notSetUp}; what is set up stays.` : "";

  const stepRows = run.steps.map((s) => ({ id: s.id, title: s.title, pending: usuallySentence(s.typicalSeconds, s.maxSeconds) }));
  // A run that ended before its end: the steps done first collapse to one line, so the failed or next step is in view.
  const firstOpen = run.steps.findIndex((s) => s.status !== "success" && s.status !== "skipped");
  const doneFirst = !live && phase !== "succeeded" && firstOpen > 0 ? firstOpen : 0;
  // While a run ends after a failure, its alert says the failed step's message; once ended, each failed step says its own.
  const shownElsewhere = live && ending === "failed" && failedSteps.length === 1 ? failed?.message : undefined;

  let outcome: React.ReactNode = null;
  switch (phase) {
    case "succeeded":
      outcome = (
        <Alert variant="success" isInline component="p" isLiveRegion title={run.stopReason || `Every step of ${name} is set up.`}
          actionLinks={<AlertActionLink onClick={() => navigate(run.project ? `/test-resources?project=${encodeURIComponent(run.project.name)}` : "/test-resources")}>Open Environment</AlertActionLink>}>
          {run.project
            ? run.steps.some((s) => s.id === "workbench")
              ? `Project ${run.project.name} is set up. Its workbench may still be starting: the Workbench tab shows when it runs.`
              : `Project ${run.project.name} is set up.`
            : "What it set up is on the Environment page."}
          {run.steps.some((s) => s.id === "dashboard-dev") && " The dashboard runs a Dashboard Dev build: its operator stays out of Platform management, and RHOAI updates wait, until you revert it on the Dashboard Dev page."}
        </Alert>
      );
      break;
    case "failed":
      // The failed step's own message: the title already names the step.
      outcome = (
        <OutcomeAlert result={{ success: false, message: failedSteps.length > 0 && failedSteps.every((f) => !!f.message) ? (failedSteps.length > 1 ? "Each failed step below says why." : "The failed step below says why.") : run.stopReason || "The run failed.", errorCode: run.errorCode, logs: null }}
          failedTitle={failedSteps.length > 1 ? `${failedSteps.length} steps failed: ${listText(failedSteps.map((s) => s.title))}`
            : failed ? `Step ${stepNumber(run, failed)} failed: ${failed.title}` : "The run failed"} />
      );
      break;
    case "sign-in":
      outcome = (
        <Alert variant="warning" isInline component="p" isLiveRegion title="Sign in again, then Resume"
          // The user menu's Log out: oauth-proxy's sign_out clears its session cookie (App).
          actionLinks={<AlertActionLink component="a" href="/oauth/sign_out">Log out</AlertActionLink>}>
          {/* The backend's reason names the step and says what to do ("Stopped before S3 storage: Your sign-in expires ..., then Resume."). */}
          {run.stopReason || <>The run stopped: your sign-in ended or expires before the next steps could finish. None of them started. Log out and log in again, then Resume.</>}
        </Alert>
      );
      break;
    case "stopped":
      outcome = (
        <Alert variant="info" isInline component="p" isLiveRegion title={run.errorCode === "restart" ? "Stopped: the updater was restarting" : "Stopped"}>
          {run.stopReason}
        </Alert>
      );
      break;
    case "interrupted":
      outcome = (
        <Alert variant="warning" isInline component="p" isLiveRegion title="The run was interrupted">
          {run.pod ? `The updater pod ${run.pod}` : "The updater"} stopped{current ? ` during ${stepsText(run, runningSteps)}` : ""}, before the run ended
          (a crash, a forced restart or a lost node). Nothing resumes by itself. Resume runs the steps again: each checks the cluster
          first, so what is set up stays.
        </Alert>
      );
      break;
    case "running":
    case "stopping": {
      // Steps still run, but no other starts: say so now, not only when the run ends.
      if (!ending && phase !== "stopping") break;
      const finishing = runningSteps.length > 0
        ? `${listText(runningSteps.map((s) => s.title))} ${runningSteps.length > 1 ? "finish" : "finishes"} first, then the run stops.`
        : "the run stops now.";
      const resumeLine = "Resume runs the steps that are not set up.";
      if (ending === "failed") {
        const why = failedSteps.length === 1 ? failedSteps[0].message : "";
        outcome = (
          <Alert variant="warning" isInline component="p" isLiveRegion
            title={`${listText(failedSteps.map((s) => s.title)) || "A step"} failed`}>
            {why ? `${why.replace(/\.?\s*$/, ".")} ` : ""}No other step starts; {finishing} {resumeLine}
          </Alert>
        );
      } else if (ending === "gate") {
        outcome = (
          <Alert variant="warning" isInline component="p" isLiveRegion title="Stopping before the next steps">
            Your sign-in or permission no longer allows a new step, so no other step starts; {finishing} Log in again if asked, then Resume.
          </Alert>
        );
      } else {
        const warn = ending === "timeout" || ending === "lock_lost" || ending === "internal" || ending === "record";
        const title = ending === "restart" ? "Stopping: the updater is restarting"
          : ending === "internal" ? "Stopping: an internal error in the updater"
            : ending === "record" ? "Stopping: the run's record cannot be saved"
              : warn ? "Stopping" : "Stopping as asked";
        outcome = (
          <Alert variant={warn ? "warning" : "info"} isInline component="p" isLiveRegion title={title}>
            No other step starts; {finishing} {resumeLine}
          </Alert>
        );
      }
      break;
    }
  }

  return (
    <Card>
      <CardHeader>
        <Flex gap={{ default: "gapMd" }} alignItems={{ default: "alignItemsCenter" }}>
          <FlexItem><CardTitle><Title headingLevel="h2" size="xl">{live ? "Recipe" : "Last run of recipe"} {name}</Title></CardTitle></FlexItem>
          <FlexItem><RunStatusLabel status={labelStatus} text={labelText} /></FlexItem>
        </Flex>
      </CardHeader>
      <CardBody>
        <Stack hasGutter>
          <StackItem>
            <Content component="p" className="pf-v6-u-text-color-subtle">
              Started by {run.user || "someone"} <RelativeTime date={run.startedAt} size="inherit" />
              {run.resumedAt && <>, resumed <RelativeTime date={run.resumedAt} size="inherit" /></>}
              {run.finishedAt && !live && <>, ended <RelativeTime date={run.finishedAt} size="inherit" /></>}
              {run.project && <>. Project {run.project.name}{run.project.owned ? ", created by the recipe" : ""}</>}
              {run.pinned && <>. Build {run.pinned.tag ? `${run.pinned.tag} ` : ""}<code>{shortDigest(run.pinned.digest)}</code></>}.
            </Content>
          </StackItem>
          {live && (
            <StackItem>
              <Content component="p">
                {status.remote ? `Running on updater pod ${status.pod || "(unknown)"}` : "Running"} for {Number.isFinite(runStarted) ? formatClock(now - runStarted) : "a while"}:
                {` ${doneCount} of ${run.steps.length} steps done`}{runningSteps.length > 0 ? `; running: ${runningSteps.map((s) => s.title).join(", ")}` : ""}.
                Steps that do not depend on each other run at the same time. The steps run on the updater: you can leave this page or close the
                browser and come back. Logging out does not stop the run; {stopLabel} does. Teammates cannot change this cluster until it ends.
              </Content>
            </StackItem>
          )}
          {/* The outcome and what to do next come first, above the steps: on a long run a failure is not at the bottom. */}
          {outcome && <StackItem>{outcome}</StackItem>}
          {!live && next && phase !== "succeeded" && <StackItem><Content component="p">{continuesAt}</Content></StackItem>}
          {(live || resumeButton || onCleanup) && (
            <StackItem>
              <ActionList>
                {live && (
                  <ActionListItem>
                    <TooltipButton variant="secondary" onClick={() => { setStopError(null); setStopOpen(true); }} disabledReason={stopReason}>
                      {stopLabel}
                    </TooltipButton>
                  </ActionListItem>
                )}
                {!live && resumeButton && phase !== "succeeded" && <ActionListItem>{resumeButton}</ActionListItem>}
                {!live && onCleanup && (
                  <ActionListItem>
                    <TooltipButton variant={phase === "succeeded" ? "secondary" : "link"} onClick={onCleanup} disabledReason={blocker}>
                      Clean up what the recipe set up
                    </TooltipButton>
                  </ActionListItem>
                )}
              </ActionList>
            </StackItem>
          )}
          {/* Why the buttons are off, visible and not only on hover. */}
          {(live ? stopReason : resumeButton ? resumeBlocker : onCleanup ? blocker : null) && (
            <StackItem>
              <HelperText><HelperTextItem>{live ? stopReason : resumeButton ? resumeBlocker : blocker}</HelperTextItem></HelperText>
            </StackItem>
          )}
          {doneFirst > 1 ? (
            <>
              <StackItem>
                <ExpandableSection toggleText={`${doneFirst} steps done`} isExpanded={doneOpen} onToggle={(_e, v) => setDoneOpen(v)} isIndented>
                  <StepProgress idPrefix="recipe-run" aria-label={`Recipe ${name}: steps done`} states={states} running={live}
                    steps={stepRows.slice(0, doneFirst)} />
                </ExpandableSection>
              </StackItem>
              <StackItem>
                <StepProgress idPrefix="recipe-run" aria-label={`Recipe ${name}: steps`} states={states} running={live}
                  steps={stepRows.slice(doneFirst)} shownElsewhere={shownElsewhere} />
              </StackItem>
            </>
          ) : (
            <StackItem>
              <StepProgress idPrefix="recipe-run" aria-label={`Recipe ${name}: steps`} states={states} running={live}
                steps={stepRows} shownElsewhere={shownElsewhere} />
            </StackItem>
          )}
        </Stack>
      </CardBody>
      <ConfirmActionModal
        isOpen={stopOpen}
        title={`${stopLabel}?`}
        changes={[]}
        summary={
          <Content component="p">
            {several ? `The running steps, ${listText(runningSteps.map((s) => s.title))}, finish` : current ? `Step ${stepNumber(run, current)}, ${current.title}, finishes` : "The running step finishes"}
            , then the run stops and the cluster is free for others. No other step starts. What is set up stays; Resume continues from there.
          </Content>
        }
        confirmLabel={stopLabel}
        isLoading={stopping}
        onConfirm={() => void stop()}
        onCancel={() => setStopOpen(false)}
      >
        {stopError && (
          <Alert variant={stopError.errorCode === "not_running" ? "info" : "danger"} isInline component="p"
            title={stopError.errorCode === "not_running" ? "The run is not running in this updater pod" : "Could not ask the run to stop"}>
            {stopError.message}
          </Alert>
        )}
      </ConfirmActionModal>
      <ConfirmActionModal
        isOpen={resumeOpen}
        title={`Resume recipe ${name}?`}
        changes={[]}
        summary={
          <Stack hasGutter>
            <StackItem>
              <Content component="p">
                {next ? `It runs the steps that are not set up: ${notSetUp}. ` : ""}Each step checks the cluster first, so what is set
                up stays and is not done again.
              </Content>
            </StackItem>
            {status.retiredModel && <StackItem><Content component="p">{status.retiredModelAdvice ?? <>This run sets up {status.retiredModel}, which is retired from the catalog: Resume finishes only where this tool already has that model in the run&apos;s project, and leaves it as it was set up.</>}</Content></StackItem>}
            <StackItem><Content component="p">Teammates cannot change this cluster until the run ends.</Content></StackItem>
          </Stack>
        }
        choice={run.pinned && (run.recipe.spec.rhoai.build === "latest" || !!run.recipe.spec.rhoai.build.tag) ? (
          <Checkbox id="recipe-reresolve" label="Look up the newest build again" isChecked={reresolve} onChange={(_e, v) => setReresolve(v)}
            description={`Off: the run keeps the build it looked up when it started, ${run.pinned?.tag ? `${run.pinned.tag} ` : ""}${shortDigest(run.pinned?.digest) ?? ""}.`} />
        ) : undefined}
        confirmLabel="Resume"
        isLoading={resuming}
        onConfirm={() => void resume()}
        onCancel={() => setResumeOpen(false)}
      >
        {resumeError && (refusalOf(resumeError).problems.length > 0 ? <RecipeProblems problems={refusalOf(resumeError).problems} title={RESUME_PROBLEMS_TITLE} /> : (
          <Alert variant={resumeError.errorCode === "cluster_busy" ? "warning" : "danger"} isInline component="p"
            title={resumeError.errorCode === "cluster_busy" ? "Another operation is changing this cluster" : "The run did not resume"}>
            {resumeError.message}
          </Alert>
        ))}
      </ConfirmActionModal>
    </Card>
  );
};
