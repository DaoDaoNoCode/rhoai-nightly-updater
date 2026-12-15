import React, { useCallback, useEffect, useRef, useState } from "react";
import { linkTo } from "../components/NavigationActions";
import {
  ActionGroup,
  Alert,
  Button,
  Card,
  CardBody,
  CardHeader,
  CardTitle,
  Content,
  EmptyState,
  EmptyStateActions,
  EmptyStateBody,
  EmptyStateFooter,
  EmptyStateVariant,
  Form,
  FormGroup,
  HelperText,
  HelperTextItem,
  List,
  ListItem,
  PageSection,
  Radio,
  Spinner,
  Stack,
  StackItem,
  TextInput,
  Title,
} from "@patternfly/react-core";
import CubesIcon from "@patternfly/react-icons/dist/esm/icons/cubes-icon";
import ExternalLinkAltIcon from "@patternfly/react-icons/dist/esm/icons/external-link-alt-icon";
import type { DashboardContainerBuild, DashboardDevImage, DashboardOverride, DashboardState, OperationResponse } from "../types";
import {
  assistRolloutFor,
  deployDashboardLatestMain,
  deployDashboardPR,
  getDashboardState,
  revertDashboard,
  toApiError,
  trackFeature,
  type ApiError,
} from "../services/api";
import { usePolling } from "../hooks/usePolling";
import { useDashboardBuilds } from "../hooks/useDashboardBuilds";
import { PageHeader } from "../components/PageHeader";
import { LoadErrorAlert } from "../components/LoadErrorAlert";
import { PageErrorState, PageLoading } from "../components/PageStates";
import { StatusLabel } from "../components/StatusLabel";
import { TechnicalDetails, TruncatedText } from "../components/LongText";
import { DashboardImages } from "../components/DashboardImages";
import { DashboardSessionPanel, flavorName, sessionTitle } from "../components/DashboardSessionPanel";
import { ConfirmActionModal } from "../components/ConfirmActionModal";
import { TooltipButton } from "../components/TooltipButton";
import { COMPONENTS_POLL_MS } from "../constants";
import { errorResult } from "../outcomes";
import { OutcomeAlert } from "../components/OutcomeAlert";
import { formatRelativeTime } from "../utils";
import { useClusterBusyHandler, useDashboardOverride, useMutationBlocker } from "../state/AppInfo";
import { dashboardOperatorLabel } from "../components/dashboardOperator";
import { useLatestRequest } from "../hooks/useLatestRequest";

/**
 * Container states that do not clear without a change (image, config or
 * crash fix). Mirrors terminalWaitingReasons in
 * pkg/cluster/internal/envkit/workload_pods.go.
 */
const TERMINAL_WAITING_REASONS = new Set([
  "ImagePullBackOff", "InvalidImageName", "ErrImageNeverPull", "CrashLoopBackOff",
  "CreateContainerConfigError", "CreateContainerError", "RunContainerError",
]);

/** Dashboard containers the server reports as stuck (ProgressDeadlineExceeded) or unable to start. */
export function blockedDashboardImages(state: DashboardState | null): DashboardDevImage[] {
  return (state?.devImages ?? []).filter((i) => !i.ready && (!!i.rolloutStuck || TERMINAL_WAITING_REASONS.has(i.waitingReason ?? "")));
}

type Action = "pr" | "main" | "revert" | "assist";

/** The override for a 404 dashboard_not_deployed body (B4 sends it while the operator is overridden). */
function overrideFromError(err: ApiError): DashboardOverride | undefined {
  const details = err.details as { override?: DashboardOverride } | undefined;
  return details?.override?.active ? details.override : undefined;
}

export function isNotDeployed(err: ApiError | null): boolean {
  return !!err && (err.errorCode === "dashboard_not_deployed" || (err.status === 404 && err.errorCode === "not_found"));
}

/** A build whose floating tag moved on: what to say, and the deploy that picks it up. */
export interface NewerBuildNotice {
  /** Stable and unique among the notices (a React key). */
  key: string;
  text: string;
  /** The action link's words ("Deploy PR #222 again"). */
  action: string;
  /** The build's own values; with a recorded session the page deploys the session's instead. */
  target: { kind: "pr" | "main"; pr?: number; flavor?: string };
}

/** One deploy: what, which flavor and which operator build. */
export interface DeployRequest {
  kind: "pr" | "main";
  pr: number;
  flavor: string;
  operatorBuild: "installed" | "build";
}

/**
 * One notice per build whose floating tag moved on ("A newer RHOAI main
 * build exists for 2 containers."), with the deploy that picks the latest
 * digest up. With a session (sessionFlavor given) the notices group by
 * what runs (the PR or main) and name the session's flavor: a container
 * that fell back to the other flavor's tag does not offer to switch the
 * session's flavor. Without one, they group by the build's flavor too.
 */
export function newerBuildNotices(builds: DashboardContainerBuild[], images: DashboardDevImage[] = [], sessionFlavor?: string | null): NewerBuildNotice[] {
  // Only builds that describe an image still running: after a deploy, the
  // previous image's details stay until the next fetch.
  const running = new Set(images.map((i) => `${i.deployment}/${i.container}@${i.currentImage}`));
  const groups = new Map<string, { build: DashboardContainerBuild; count: number }>();
  for (const b of builds) {
    if (!b.newer || (images.length > 0 && !running.has(`${b.deployment}/${b.container}@${b.image}`))) continue;
    const key = sessionFlavor !== undefined ? `${b.running}:${b.pr ?? 0}` : `${b.running}:${b.pr ?? 0}:${b.flavor ?? ""}`;
    const g = groups.get(key);
    if (g) g.count += 1;
    else groups.set(key, { build: b, count: 1 });
  }
  return [...groups.entries()].map(([key, { build, count }]) => {
    const containers = `${count} container${count === 1 ? "" : "s"}`;
    if (build.running === "pr") {
      return { key, text: `PR #${build.pr} has a newer build for ${containers}.`, action: `Deploy PR #${build.pr} again`, target: { kind: "pr", pr: build.pr, flavor: build.flavor } };
    }
    const flavor = (sessionFlavor || build.flavor) === "odh" ? "ODH" : "RHOAI";
    return { key, text: `A newer ${flavor} main build exists for ${containers}.`, action: "Deploy latest main again", target: { kind: "main", flavor: build.flavor } };
  });
}

export const DashboardDevPage: React.FC = () => {
  // One source for every cluster change: permissions, session and the global
  // operation lock (R4b c, N1).
  const blocker = useMutationBlocker();
  const onBusy = useClusterBusyHandler();
  const { refresh: refreshOverride, watch: watchDashboardState, beginRead: beginDashboardRead, report: reportDashboardState } = useDashboardOverride();
  // This page polls GET /api/dashboard/state more often than the app does:
  // the app takes this page's answers instead of reading it too.
  useEffect(() => watchDashboardState(), [watchDashboardState]);
  const [dashState, setDashState] = useState<DashboardState | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<ApiError | null>(null);
  const [lastRefreshed, setLastRefreshed] = useState<Date | null>(null);

  const [prNumber, setPrNumber] = useState("");
  // What to deploy: one choice and one Deploy button (the PR number is checked on Deploy).
  const [target, setTarget] = useState<"pr" | "main">("pr");
  const [prChecked, setPrChecked] = useState(false);
  const [flavor, setFlavor] = useState<string | null>(null);
  const [operatorBuild, setOperatorBuild] = useState<"installed" | "build">("installed");
  const [running, setRunning] = useState<Action | null>(null);
  const [confirm, setConfirm] = useState<Action | null>(null);
  // A "Deploy ... again" from a newer-build notice, staged apart from the form: Cancel leaves the form's draft as it was.
  const [staged, setStaged] = useState<DeployRequest | null>(null);
  // The PR a deploy waits for (the form may change meanwhile).
  const [waitingPR, setWaitingPR] = useState<number | null>(null);
  const [waitingFor, setWaitingFor] = useState<"main" | "pr" | "revert" | null>(null);
  const [result, setResult] = useState<OperationResponse | null>(null);
  const stateRequest = useLatestRequest();
  const inFlight = useRef(0);
  const mounted = useRef(true);
  useEffect(() => {
    mounted.current = true;
    return () => { mounted.current = false; };
  }, []);

  const parsedPR = Number(prNumber);
  const validPR = /^\d+$/.test(prNumber) && Number.isSafeInteger(parsedPR) && parsedPR > 0;

  const fetchState = useCallback(async (background = false) => {
    const ticket = stateRequest.start();
    const read = beginDashboardRead();
    inFlight.current++;
    if (!background) setLoading(true);
    try {
      const s = await getDashboardState(ticket.signal);
      if (!ticket.isLatest()) return;
      reportDashboardState(read, s);
      setDashState(s);
      setError(null);
      setLastRefreshed(new Date());
    } catch (e) {
      if (!ticket.isLatest()) return;
      const err = toApiError(e, "Could not load the dashboard state");
      reportDashboardState(read, err);
      setError(err);
      // "Not deployed" is a state: drop the old data. Other errors keep it (shown as stale).
      if (isNotDeployed(err)) setDashState(null);
    } finally {
      inFlight.current--;
      if (ticket.isLatest()) setLoading(false);
    }
  }, [stateRequest, beginDashboardRead, reportDashboardState]);

  useEffect(() => { void fetchState(); }, [fetchState]);

  const busy = !!running || !!waitingFor;
  usePolling(() => (inFlight.current > 0 ? undefined : fetchState(true)), {
    delay: busy ? 5000 : COMPONENTS_POLL_MS,
    restartKey: busy,
  });

  // The commit of each PR/main build and its distance from main: a slower
  // read (registry, GitHub) kept out of the polled state; never an error here.
  const buildDetails = useDashboardBuilds(dashState);

  // Finish waiting when the server shows the requested state. A stuck
  // rollout is reported by the server (ProgressDeadlineExceeded), so there
  // is no client-side timer that a reload would reset (A04-7).
  useEffect(() => {
    if (!waitingFor || !dashState || running) return;
    // Stop waiting as soon as the server reports a rollout that cannot
    // finish on its own: ProgressDeadlineExceeded, or a container in a
    // terminal waiting state (ImagePullBackOff...), not only after 10 minutes.
    if (dashState.rolloutStuck || blockedDashboardImages(dashState).length > 0) {
      setWaitingFor(null);
      return;
    }
    const ready = dashState.operatorAvailable ? dashState.allDevImagesReady : dashState.podReady && !dashState.rolloutPending;
    if (!ready) return;
    const matches = !dashState.operatorAvailable || dashState.devImagesMatchTarget !== false;
    if (waitingFor === "pr" && matches && dashState.isCustomPR && dashState.prNumber === waitingPR) {
      setWaitingFor(null);
      setResult((prev) => ({ success: true, message: `PR #${dashState.prNumber} is running and every dashboard container is ready. Revert after testing.`, logs: prev?.logs ?? [] }));
    } else if (waitingFor === "main" && matches && dashState.devMode === "main" && !dashState.managed) {
      setWaitingFor(null);
      setResult((prev) => ({ success: true, message: "Latest main is running and every dashboard container is ready. Revert after testing.", logs: prev?.logs ?? [] }));
    } else if (waitingFor === "revert" && (dashState.operatorAvailable ? dashState.managed && dashState.defaultImagesRestored : !dashState.isCustomPR)) {
      setWaitingFor(null);
      setPrNumber("");
      const manager = dashState.override?.platformModule ? `PlatformModule ${dashState.override.platformModule}` : "the Platform";
      setResult((prev) => ({ success: true, message: `The dashboard runs the installed release again, and ${manager} manages the dashboard operator.`, logs: prev?.logs ?? [] }));
    }
  }, [waitingFor, dashState, running, waitingPR]);

  // The app-wide override (global banner, the Update dialog's "Revert
  // Dashboard Dev and update") follows each change here at once (N2).
  const wasWaiting = useRef(false);
  useEffect(() => {
    if (wasWaiting.current && !waitingFor) refreshOverride();
    wasWaiting.current = !!waitingFor;
  }, [waitingFor, refreshOverride]);

  useEffect(() => {
    document.title = "Dashboard Dev — RHOAI Nightly Updater";
  }, []);

  const notDeployed = isNotDeployed(error);
  const override = dashState?.override ?? (error ? overrideFromError(error) : undefined);
  const sessionActive = !!override?.active || !!dashState?.isDevMode || !!dashState?.isCustomPR || !!dashState?.operatorPaused || (!!dashState && !dashState.managed);
  const flavors = dashState?.availableFlavors ?? [];
  const chosenFlavor = flavor ?? dashState?.defaultFlavor ?? "rhoai";
  const containers = dashState?.devImages?.length ?? 0;
  const legacy = !!dashState && !dashState.operatorAvailable;
  // Both are discovered by the backend: the applications namespace from the
  // DSCInitialization, the operator from its RBAC (dashboard-operator on 3.6).
  const appsNS = dashState?.namespace || override?.operatorNamespace || "";
  const nsLabel = appsNS || "the applications namespace";
  const operatorName = dashState?.operatorName ?? override?.operatorName;
  const operatorLabel = dashboardOperatorLabel(operatorName);
  /** operatorLabel at the start of a sentence. */
  const OperatorLabel = operatorLabel.charAt(0).toUpperCase() + operatorLabel.slice(1);
  const operatorRef = operatorName ? `${dashState?.operatorNamespace ?? override?.operatorNamespace ?? nsLabel}/${operatorName}` : operatorLabel;
  /** The operator's Deployment in a sentence: its name as code when known, else the words. */
  const operatorDeployment = operatorName ? <>Deployment <code>{operatorRef}</code></> : <>{OperatorLabel}&apos;s Deployment</>;
  const operatorTarget = operatorName ? <code>{operatorRef}</code> : <>{operatorLabel}</>;

  const run = async (action: Action, req: DeployRequest | null = null) => {
    setConfirm(null);
    setStaged(null);
    setRunning(action);
    setResult(null);
    setWaitingFor(null);
    let res: OperationResponse;
    try {
      if (action === "pr" && req) {
        trackFeature("deploy_pr");
        setWaitingPR(req.pr);
        res = await deployDashboardPR(req.pr, flavors.length > 1 ? req.flavor : undefined, legacy ? undefined : req.operatorBuild);
      } else if (action === "main" && req) {
        trackFeature("deploy_dashboard_main");
        res = await deployDashboardLatestMain(flavors.length > 1 ? req.flavor : undefined, req.operatorBuild);
      } else if (action === "revert") {
        trackFeature("revert_dashboard");
        res = await revertDashboard();
      } else {
        trackFeature("assist_rollout");
        res = await assistRolloutFor({ namespace: appsNS, deployment: "rhods-dashboard" });
      }
    } catch (e) {
      res = errorResult(e, "The request failed");
    }
    // A cluster_busy refusal names the running operation: show it and lock at once.
    onBusy(res);
    if (res.success) refreshOverride();
    if (!mounted.current) return;
    setResult(res);
    if (res.success && action !== "assist") setWaitingFor(action);
    // A new deploy or a revert starts the form's check over.
    if (res.success) setPrChecked(false);
    setRunning(null);
    void fetchState(true);
  };

  const mutateReason = (needsOperator: boolean): string | null => {
    if (blocker) return blocker;
    if (running) return "Another Dashboard Dev action is running.";
    if (waitingFor) return "Waiting for the last change to roll out.";
    if (needsOperator && dashState?.operatorError) return `The state of ${operatorLabel} cannot be read.`;
    if (needsOperator && !dashState) return "The dashboard state is not loaded.";
    return null;
  };

  /** The PlatformModule that manages the operator (RHOAI 3.7 and later), else undefined. */
  const platformModule = override?.platformModule;
  const sessionOwner = override?.startedBy ? `${override.startedBy}'s session (${override.startedAt ? formatRelativeTime(override.startedAt) : "start unknown"})` : "the active session";
  // The image tags of a build, as code; the words around them are not.
  const tagsFor = ({ kind, pr, flavor: f }: DeployRequest): React.ReactNode => {
    const n = kind === "pr" ? `${pr}` : "";
    if (legacy || f === "odh") return <code>{kind === "pr" ? `pr-${n}` : "main"}</code>;
    return kind === "pr"
      ? <><code>odh-pr-{n}</code> (or <code>pr-{n}</code> where no Konflux build exists)</>
      : <><code>odh-stable</code> (or <code>main</code> where no Konflux build exists)</>;
  };

  const deployChanges = (req: DeployRequest): React.ReactNode[] => legacy ? [
    <>Deployment <code>{nsLabel}/rhods-dashboard</code> runs the {tagsFor(req)} image and is marked <code>opendatahub.io/managed: &quot;false&quot;</code> so the operator leaves it alone until you revert.</>,
  ] : [
    platformModule
      ? <>{operatorDeployment} is opted out of management (<code>opendatahub.io/managed: &quot;false&quot;</code>), and PlatformModule <code>{platformModule}</code> is asked to reconcile once (annotation <code>rhoai-nightly-updater/reconcile-requested</code>, removed again afterwards) so it lets go of it; it then leaves it alone until you revert.</>
      : <>{operatorDeployment} is opted out of Platform management (<code>opendatahub.io/managed: &quot;false&quot;</code>); the Platform then leaves it alone until you revert.</>,
    <>Its image variables for all {containers || "the"} dashboard containers are set: those with a {tagsFor(req)} build get it (pinned by digest); the others keep their release image. {OperatorLabel} then rolls the dashboard out itself.</>,
    req.operatorBuild === "build"
      ? <>{OperatorLabel} itself runs the <code>odh-dashboard-operator</code> build of {tagsFor(req)} (pinned by digest), with the installed release&apos;s CRDs and RBAC.</>
      : <>{OperatorLabel} keeps the installed operator image.</>,
    ...(sessionActive ? [<>This replaces {sessionOwner}.</>] : []),
  ];

  // What the dashboard runs now: a build in a session is information (blue), not a warning.
  const status = (() => {
    if (!dashState) return null;
    if (running && running !== "assist") return <StatusLabel status="progress">Applying</StatusLabel>;
    if (dashState.operatorError) return <StatusLabel status="warning">Status unavailable</StatusLabel>;
    if (dashState.rolloutStuck) return <StatusLabel status="danger">Rollout stuck</StatusLabel>;
    if (dashState.rolloutPending || (dashState.operatorAvailable && !dashState.allDevImagesReady)) return <StatusLabel status="progress">Rolling out</StatusLabel>;
    if (sessionActive && override) return <StatusLabel status="info">Deployed: {sessionTitle(override)}</StatusLabel>;
    if (sessionActive) return <StatusLabel status="info">Deployed: {dashState.devMode === "main" ? "Latest main" : dashState.prNumber ? `PR #${dashState.prNumber}` : "Custom images"}</StatusLabel>;
    return <StatusLabel status="success">Installed release</StatusLabel>;
  })();

  const mainReason = dashState && !dashState.operatorAvailable
    ? `Latest main needs the dashboard module's operator (RHOAI 3.5 or later); this cluster has none${dashState.noOperatorReason ? ` (${dashState.noOperatorReason})` : ""}.`
    : null;
  const chosen = mainReason ? "pr" : target;
  // The server's own refusal on the operator's state (stale or paused session, opt-out outside the tool), as Deploy words it.
  const deployReason = mutateReason(true) ?? override?.deployBlockedReason ?? null;
  const revertReason = blocker ?? (running ? "Another Dashboard Dev action is running." : null);
  const prError = !validPR && (prNumber !== "" || prChecked) ? (prNumber === "" ? "Enter a pull request number." : "Enter a positive whole number.") : null;
  const chooseTarget = (t: "pr" | "main") => {
    setTarget(t);
    setPrChecked(false);
  };
  const deploy = () => {
    if (chosen === "pr" && !validPR) {
      setPrChecked(true);
      return;
    }
    setStaged(null);
    setConfirm(chosen);
  };
  // A recorded session is what "again" deploys: its mode, PR, flavor and operator build.
  const session: DeployRequest | null = override?.active && override.sessionRecorded && (override.mode === "main" || (override.mode === "pr" && !!override.prNumber))
    ? { kind: override.mode === "pr" ? "pr" : "main", pr: override.prNumber ?? 0, flavor: override.flavor || dashState?.defaultFlavor || "rhoai", operatorBuild: override.operatorBuild === "build" ? "build" : "installed" }
    : null;
  const newerNotices = newerBuildNotices(buildDetails.builds, dashState?.devImages ?? [], session ? session.flavor : undefined);
  // A notice's action: the same deploy again, staged apart from the form; the build's values only without a session.
  const redeploy = (t: NewerBuildNotice["target"]) => {
    setStaged(session ?? { kind: t.kind, pr: t.pr ?? 0, flavor: t.flavor || dashState?.defaultFlavor || "rhoai", operatorBuild: "installed" });
    setConfirm(session?.kind ?? t.kind);
  };
  // What the open deploy dialog deploys: the staged one, else the form's.
  const pendingDeploy: DeployRequest | null = confirm === "pr" || confirm === "main"
    ? staged ?? { kind: confirm, pr: parsedPR, flavor: chosenFlavor, operatorBuild }
    : null;
  const noticeAlerts = newerNotices.map((n) => (
    <Alert key={n.key} variant="info" isInline component="p" title={n.text}
      actionLinks={<TooltipButton variant="link" isInline disabledReason={deployReason} onClick={() => redeploy(n.target)}>{session ? (session.kind === "pr" ? `Deploy PR #${session.pr} again` : "Deploy latest main again") : n.action}</TooltipButton>} />
  ));

  return (
    <>
      <PageHeader
        title="Dashboard Dev"
        description="Run an odh-dashboard pull request or the latest main build in this cluster's RHOAI, then revert to the release."
        lastRefreshed={lastRefreshed}
        loading={loading}
        onRefresh={() => { setResult(null); void fetchState(); buildDetails.refresh(); }}
      />

      {error && !notDeployed && dashState && (
        <LoadErrorAlert error={error} genericTitle="Could not load the dashboard state" onRetry={() => void fetchState()} stale />
      )}
      {error && !notDeployed && !dashState && (
        <PageErrorState error={error} title="Can't load the dashboard state" onRetry={() => void fetchState()} />
      )}
      {!dashState && !error && loading && <PageLoading title="Loading the dashboard state" />}

      {/* An overridden dashboard operator is shown (with Revert) even when the dashboard itself is gone. */}
      {override?.active && (
        <PageSection>
          <DashboardSessionPanel
            override={override}
            dashboardURL={dashState?.dashboardURL}
            revertDisabledReason={blocker ?? (running ? "Another Dashboard Dev action is running." : null)}
            reverting={running === "revert"}
            onRevert={() => setConfirm("revert")}
            notices={noticeAlerts}
          />
        </PageSection>
      )}

      {notDeployed && (
        <PageSection isFilled>
          <EmptyState headingLevel="h2" icon={CubesIcon} titleText="The RHOAI dashboard is not deployed" variant={EmptyStateVariant.lg}>
            <EmptyStateBody>
              The dashboard appears once RHOAI is installed and the DataScienceCluster has the dashboard set
              to <code>Managed</code>.
              {error?.message && <TechnicalDetails text={error.message} toggleText="Show the server's answer" />}
            </EmptyStateBody>
            <EmptyStateFooter>
              <EmptyStateActions>
                <Button variant="primary" component={linkTo("/components")}>Open Components</Button>
              </EmptyStateActions>
              <EmptyStateActions>
                <Button variant="link" component={linkTo("/")}>Install RHOAI from the Status page</Button>
              </EmptyStateActions>
            </EmptyStateFooter>
          </EmptyState>
        </PageSection>
      )}

      {!notDeployed && dashState && (
        <PageSection isFilled>
          <Stack hasGutter>
            {result && (
              <StackItem>
                <OutcomeAlert result={result} failedTitle="The action failed" onClose={() => setResult(null)} logs />
              </StackItem>
            )}

            {dashState.rolloutStuck && (
              <StackItem>
                <Alert variant="danger" title="The dashboard rollout is stuck" isInline isLiveRegion component="p">
                  <Content component="p" className="pf-v6-u-text-break-word">{dashState.stuckReason || "A dashboard Deployment reports ProgressDeadlineExceeded."}</Content>
                  <Content component="p">Its progress deadline passed, so Kubernetes stopped waiting for it. Revert to restore the release images, or deploy another build.</Content>
                </Alert>
              </StackItem>
            )}

            {!dashState.rolloutStuck && blockedDashboardImages(dashState).length > 0 && (
              <StackItem>
                <Alert variant="danger" title="A dashboard container cannot start" isInline isLiveRegion component="p">
                  <List>
                    {blockedDashboardImages(dashState).map((i) => (
                      <ListItem key={`${i.deployment}/${i.container}`}>
                        <code>{i.deployment}/{i.container}</code>: {i.waitingReason}
                        {i.waitingMessage && <span className="pf-v6-u-text-break-word"> ({i.waitingMessage})</span>}
                      </ListItem>
                    ))}
                  </List>
                  <Content component="p">This does not clear on its own. Revert to restore the release images, or deploy another build.</Content>
                </Alert>
              </StackItem>
            )}

            <StackItem>
              <Card>
                <CardHeader actions={status ? { actions: status, hasNoOffset: true } : undefined}>
                  <CardTitle><Title headingLevel="h2" size="lg">Deploy a dashboard build</Title></CardTitle>
                </CardHeader>
                <CardBody>
                  <Stack hasGutter>
                    <StackItem>
                      <Content component="p" className="pf-v6-u-text-color-subtle">
                        Replace the dashboard on this cluster with the latest main build or with the images a pull request
                        published. Every user of the cluster sees it until someone reverts.
                      </Content>
                    </StackItem>
                    {dashState.operatorError && (
                      <StackItem>
                        <Alert variant="warning" title={`Cannot read ${operatorLabel}`} isInline component="p">
                          <TruncatedText>{dashState.operatorError}</TruncatedText>
                        </Alert>
                      </StackItem>
                    )}
                    <StackItem>
                      <Form onSubmit={(e) => { e.preventDefault(); }}>
                        <FormGroup role="radiogroup" fieldId="dashboard-target" label="What to deploy" isStack>
                          <Radio id="target-pr" name="dashboard-target" label="A pull request" isChecked={chosen === "pr"} onChange={() => chooseTarget("pr")}
                            description="The images an opendatahub-io/odh-dashboard pull request published."
                            body={chosen === "pr" && (
                              <Stack>
                                <StackItem style={{ maxWidth: "20rem" }}>
                                  <TextInput id="dashboard-pr" aria-label="Pull request number" type="text" inputMode="numeric" value={prNumber} onChange={(_e, val) => setPrNumber(val.trim())} placeholder="Pull request number, e.g. 10085"
                                    validated={prError ? "error" : "default"} aria-describedby="dashboard-pr-help" />
                                </StackItem>
                                <StackItem>
                                  <HelperText id="dashboard-pr-help">
                                    <HelperTextItem variant={prError ? "error" : "default"}>
                                      {prError ?? (validPR ? (
                                        <a href={`https://github.com/opendatahub-io/odh-dashboard/pull/${parsedPR}`} target="_blank" rel="noopener noreferrer">
                                          PR #{parsedPR} on GitHub <ExternalLinkAltIcon />
                                        </a>
                                      ) : "The number of the pull request.")}
                                    </HelperTextItem>
                                  </HelperText>
                                </StackItem>
                              </Stack>
                            )} />
                          <Radio id="target-main" name="dashboard-target" label="The latest main build" isChecked={chosen === "main"} onChange={() => chooseTarget("main")}
                            isDisabled={!!mainReason} description={mainReason ?? "The newest build of the odh-dashboard main branch."} />
                        </FormGroup>
                        {flavors.length > 1 && (
                          <FormGroup role="radiogroup" fieldId="dashboard-flavor" label="Build" isStack>
                            <Radio id="flavor-rhoai" name="dashboard-flavor" label="RHOAI build (Konflux)" isChecked={chosenFlavor === "rhoai"} onChange={() => setFlavor("rhoai")}
                              description={<>RHOAI branding and docs links; tags <code>odh-pr-N</code> and <code>odh-stable</code>.</>} />
                            <Radio id="flavor-odh" name="dashboard-flavor" label="ODH build (OpenShift CI)" isChecked={chosenFlavor === "odh"} onChange={() => setFlavor("odh")}
                              description={<>Open Data Hub branding; tags <code>pr-N</code> and <code>main</code>. Fewer components have a PR build.</>} />
                          </FormGroup>
                        )}
                        {!legacy && (
                          <FormGroup role="radiogroup" fieldId="dashboard-operator-build" label="Operator build" isStack>
                            <Radio id="operator-installed" name="dashboard-operator-build" label="Installed operator" isChecked={operatorBuild === "installed"} onChange={() => setOperatorBuild("installed")}
                              description={<>{OperatorLabel} keeps the image the installed RHOAI release runs.</>} />
                            <Radio id="operator-build" name="dashboard-operator-build" label="Operator of the same build" isChecked={operatorBuild === "build"} onChange={() => setOperatorBuild("build")}
                              description={<>Runs <code>quay.io/opendatahub/odh-dashboard-operator</code> from the same PR or main build. It runs with the installed release&apos;s CRDs and RBAC; the tool never changes either, so a build that needs new fields or permissions fails.</>} />
                          </FormGroup>
                        )}
                        <ActionGroup>
                          <TooltipButton variant="primary" onClick={deploy} isLoading={running === chosen} disabledReason={deployReason}
                            aria-describedby={deployReason ? "dashboard-deploy-blocked" : undefined}>
                            {chosen === "pr" ? "Deploy PR" : "Deploy latest main"}
                          </TooltipButton>
                          {sessionActive && !override?.active && (
                            <TooltipButton variant="secondary" onClick={() => setConfirm("revert")} isLoading={running === "revert"} disabledReason={revertReason}>
                              Revert to default
                            </TooltipButton>
                          )}
                        </ActionGroup>
                        {/* Why Deploy is off, visible and not only on hover. */}
                        {(deployReason || (sessionActive && !override?.active && revertReason)) && (
                          <HelperText id="dashboard-deploy-blocked"><HelperTextItem>{deployReason ?? revertReason}</HelperTextItem></HelperText>
                        )}
                      </Form>
                    </StackItem>

                    {waitingFor && !dashState.rolloutStuck && (
                      <StackItem>
                        <Alert variant="info" isInline isPlain isLiveRegion component="p" customIcon={<Spinner size="md" aria-hidden="true" />}
                          title="Waiting for the dashboard pods to roll out">
                          This page checks every 5 seconds.
                        </Alert>
                      </StackItem>
                    )}

                    {(dashState.rolloutPending || dashState.rolloutStuck) && (dashState.schedulingFailureReason || dashState.canAssistRollout) && (
                      <StackItem>
                        <Alert variant="warning" title="A new dashboard pod cannot be scheduled" isInline component="p"
                          actionLinks={dashState.canAssistRollout ? (
                            // Available as soon as the server offers it: the rollout it
                            // rescues is the one this page is waiting for.
                            <TooltipButton variant="link" isInline onClick={() => setConfirm("assist")} isLoading={running === "assist"}
                              disabledReason={blocker ?? (running ? "Another Dashboard Dev action is running." : null)}>
                              Assist rollout
                            </TooltipButton>
                          ) : undefined}>
                          {dashState.schedulingFailureReason && <TruncatedText>{dashState.schedulingFailureReason}</TruncatedText>}
                        </Alert>
                      </StackItem>
                    )}

                    {legacy && (
                      <StackItem>
                        <HelperText>
                          <HelperTextItem>This cluster has no dashboard module operator (RHOAI 3.4 or earlier{dashState.noOperatorReason ? `: ${dashState.noOperatorReason}` : ""}): only <code>rhods-dashboard</code> is changed.</HelperTextItem>
                        </HelperText>
                      </StackItem>
                    )}
                  </Stack>
                </CardBody>
              </Card>
            </StackItem>

            {/* Without a session card (an older session), the newer builds show above the containers. */}
            {!override?.active && noticeAlerts.map((a) => <StackItem key={a.key ?? undefined}>{a}</StackItem>)}

            {(dashState.devImages?.length ?? 0) > 0 && (
              <StackItem><DashboardImages images={dashState.devImages!} defaultExpanded={sessionActive} buildDetails={buildDetails} /></StackItem>
            )}
          </Stack>
        </PageSection>
      )}

      {pendingDeploy && (
        <ConfirmActionModal
          isOpen
          title={pendingDeploy.kind === "pr" ? `Deploy PR #${pendingDeploy.pr}?` : "Deploy the latest main build?"}
          // What is deployed, what it means and the operator build's risk first, then every change.
          summary={
            <Stack hasGutter>
              {flavors.length > 1 && !legacy && <StackItem><Content component="p">Build: <strong>{flavorName(pendingDeploy.flavor)}</strong>.</Content></StackItem>}
              {!legacy && <StackItem><Content component="p">Operator: <strong>{pendingDeploy.operatorBuild === "build" ? "the operator of the same build" : "the installed operator"}</strong>.</Content></StackItem>}
              <StackItem><Content component="p">The dashboard restarts and may be unavailable briefly. RHOAI updates do not reach the dashboard until you revert.</Content></StackItem>
              {!legacy && pendingDeploy.operatorBuild === "build" && (
                <StackItem>
                  <Alert variant="warning" isInline component="p" title="That image runs with the installed operator's cluster permissions">
                    Its ServiceAccount and ClusterRole{pendingDeploy.kind === "pr" ? <>: the pull request&apos;s author decides what code runs with them on this cluster. Deploy it only from a pull request you trust.</> : "."}
                  </Alert>
                </StackItem>
              )}
            </Stack>
          }
          changesOpen
          changes={deployChanges(pendingDeploy)}
          confirmLabel={pendingDeploy.kind === "pr" ? `Deploy PR #${pendingDeploy.pr}` : "Deploy latest main"}
          titleIconVariant={!legacy && pendingDeploy.operatorBuild === "build" ? "warning" : undefined}
          isLoading={running === "pr" || running === "main"}
          onConfirm={() => void run(pendingDeploy.kind, pendingDeploy)}
          onCancel={() => { setConfirm(null); setStaged(null); }}
        />
      )}

      <ConfirmActionModal
        isOpen={confirm === "revert"}
        title="Revert the dashboard to the installed release?"
        summary={<Content component="p">The dashboard restarts and may be unavailable briefly. Reverting twice is safe. Objects a dev operator created are left in place.</Content>}
        changesOpen
        changes={legacy ? [
          <>Deployment <code>{nsLabel}/rhods-dashboard</code>: the operator takes it back and restores the release image.</>,
        ] : [
          ...(override?.operatorPaused ? [<>{operatorDeployment} is scaled back up from 0 replicas, left by an older Dashboard Dev (to its saved count, or 1).</>] : []),
          ...(platformModule ? [
            <>The opt-out is removed from {operatorTarget}, and PlatformModule <code>{platformModule}</code> is asked to reconcile once (annotation <code>rhoai-nightly-updater/reconcile-requested</code>, removed again afterwards), unless it has already taken {operatorLabel} back.</>,
            <>PlatformModule <code>{platformModule}</code> puts the release image and variables back on {operatorLabel} and owns it again; {operatorLabel} then puts the release images back on all {containers || "the"} dashboard containers.</>,
          ] : [
            <>The opt-out is removed from {operatorTarget}, and {override?.platform ? <>Platform <code>{override.platform}</code></> : "its Platform"} is asked to reconcile once (annotation <code>rhoai-nightly-updater/reconcile-requested</code>, removed again afterwards).</>,
            <>The Platform puts the release image and variables back on {operatorLabel} and owns it again, and it then puts the release images back on all {containers || "the"} dashboard containers.</>,
          ]),
          <>The saved session on {operatorLabel} is removed once that is observed{override?.startedBy ? `, ending ${sessionOwner}` : ""}.</>,
        ]}
        confirmLabel="Revert to default"
        isLoading={running === "revert"}
        onConfirm={() => void run("revert")}
        onCancel={() => setConfirm(null)}
      />

      <ConfirmActionModal
        isOpen={confirm === "assist"}
        title="Assist the dashboard rollout?"
        changes={[
          <>Deployment <code>{nsLabel}/rhods-dashboard</code>: <code>spec.strategy.rollingUpdate.maxUnavailable</code> is set to 1, so one old pod stops and frees room for the new one.</>,
        ]}
        confirmLabel="Assist rollout"
        isLoading={running === "assist"}
        onConfirm={() => void run("assist")}
        onCancel={() => setConfirm(null)}
      >
        <Content component="p">
          The dashboard may be unavailable briefly. The original value is saved in an annotation, and Diagnostics offers to restore it.
          The server re-checks first and changes nothing if the pod is no longer Unschedulable or an operator manages this field.
        </Content>
      </ConfirmActionModal>
    </>
  );
};
