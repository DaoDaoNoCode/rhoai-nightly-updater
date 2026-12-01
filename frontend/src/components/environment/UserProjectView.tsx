import React, { useCallback, useEffect, useState } from "react";
import {
  Alert,
  AlertActionLink,
  Button,
  Card,
  CardBody,
  CardHeader,
  CardTitle,
  ClipboardCopy,
  Content,
  ExpandableSection,
  Flex,
  FlexItem,
  Stack,
  StackItem,
  Title,
} from "@patternfly/react-core";
import { Table, Tbody, Td, Th, Thead, Tr } from "@patternfly/react-table";
import ExternalLinkAltIcon from "@patternfly/react-icons/dist/esm/icons/external-link-alt-icon";
import type { MLflowSampleId, MLflowSamplesStatus, ModelState, PlaygroundStatus, ProjectProblemCode, ProjectStatus, ProjectStorageStatus, ResourceState, WorkbenchStatus } from "../../types";
import { getMLflowSamples, getPlayground, getProjectStatus, getProjectStorage, getWorkbench, toApiError, type ApiError } from "../../services/api";
import { Checkbox, TextInput } from "@patternfly/react-core";
import { ConfirmActionModal } from "../ConfirmActionModal";
import { keptStorage, storageInUseText, workbenchIn, workbenchSettling, workbenchSetUpReason, workbenchStatusOf, workbenchUnreadable } from "./workbenchState";
import { CapabilityReasons, ProjectActionButton, ProjectCapabilitiesProvider, ProjectRunPanel, useProjectCapability, useProjectRun, WORKBENCH_DELETE_STORAGE, WORKBENCH_KEEP_STORAGE, type ProjectRunRequest } from "./projectActions";
import { FORBIDDEN_FOR_USER_BODY, FORBIDDEN_FOR_USER_TITLE, describeError, isNotForUser } from "../../errors";
import { EnvStatusLabel, envStatus } from "./resourceStatus";
import { IDLE, RETIRED_ADMIN_NOTE, RETIRED_NOTE, modelsWithoutPortText, offeredModels, playgroundClusterBlock, playgroundIn } from "./featureState";
import { playgroundSettling } from "./usePlaygroundStatus";
import { isTerminating, terminalReason } from "./resourceRow";
import { useResourcePolling } from "./useResourceStatus";
import { useLatestRequest } from "../../hooks/useLatestRequest";
import { PipelineSample } from "./PipelineSample";
import { SAMPLE_INFO, sampleLabel, sampleNote } from "./samples";
import { LinesSkeleton } from "./Loading";
import { DeployProjectModel, projectModelRefusal } from "./DeployProjectModel";
import { ProjectRecipeCard, type RecipeActivity, type StepBlock } from "./ProjectRecipeCard";
import { HEADING_FOCUS_STYLE, PART_HEADING } from "./partHeadings";

/** What a user does when the project's only chat models cannot be used by the playground. */
const ASK_FOR_GATEWAY_MODEL = "Ask a cluster-admin to expose a model through the inference gateway.";

/** What a cluster-admin does on this page for a user who is not one: set up or remove anything. */
export const ADMIN_SETS_UP = "A cluster-admin sets this up.";
// What a project's own admin can add themselves (a pipeline server, a model).
export const IN_PROJECT_HINT = "Add one in the RHOAI dashboard, or ask a cluster-admin to set one up here.";
// The same for a user who sets the pipeline server up here themselves: no cluster-admin to ask.
const DASHBOARD_HINT = "You can also add one in the RHOAI dashboard.";

/** A choice a delete's confirmation offers (a checkbox), and the request for each answer. */
interface ConfirmChoice {
  label: string;
  run: (checked: boolean) => ProjectRunRequest;
  /** What the checked choice adds to the changes. */
  changes: string[];
  /** Why the user may not make the choice (their role in the project), or null. */
  disabledReason?: string | null;
}

/** A choice a delete's confirmation offers by typing a name (data loss), and the request for each answer. */
interface TypedChoice {
  label: string;
  /** What must be typed for the choice to hold. */
  expect: string;
  run: (typed: boolean) => ProjectRunRequest;
  changes: string[];
}

/** A project action the user asked for and confirms first (deletes). */
interface PendingAction {
  title: string;
  changes: string[];
  confirm: string;
  run: ProjectRunRequest;
  choice?: ConfirmChoice;
  typed?: TypedChoice;
}

/** Starts a project action (after confirming a delete). */
type StartAction = (title: string, run: ProjectRunRequest, confirm?: { changes: string[]; label: string; choice?: ConfirmChoice; typed?: TypedChoice }) => void;

interface ProjectRead<T> {
  data: T | null;
  error: ApiError | null;
  loading: boolean;
  /** Read again now, and check quickly again if polling gave up. */
  reload: () => void;
  /** A part still settling after 10 minutes: polling went back to its slow pace. */
  gaveUp: boolean;
}

/**
 * One read for the chosen project, again when refreshKey changes, and polled
 * as the admin's Environment status is (useResourcePolling): quickly while
 * busy (a project action runs) or while settling says a part of the answer
 * is still changing on its own (setting up, starting, deleting), else a slow
 * idle re-read, so a part another user changed shows up too. Only the newest
 * read's answer is shown; an answer for a project no longer chosen is
 * dropped; the error keeps its errorCode (forbidden_for_user is "you cannot
 * see this", not a failure).
 */
function useProjectRead<T>(load: (project: string, signal?: AbortSignal) => Promise<T>, project: string, refreshKey: number, settling: (data: T) => boolean, busy: boolean): ProjectRead<T> {
  const [state, setState] = useState<{ project: string; data: T | null; error: ApiError | null }>({ project: "", data: null, error: null });
  const latest = useLatestRequest();
  const fetchNow = useCallback(async () => {
    const ticket = latest.start();
    try {
      const data = await load(project, ticket.signal);
      if (ticket.isLatest()) setState({ project, data, error: null });
    } catch (e) {
      if (ticket.isLatest()) setState((s) => ({ project, data: s.project === project ? s.data : null, error: toApiError(e) }));
    }
  }, [load, project, latest]);
  useEffect(() => { void fetchNow(); }, [fetchNow, refreshKey]);
  const mine = state.project === project;
  const polling = useResourcePolling(fetchNow, busy || (mine && state.data !== null && settling(state.data)));
  return {
    data: mine ? state.data : null,
    error: mine ? state.error : null,
    loading: !mine,
    reload: () => { polling.restart(); void fetchNow(); },
    gaveUp: polling.gaveUp,
  };
}

/** A part's read that failed: "you cannot see this" when it is not the user's to see, else the error with Try again. */
const ReadProblem: React.FC<{ what: string; error: ApiError; onRetry: () => void }> = ({ what, error, onRetry }) => {
  if (isNotForUser(error)) {
    const { title, body } = describeError(error);
    return <Alert variant="info" isInline isPlain component="div" title={title}><Content component="p">{body}</Content></Alert>;
  }
  return (
    <Alert variant="warning" isInline component="div" title={`Cannot read ${what}`}
      actionLinks={<AlertActionLink onClick={onRetry}>Try again</AlertActionLink>}>
      <Content component="p">{error.message}</Content>
    </Alert>
  );
};

/**
 * A part the backend answered but could not read (200 with a problem):
 * the user may not see it ("You cannot see this"), it is not installed on
 * the cluster, or the read failed (the message, with Try again).
 */
const PartProblem: React.FC<{ what: string; code?: ProjectProblemCode | string; message: string; onRetry: () => void }> = ({ what, code, message, onRetry }) => {
  if (code === "forbidden_for_user" || code === "forbidden") {
    return <Alert variant="info" isInline isPlain component="div" title={FORBIDDEN_FOR_USER_TITLE}><Content component="p">{FORBIDDEN_FOR_USER_BODY}</Content></Alert>;
  }
  if (code === "not_installed") return <Note>{message} {ADMIN_SETS_UP}</Note>;
  return (
    <Alert variant="warning" isInline component="div" title={`Cannot read ${what}`}
      actionLinks={<AlertActionLink onClick={onRetry}>Try again</AlertActionLink>}>
      <Content component="p">{message}</Content>
    </Alert>
  );
};

/** The project's pipeline server: the tool's first, else another one. */
function projectServer(status: ProjectStatus | null, project: string): ResourceState | undefined {
  const servers = (status?.pipelineServers ?? []).filter((ps) => !ps.namespace || ps.namespace === project);
  return servers.find((ps) => ps.managedByTool) ?? servers[0];
}

/** What the running project recipe does to a part: sets it up (or removes it) now, or later. */
interface PartRecipe {
  state: "running" | "waiting";
  cleanup: boolean;
}

/** The label a part shows while the running recipe works on it, so its disabled actions read as waiting for the recipe. */
const RecipeLabel: React.FC<{ recipe: PartRecipe }> = ({ recipe }) => recipe.state === "running"
  ? <EnvStatusLabel status="setting-up" text={recipe.cleanup ? "Being removed by the recipe" : "Being set up by the recipe"} />
  : <EnvStatusLabel status="not-set-up" text="Waiting for the recipe" />;

const Part: React.FC<{ title: string; id: string; recipe?: PartRecipe | null; children: React.ReactNode }> = ({ title, id, recipe, children }) => (
  <Card component="section" aria-labelledby={id}>
    <CardHeader actions={recipe ? { actions: <RecipeLabel recipe={recipe} />, hasNoOffset: true } : undefined}>
      <CardTitle><Title headingLevel="h2" size="lg" id={id} tabIndex={-1} style={HEADING_FOCUS_STYLE}>{title}</Title></CardTitle>
    </CardHeader>
    <CardBody>{children}</CardBody>
  </Card>
);

const Note: React.FC<{ children: React.ReactNode }> = ({ children }) => (
  <Content component="p" className="pf-v6-u-text-color-subtle">{children}</Content>
);

/** "Deploy a model" opens the choice of a model: it is offered while any model may be deployed. */

const loadStatus = (project: string, signal?: AbortSignal) => getProjectStatus(project, signal);
const loadStorage = (project: string, signal?: AbortSignal) => getProjectStorage(project, signal);
const loadPlayground = (project: string, signal?: AbortSignal) => getPlayground(project, signal);
const loadSamples = (project: string, signal?: AbortSignal) => getMLflowSamples(project, signal);

/** A pipeline server or model that is starting or being deleted (the admin's resourcesSettling). */
const statusSettling = (st: ProjectStatus) => [...(st.pipelineServers ?? []), ...(st.models ?? [])]
  .some((r) => isTerminating(r) || (r.deployed && !r.ready && !terminalReason(r)));
/** Storage that is starting or being deleted; one that needs a repair waits for the user. */
const storageSettling = (st: ProjectStorageStatus) => st.terminating || (st.deployed && !st.ready && !(st.missing?.length) && !st.networkPolicyProblem);
const neverSettling = () => false;

const PipelinesPart: React.FC<{ project: string; read: ProjectRead<ProjectStatus>; storage: ProjectStorageStatus | null; busy: boolean; start: StartAction; recipe?: PartRecipe | null }> = ({ project, read, storage, busy, start, recipe }) => {
  const server = projectServer(read.data, project);
  // Who sets up the project's S3 storage, which the pipeline server needs: the user (an admin of the project), or an admin of the project they ask.
  const storageSetup = useProjectCapability(project, "project-s3.setup");
  // Whether the user sets the pipeline server up here once the storage is ready (an admin or editor of the project).
  const pipelineSetup = useProjectCapability(project, "project-pipeline-server.setup");
  const noServer = storage?.terminating
    ? `No pipeline server in ${project}. The project's S3 storage is being deleted; once it is set up again and ready, its pipeline server can be set up here. ${pipelineSetup.allowed ? DASHBOARD_HINT : IN_PROJECT_HINT}`
    : storage?.deployed && !storage.managedByTool
      ? `No pipeline server in ${project}. Its S3 storage objects were not created by this tool, so no pipeline server is set up on them here. ${IN_PROJECT_HINT}`
    : storage?.deployed
    ? `No pipeline server in ${project}. Once the project's S3 storage is ready, its pipeline server can be set up here. ${pipelineSetup.allowed ? DASHBOARD_HINT : IN_PROJECT_HINT}`
    : storage && storageSetup.allowed
      ? `No pipeline server in ${project}. Set up the project's S3 storage first; then its pipeline server can be set up here. ${DASHBOARD_HINT}`
      : storage && storageSetup.code === "missing_permissions"
        ? `No pipeline server in ${project}. It can be set up here once the project's S3 storage is ready, which an admin of project ${project} sets up: ask one of them. ${IN_PROJECT_HINT}`
        : `No pipeline server in ${project}. Once the project's S3 storage is ready, its pipeline server can be set up here. ${IN_PROJECT_HINT}`;
  const ppRun = (action: "setup" | "teardown", confirmWorkbenches?: Record<string, string>): ProjectRunRequest =>
    ({ kind: "project-pipeline-server", req: { action, project, ...(confirmWorkbenches ? { confirmWorkbenches } : {}) } });
  let body: React.ReactNode;
  if (read.error && !read.data) body = <ReadProblem what="the pipeline server" error={read.error} onRetry={read.reload} />;
  else if (!read.data) body = <LinesSkeleton what="the pipeline server" lines={1} />;
  else if (read.data.pipelineServersProblem) body = <PartProblem what="the pipeline server" code={read.data.pipelineServersProblemCode} message={read.data.pipelineServersProblem} onRetry={read.reload} />;
  else if (!server || (!server.deployed && !server.terminating)) {
    body = storage?.readyForPipelineServer ? (
      <Stack hasGutter>
        <StackItem><Note>No pipeline server in {project}. Set up makes one on the project&apos;s own S3 storage, with the dashboard connection nightly-s3-connection.</Note></StackItem>
        <StackItem>
          <ProjectActionButton project={project} action="project-pipeline-server.setup" busy={busy} variant="primary"
            onClick={() => start(`Set up the pipeline server in ${project}`, ppRun("setup"))}>
            Set up pipeline server
          </ProjectActionButton>
        </StackItem>
        <CapabilityReasons project={project} actions={[{ action: "project-pipeline-server.setup" }]} />
      </Stack>
    ) : <Note>{noServer}</Note>;
  } else {
    const wbs = server.connectionWorkbenches ?? [];
    const deletable = server.managedByTool && server.projectStorage && !server.terminating;
    body = (
      <Stack hasGutter>
        <StackItem>
          <Flex gap={{ default: "gapMd" }} alignItems={{ default: "alignItemsCenter" }}>
            <FlexItem><strong>{server.name || "Pipeline server"}</strong></FlexItem>
            <FlexItem><EnvStatusLabel status={envStatus(server)} /></FlexItem>
            {server.ready && server.uiRoute && (
              <FlexItem>
                <Button variant="link" isInline component="a" href={server.uiRoute} target="_blank" rel="noopener noreferrer" icon={<ExternalLinkAltIcon />} iconPosition="end">
                  Open pipelines in {project}
                </Button>
              </FlexItem>
            )}
          </Flex>
        </StackItem>
        {server.projectStorage && <StackItem><Note>On the project&apos;s own S3 storage, with the dashboard connection {server.connection || "nightly-s3-connection"}.</Note></StackItem>}
        {!server.ready && server.message && <StackItem><Note>{server.message}</Note></StackItem>}
        {deletable && (
          <StackItem>
            <ProjectActionButton project={project} action="project-pipeline-server.teardown" busy={busy} variant="secondary" isDanger
              onClick={() => start(`Delete the pipeline server in ${project}`, ppRun("teardown", Object.fromEntries(wbs.map((w) => [w.name, w.uid]))), {
                changes: [
                  `Pipeline server ${server.name} in ${project}, with its database (pipeline runs and experiments)`,
                  `Its secret nightly-dspa-s3 and dashboard connection ${server.connection || "nightly-s3-connection"}`,
                  ...wbs.map((w) => `The connection comes off workbench ${w.name}${w.running ? ", which restarts" : ""}`),
                  "The project's S3 storage and its data stay",
                ], label: "Delete",
              })}>
              Delete pipeline server
            </ProjectActionButton>
          </StackItem>
        )}
        {deletable && <CapabilityReasons project={project} actions={[{ action: "project-pipeline-server.teardown" }]} />}
        {server.ready && (
          <StackItem>
            <ExpandableSection toggleTextCollapsed="How to run a sample pipeline, to check that runs work" toggleTextExpanded="Hide how to run a sample pipeline">
              <PipelineSample project={project} dspa={server.name} apiRoute={server.apiRoute} uiRoute={server.uiRoute} />
            </ExpandableSection>
          </StackItem>
        )}
      </Stack>
    );
  }
  return <Part title="Pipelines" id={PART_HEADING.pipelines} recipe={recipe}>{body}</Part>;
};

/** The ready state of the project's S3 storage, for its label. */
function storageLabel(st: ProjectStorageStatus): { status: "ready" | "deleting" | "setting-up" | "needs-attention"; text: string } {
  if (st.terminating) return { status: "deleting", text: "Deleting" };
  if (st.ready && !st.networkPolicyProblem && !(st.missing?.length)) return { status: "ready", text: "Ready" };
  if (st.ready || st.missing?.length || st.networkPolicyProblem) return { status: "needs-attention", text: "Needs attention" };
  return { status: "setting-up", text: "Starting" };
}

const StoragePart: React.FC<{ project: string; read: ProjectRead<ProjectStorageStatus>; busy: boolean; start: StartAction; recipe?: PartRecipe | null }> = ({ project, read, busy, start, recipe }) => {
  const st = read.data;
  // With a volume: its name and the UID the user reviewed (only that volume is deleted).
  const s3Run = (action: "setup" | "repair" | "delete", volume?: { name: string; uid: string }): ProjectRunRequest =>
    ({ kind: "project-s3", req: { action, project, ...(volume ? { deleteData: volume.name, deleteDataUid: volume.uid } : {}) } });
  let body: React.ReactNode;
  if (read.error && !st) body = <ReadProblem what="the S3 storage" error={read.error} onRetry={read.reload} />;
  else if (!st) body = <LinesSkeleton what="the S3 storage" lines={1} />;
  else if (st.problem) body = <PartProblem what="the S3 storage" code={st.problemCode} message={st.problem} onRetry={read.reload} />;
  else if (!st.deployed) {
    body = (
      <Stack hasGutter>
        <StackItem><Note>No S3 storage of this tool in {project}. Set up runs SeaweedFS here for the project&apos;s pipeline server, reachable only inside the cluster.</Note></StackItem>
        <StackItem>
          <ExpandableSection toggleTextCollapsed="Details" toggleTextExpanded="Hide details">
            <Note>A 20Gi volume, one key for the project (readable by its admins and editors), and a network policy that lets in only the S3 port from {project} and RHOAI. It has no route outside the cluster.</Note>
          </ExpandableSection>
        </StackItem>
        <StackItem>
          <ProjectActionButton project={project} action="project-s3.setup" busy={busy} variant="primary"
            onClick={() => start(`Set up the S3 storage in ${project}`, s3Run("setup"))}>
            Set up S3 storage
          </ProjectActionButton>
        </StackItem>
        <CapabilityReasons project={project} actions={[{ action: "project-s3.setup" }]} />
      </Stack>
    );
  } else {
    const label = storageLabel(st);
    const inUse = (st.usedBy ?? []).length > 0;
    // The volume as this status shows it: a delete of its data is bound to it (its UID).
    const volumeUid = st.objects.find((o) => o.kind === "PersistentVolumeClaim" && o.present && o.owned)?.uid;
    body = (
      <Stack hasGutter>
        <StackItem>
          <Flex gap={{ default: "gapMd" }} alignItems={{ default: "alignItemsCenter" }}>
            <FlexItem><strong>{st.name}</strong></FlexItem>
            <FlexItem><EnvStatusLabel status={label.status} text={label.text} /></FlexItem>
          </Flex>
        </StackItem>
        {!st.managedByTool && <StackItem><Note>Some of these objects were not created by this tool, so it does not change them.</Note></StackItem>}
        <StackItem><Note>Address in the cluster: <code>{st.endpoint}</code>, bucket <code>{st.bucket}</code>.</Note></StackItem>
        <StackItem>
          <ExpandableSection toggleTextCollapsed="Details" toggleTextExpanded="Hide details">
            <Note>This tool&apos;s network policy lets in only pods of {project} (such as its workbench and pipeline server) and of RHOAI&apos;s applications namespace (the pipelines operator checks the storage from there); it has no address outside the cluster.</Note>
          </ExpandableSection>
        </StackItem>
        {!st.ready && st.message && <StackItem><Note>{st.message}</Note></StackItem>}
        {st.networkPolicyProblem && <StackItem><Alert variant="warning" isInline isPlain component="div" title={st.networkPolicyUnverified ? "Network policy cannot be checked" : "Network policy changed"}><Content component="p">{st.networkPolicyProblem}</Content></Alert></StackItem>}
        {(st.missing?.length ?? 0) > 0 && <StackItem><Alert variant="warning" isInline isPlain component="div" title="Objects missing"><Content component="p">Missing: {st.missing?.join(", ")}. Repair makes them again.</Content></Alert></StackItem>}
        {st.managedByTool && !st.terminating && (
          <StackItem>
            <Flex gap={{ default: "gapSm" }}>
              <FlexItem>
                <ProjectActionButton project={project} action="project-s3.repair" busy={busy}
                  onClick={() => start(`Repair the S3 storage in ${project}`, s3Run("repair"))}>
                  Repair
                </ProjectActionButton>
              </FlexItem>
              <FlexItem>
                {inUse ? (
                  <ProjectActionButton project={project} action="project-s3.delete" busy={busy} variant="secondary" isDanger
                    blockedReason={`Delete pipeline server ${st.usedBy?.join(", ")} first: it uses this storage.`} onClick={() => undefined}>
                    Delete
                  </ProjectActionButton>
                ) : (
                  <ProjectActionButton project={project} action="project-s3.delete" busy={busy} variant="secondary" isDanger
                    onClick={() => start(`Delete the S3 storage in ${project}`, s3Run("delete"), {
                      changes: [`SeaweedFS ${st.name} in ${project}: its Deployment, Service, key Secret and network policy`],
                      label: "Delete",
                      ...(volumeUid ? { typed: { label: `The volume ${st.dataVolume} and its data are kept. To delete them too, type its name`, expect: st.dataVolume, run: (typed: boolean) => s3Run("delete", typed ? { name: st.dataVolume, uid: volumeUid } : undefined), changes: [`The volume ${st.dataVolume} and all data on it`] } } : {}),
                    })}>
                    Delete
                  </ProjectActionButton>
                )}
              </FlexItem>
            </Flex>
          </StackItem>
        )}
        {st.managedByTool && !st.terminating && (
          <CapabilityReasons project={project} actions={[{ action: "project-s3.repair" }, { action: "project-s3.delete" }]}
            merged={`Only an admin of project ${project} can repair or delete its S3 storage; ask one of them.`}
            notes={[inUse && `To delete the storage, delete pipeline server ${st.usedBy?.join(", ")} first: it uses this storage.`]} />
        )}
      </Stack>
    );
  }
  if (st?.pending) {
    // Repair (or Set up) records what the pending create made first.
    const deployed = st.deployed;
    body = (
      <Stack hasGutter>
        <StackItem>{body}</StackItem>
        <StackItem><Note>{st.pending}</Note></StackItem>
        <StackItem>
          <ProjectActionButton project={project} action={deployed ? "project-s3.repair" : "project-s3.setup"} busy={busy}
            onClick={() => start(`${deployed ? "Repair" : "Set up"} the S3 storage in ${project}`, s3Run(deployed ? "repair" : "setup"))}>
            {deployed ? "Repair to record it" : "Set up to record it"}
          </ProjectActionButton>
        </StackItem>
      </Stack>
    );
  }
  return <Part title="S3 storage" id={PART_HEADING.s3} recipe={recipe}>{body}</Part>;
};

/** A model's address: copyable, shortened in the middle, with where it can be reached. */
const ModelAddress: React.FC<{ name: string; url: string; inside?: boolean }> = ({ name, url, inside }) => (
  <Stack>
    <StackItem>
      <ClipboardCopy hoverTip="Copy" clickTip="Copied" variant="inline-compact" truncation={{ position: "middle" }} copyAriaLabel={`Copy the address of ${name}`}>{url}</ClipboardCopy>
    </StackItem>
    {inside && <StackItem><span className="pf-v6-u-text-color-subtle pf-v6-u-font-size-sm">Reachable only inside the cluster</span></StackItem>}
  </Stack>
);

const ModelsPart: React.FC<{ project: string; read: ProjectRead<ProjectStatus>; busy: boolean; start: StartAction; onDeploy: () => void; recipe?: PartRecipe | null }> = ({ project, read, busy, start, onDeploy, recipe }) => {
  const data = read.data;
  const models = data?.models ?? [];
  const inferenceServices = data?.inferenceServices ?? [];
  const retired = (m: ModelState) => (data?.modelCatalog ?? []).some((c) => c.name === m.name && c.retired);
  // A retired model is set up again here only in place, in the shape this page sets up (inside the cluster, token authentication off, not published); otherwise a cluster-admin's (Models tab).
  const retiredHere = (m: ModelState) => retired(m) && m.exposure === "internal" && !!m.tokenAuthOff && !m.maasPublished;
  // Deploy a model offers the catalog's models, not the retired ones (each row's Set up again answers for its own model).
  const offeredTarget = { any: true as const, among: offeredModels(data?.modelCatalog ?? []).map((c) => c.name) };
  const deployCap = useProjectCapability(project, "models.setup", offeredTarget);
  // A published model's Delete is refused (serving's project teardown): a cluster-admin unpublishes it first.
  const published = (m: ModelState) => (m.maasPublished ? `${m.name} in ${project} is published to Models as a Service. A cluster-admin unpublishes it first.` : null);
  // What the delete removes besides the model: the token objects this tool made (they are owned by it), named when it recorded them.
  const deleted = (m: ModelState) => (m.tokenSecret
    ? `Model ${m.name} in ${project}, with its token Secret ${m.tokenSecret} and ServiceAccount ${m.tokenServiceAccount ?? m.tokenSecret}`
    : m.tokenAuthOff ? `Model ${m.name} in ${project}` : `Model ${m.name} in ${project}, with any token objects it owns`);
  let body: React.ReactNode;
  if (read.error && !data) body = <ReadProblem what="the models" error={read.error} onRetry={read.reload} />;
  else if (!data) body = <LinesSkeleton what="the models" lines={2} />;
  else {
    const llm = data.modelsProblem
      ? <PartProblem what="the models" code={data.modelsProblemCode} message={data.modelsProblem} onRetry={read.reload} />
      : models.length > 0 ? (
        <Table aria-label={`Models in ${project}`} variant="compact">
          <Thead>
            <Tr>
              <Th width={30}>Model</Th>
              <Th width={20}>Status</Th>
              <Th width={40}>Address</Th>
              <Th screenReaderText="Actions" />
            </Tr>
          </Thead>
          <Tbody>
            {models.map((m) => (
              <Tr key={m.name ?? m.displayName}>
                <Td dataLabel="Model">{m.displayName || m.name}{retired(m) && <Content component="small"><br />{retiredHere(m) ? RETIRED_NOTE : RETIRED_ADMIN_NOTE}</Content>}</Td>
                <Td dataLabel="Status"><EnvStatusLabel status={envStatus(m)} /></Td>
                <Td dataLabel="Address">
                  {m.url ? <ModelAddress name={m.displayName || m.name || "the model"} url={m.url} />
                    : m.internalUrl ? <ModelAddress name={m.displayName || m.name || "the model"} url={m.internalUrl} inside />
                      : <span className="pf-v6-u-text-color-subtle">None</span>}
                </Td>
                <Td dataLabel="Actions" modifier="nowrap">
                  <Flex spaceItems={{ default: "spaceItemsMd" }} flexWrap={{ default: "nowrap" }} alignItems={{ default: "alignItemsCenter" }}>
                    {m.managedByTool && !m.terminating && m.name && retiredHere(m) && (
                      <ProjectActionButton project={project} action="models.setup" target={m.name} busy={busy} variant="link"
                        onClick={() => start(`Set up ${m.displayName || m.name} again in ${project}`, { kind: "models", req: { action: "setup", project, model: m.name!, exposure: "internal" } },
                          { changes: [`Model ${m.name} in ${project}: set up again in place, with the options of its retired catalog entry (it restarts)`], label: "Set up again" })}>
                        Set up again
                      </ProjectActionButton>
                    )}
                    {m.managedByTool && !m.terminating && m.name && retired(m) && !retiredHere(m) && (
                      <FlexItem><Content component="small">A cluster-admin sets it up again on the Models tab.</Content></FlexItem>
                    )}
                    {m.managedByTool && !m.terminating && m.name && (
                      <ProjectActionButton project={project} action="models.teardown" target={m.name} busy={busy} variant="link" isDanger blockedReason={published(m)}
                        onClick={() => start(`Delete ${m.displayName || m.name} in ${project}`, { kind: "models", req: { action: "teardown", project, model: m.name } },
                          { changes: [deleted(m)], label: "Delete" })}>
                        Delete
                      </ProjectActionButton>
                    )}
                  </Flex>
                </Td>
              </Tr>
            ))}
          </Tbody>
        </Table>
      ) : null;
    const isvc = data.inferenceServicesProblem
      ? <PartProblem what="the InferenceServices" code={data.inferenceServicesProblemCode} message={data.inferenceServicesProblem} onRetry={read.reload} />
      : inferenceServices.length > 0 ? (
        <Table aria-label={`InferenceServices in ${project}`} variant="compact">
          <Thead>
            <Tr>
              <Th width={30}>InferenceService</Th>
              <Th width={20}>Status</Th>
              <Th width={50}>Address</Th>
            </Tr>
          </Thead>
          <Tbody>
            {inferenceServices.map((s) => (
              <Tr key={s.name}>
                <Td dataLabel="InferenceService">{s.name}</Td>
                <Td dataLabel="Status">
                  <EnvStatusLabel status={s.terminating ? "deleting" : s.ready ? "ready" : "needs-attention"} text={s.terminating ? "Deleting" : s.ready ? "Ready" : "Not ready"} />
                  {!s.ready && s.message && <div className="pf-v6-u-text-color-subtle pf-v6-u-font-size-sm">{s.message}</div>}
                </Td>
                <Td dataLabel="Address">{s.url ? <ModelAddress name={s.name} url={s.url} /> : <span className="pf-v6-u-text-color-subtle">None</span>}</Td>
              </Tr>
            ))}
          </Tbody>
        </Table>
      ) : null;
    const deploy = (data.modelCatalog ?? []).length > 0 && !data.modelsProblem && (
      <ProjectActionButton project={project} action="models.setup" target={offeredTarget} busy={busy} variant="secondary" onClick={onDeploy}>
        Deploy a model
      </ProjectActionButton>
    );
    body = (
      <Stack hasGutter>
        {!llm && !isvc && <StackItem><Note>{deploy && deployCap.allowed
          ? `No models in ${project}. Deploy a small CPU model of this tool's catalog here, or add one in the RHOAI dashboard.`
          : `No models in ${project}. ${IN_PROJECT_HINT}`}</Note></StackItem>}
        {llm && <StackItem>{llm}</StackItem>}
        {isvc && <StackItem>{isvc}</StackItem>}
        {deploy && <StackItem>{deploy}</StackItem>}
        <CapabilityReasons project={project} actions={[...(deploy ? [{ action: "models.setup", target: offeredTarget }] : []),
          ...models.filter((m) => m.managedByTool && !m.terminating && m.name).map((m) => ({ action: "models.teardown", target: m.name }))]}
          notes={models.filter((m) => m.managedByTool && !m.terminating && m.name).map(published)} />
      </Stack>
    );
  }
  if (data?.modelsPending) {
    // Any model's Set up or Delete in the project records what the
    // pending create made first.
    body = (
      <Stack hasGutter>
        <StackItem>{body}</StackItem>
        <StackItem><Note>{data.modelsPending}</Note></StackItem>
        <StackItem>
          <ProjectActionButton project={project} action="models.setup" busy={busy} onClick={onDeploy}>
            Set up a model to record it
          </ProjectActionButton>
        </StackItem>
      </Stack>
    );
  }
  return <Part title="Models" id={PART_HEADING.models} recipe={recipe}>{body}</Part>;
};

/** text as a sentence: with its final full stop. */
const sentence = (text: string) => (/[.!?]$/.test(text) ? text : `${text}.`);

/**
 * A recipe step's block while the read that decides it has no answer: still
 * reading (the step waits, claiming nothing), or the read failed (its
 * error, with Try again, as the part below says it; still no claim).
 */
function unreadBlock<T>(read: ProjectRead<T>, checking: Omit<StepBlock, "checking">, what: string): StepBlock {
  if (read.error) return { short: `Cannot check ${what}: ${sentence(read.error.message)}`, checking: true, ...(isNotForUser(read.error) ? {} : { retry: read.reload }) };
  return { ...checking, checking: true };
}

/**
 * Why a recipe's Project S3 storage step cannot succeed now, from the
 * storage read, as its check (pkg/cluster/internal/recipe checkProjectS3)
 * stops: storage being deleted, objects this tool did not record, storage
 * still starting or needing a repair (repairable: the user may run Repair);
 * null when it can (or it is there: present). Not read is no claim.
 */
function recipeStorageBlocked(read: ProjectRead<ProjectStorageStatus>, project: string, repairable: boolean): StepBlock | null {
  const st = read.data;
  if (!st || st.project !== project) return unreadBlock(read, { short: "Checking the project's S3 storage." }, "the project's S3 storage");
  if (st.problem) return { short: `Cannot check the project's S3 storage: ${sentence(st.problem)}`, checking: true, ...(st.problemCode === "forbidden_for_user" || st.problemCode === "forbidden" ? {} : { retry: read.reload }) };
  if (st.terminating) return { short: `The S3 storage of ${project} is being deleted. The recipe can set it up once it is gone.` };
  if (!st.deployed || st.readyForPipelineServer) return null;
  if (!st.managedByTool) return { short: `Project ${project} has S3 storage objects this tool did not record; the recipe does not change them.` };
  if (storageSettling(st)) return { short: `The S3 storage of ${project} is still starting.` };
  return { short: repairable ? `The S3 storage of ${project} needs a repair: run Repair under S3 storage below.` : `The S3 storage of ${project} needs a repair, which an admin of ${project} runs.` };
}

/**
 * Why a recipe's pipeline server step cannot succeed now: the project has a
 * pipeline server this tool did not set up on the project's storage (one of
 * someone else's, or this tool's on the cluster's shared storage), or one
 * being deleted, which its setup refuses; null when it can.
 */
function recipePipelineBlocked(read: ProjectRead<ProjectStatus>, project: string): StepBlock | null {
  const st = read.data;
  if (!st || st.project !== project) return unreadBlock(read, { short: "Checking the pipeline server." }, "the pipeline server");
  if (st.pipelineServersProblem) return { short: `Cannot check the pipeline server: ${sentence(st.pipelineServersProblem)}`, checking: true, retry: read.reload };
  const server = projectServer(st, project);
  if (!server || (!server.deployed && !server.terminating)) return null;
  if (server.terminating) return { short: `The pipeline server in ${project} is being deleted. The recipe can set it up once it is gone.` };
  if (!server.managedByTool) return { short: `Project ${project} already has a pipeline server (${server.name}) that this tool did not set up; the recipe does not change it.` };
  if (!server.projectStorage) return { short: `The pipeline server in ${project} uses the cluster's shared S3 storage and stays on it; a cluster-admin manages it.` };
  return null;
}

/**
 * Why a recipe's workbench step cannot succeed now, from the workbench read:
 * its check stops at a workbench this tool did not create or one being
 * deleted (pkg/cluster/internal/recipe checkProjectWorkbench), and its
 * setup refuses what the Workbench part's Set up does (workbenchSetUpReason:
 * the component off, no plan, storage it cannot use); null when it can.
 */
function recipeWorkbenchBlocked(read: ProjectRead<WorkbenchStatus>, project: string): StepBlock | null {
  const wb = read.data;
  if (!wb || wb.project !== project) return unreadBlock(read, { short: "Checking the workbench." }, "the workbench");
  const item = workbenchIn(wb, project);
  if (item?.terminating) return { short: `Workbench ${item.name || "nightly-workbench"} in ${project} is being deleted. The recipe can set it up once it is gone.` };
  if (item?.deployed && !item.managedByTool) return { short: `Project ${project} has a workbench ${item.name || "nightly-workbench"} that this tool did not create; the recipe does not change it.` };
  if (item?.deployed) return null;
  // Not read: unknown, never a refusal.
  if (workbenchUnreadable(wb, project)) return { short: "The workbench in this project cannot be read now.", checking: true, retry: read.reload };
  const reason = workbenchSetUpReason(wb, project);
  return reason ? { short: reason } : null;
}

/**
 * Why a recipe's playground step cannot succeed now: a playground this tool
 * did not set up, or one being deleted (the setup refuses both), the
 * cluster's own block (playgroundClusterBlock: its component, Gen AI studio,
 * its operator), or none of the project's chat models can be used by the
 * playground (a model the recipe sets up is reached only inside the
 * cluster); null when it can. The Playground part's Set up has the same
 * rules (Models as a Service models are not offered to users), and pkg/api
 * playgroundUsable decides the same. Models or a playground that could not
 * be read are unknown: no claim.
 */
function recipePlaygroundBlocked(read: ProjectRead<PlaygroundStatus>, project: string): StepBlock | null {
  const heading = "Why the playground cannot be set up";
  const pg = read.data;
  if (!pg || pg.project !== project) return unreadBlock(read, { short: "Checking which models the playground can use.", why: { heading, body: "The page is still reading the project's models." } }, "which models the playground can use");
  const item = playgroundIn(pg, project);
  if (item?.terminating) return { short: `The playground in ${project} is being deleted. The recipe can set it up once it is gone.` };
  if (item?.deployed && !item.managedByTool) return { short: `Project ${project} already has a playground that this tool did not set up; the recipe does not change it.` };
  if (item?.deployed) return null;
  const cluster = playgroundClusterBlock(pg);
  if (cluster) return { short: cluster };
  const retry = (code?: string) => (code === "forbidden" || code === "forbidden_for_user" ? {} : { retry: read.reload });
  if (pg.apiProblem) return { short: `Cannot check the playground: ${sentence(pg.apiProblem)}`, checking: true, ...retry(pg.apiCode) };
  if (pg.modelsProblem) return { short: `Cannot check which models the playground can use: ${sentence(pg.modelsProblem)}`, checking: true, retry: read.reload };
  const usable = (pg.models ?? []).some((m) => m.source === "namespace" && m.ready && m.chat && !m.unusable);
  return usable ? null : {
    short: "Needs a chat model the playground can reach.",
    why: { heading, body: `None of the project's chat models can be used by the playground. ${ASK_FOR_GATEWAY_MODEL} A model this recipe sets up is reached only inside the cluster, so the playground cannot use it.` },
  };
}

/**
 * Why a recipe's MLflow sample data step (and its removal by Clean up)
 * cannot succeed now: MLflow is not available (not deployed, not ready, no
 * address), in the samples read's own words for a user (it says who sets
 * MLflow up when that is the reason), as the MLflow sample data part says
 * it; null when it is. The step's own check (pkg/cluster/internal/mlflow)
 * fails the same way. Not read, or a failed read, is no claim.
 */
function recipeSamplesBlocked(read: ProjectRead<MLflowSamplesStatus>, project: string): StepBlock | null {
  const samples = read.data;
  if (!samples || samples.project !== project) return unreadBlock(read, { short: "Checking whether MLflow is available." }, "whether MLflow is available");
  return samples.available ? null : { short: samples.reason || "MLflow is not available.", ...(samples.notDeployed ? { cleanupSkips: true } : {}) };
}

const PlaygroundPart: React.FC<{ project: string; read: ProjectRead<PlaygroundStatus>; busy: boolean; start: StartAction; recipe?: PartRecipe | null }> = ({ project, read, busy, start, recipe }) => {
  const item = read.data ? playgroundIn(read.data, project) : undefined;
  // The project's own ready models, chat and embedding, as the admin's Set up chooses them; those the playground cannot use are left out.
  const ready = (read.data?.models ?? []).filter((m) => m.source === "namespace" && m.ready);
  const models = ready.filter((m) => !m.unusable);
  const hasChat = models.some((m) => m.chat);
  const withoutPort = ready.filter((m) => m.chat && m.unusable);
  // What the cluster refuses the setup for (its operator, Gen AI studio), whatever the models.
  const cluster = read.data ? playgroundClusterBlock(read.data) : null;
  let body: React.ReactNode;
  if (read.error && !read.data) body = <ReadProblem what="the playground" error={read.error} onRetry={read.reload} />;
  else if (!read.data) body = <LinesSkeleton what="the playground" lines={1} />;
  else if (!item && read.data.apiProblem) body = <PartProblem what="the playground" code={read.data.apiCode} message={read.data.apiProblem} onRetry={read.reload} />;
  else if (!item && read.data.blocked) body = <Note>{read.data.blocked.reason}</Note>;
  else if ((!item || (!item.deployed && !item.terminating)) && read.data.modelsProblem) {
    // The models could not be read: what the playground could use is unknown, so nothing is claimed or offered.
    body = (
      <Stack hasGutter>
        <StackItem><Note>No playground in {project}.</Note></StackItem>
        <StackItem><PartProblem what="the models the playground can use" message={read.data.modelsProblem} onRetry={read.reload} /></StackItem>
      </Stack>
    );
  } else if (!item || (!item.deployed && !item.terminating)) {
    body = (
      <Stack hasGutter>
        <StackItem>
          <Note>{hasChat
            ? `No playground in ${project}. Set up asks the RHOAI dashboard for one with the project's ready models.${withoutPort.length > 0 ? ` Left out: ${modelsWithoutPortText(withoutPort)}` : ""}`
            : withoutPort.length > 0
              ? `No playground in ${project}.`
              : `No playground in ${project}. It needs a ready chat model in the project; add one in the RHOAI dashboard.`}</Note>
        </StackItem>
        {!hasChat && withoutPort.length > 0 && (
          <StackItem>
            <Alert variant="info" isInline isPlain component="div" title="Needs a model the playground can reach">
              <Content component="p">{ASK_FOR_GATEWAY_MODEL}</Content>
              <Content component="p" className="pf-v6-u-text-color-subtle">{modelsWithoutPortText(withoutPort)}</Content>
            </Alert>
          </StackItem>
        )}
        {(hasChat || withoutPort.length > 0) && (
          <StackItem>
            <ProjectActionButton project={project} action="playground.setup" busy={busy} variant="primary"
              blockedReason={cluster ?? (hasChat ? null : `None of the project's chat models can be used by the playground. ${ASK_FOR_GATEWAY_MODEL}`)}
              onClick={() => start(`Set up the playground in ${project}`, { kind: "playground", req: { action: "setup", project, models: models.map((m) => ({ name: m.name, source: m.source })) } })}>
              Set up playground
            </ProjectActionButton>
          </StackItem>
        )}
        {(hasChat || withoutPort.length > 0) && <CapabilityReasons project={project} actions={hasChat ? [{ action: "playground.setup" }] : []} notes={[cluster]} />}
      </Stack>
    );
  } else {
    body = (
      <Stack hasGutter>
        <StackItem>
          <Flex gap={{ default: "gapMd" }} alignItems={{ default: "alignItemsCenter" }}>
            <FlexItem><strong>Gen AI playground</strong></FlexItem>
            <FlexItem><EnvStatusLabel status={envStatus(item)} /></FlexItem>
          </Flex>
        </StackItem>
        {!item.ready && item.message && <StackItem><Note>{item.message}</Note></StackItem>}
        {item.ready && <StackItem><Note>Open the playground from {project} in the RHOAI dashboard&apos;s Gen AI studio.</Note></StackItem>}
        {item.managedByTool && !item.terminating && (
          <StackItem>
            <ProjectActionButton project={project} action="playground.teardown" busy={busy} variant="secondary" isDanger
              onClick={() => start(`Delete the playground in ${project}`, { kind: "playground", req: { action: "teardown", project } },
                { changes: [`The playground server, its configuration and its database in ${project}, through the RHOAI dashboard`], label: "Delete" })}>
              Delete
            </ProjectActionButton>
          </StackItem>
        )}
        {item.managedByTool && !item.terminating && <CapabilityReasons project={project} actions={[{ action: "playground.teardown" }]} />}
      </Stack>
    );
  }
  return <Part title="Playground" id={PART_HEADING.playground} recipe={recipe}>{body}</Part>;
};

const SamplesPart: React.FC<{ project: string; read: ProjectRead<MLflowSamplesStatus>; busy: boolean; start: StartAction; recipe?: PartRecipe | null }> = ({ project, read, busy, start, recipe }) => {
  const sampleRun = (action: "add" | "remove", id: MLflowSampleId): ProjectRunRequest => ({ kind: "mlflow-samples", req: { project, action, samples: [id] } });
  const data = read.data;
  let body: React.ReactNode;
  if (read.error && !data) body = <ReadProblem what="the MLflow sample data" error={read.error} onRetry={read.reload} />;
  else if (!data) body = <LinesSkeleton what="the MLflow sample data" lines={2} />;
  else if (!data.available) body = <Note>{data.reason || "MLflow is not available."}</Note>;
  else {
    body = (
      <Stack hasGutter>
        <StackItem><Note>Example data in the MLflow workspace of {project}. Add or remove it here when your role in the project allows it.</Note></StackItem>
        <StackItem>
          <Table aria-label={`MLflow sample data in ${project}`} variant="compact">
            <Thead>
              <Tr>
                <Th width={50}>Sample</Th>
                <Th width={25}>State</Th>
                <Th screenReaderText="Actions and link" />
              </Tr>
            </Thead>
            <Tbody>
              {data.samples.map((s) => {
                const label = sampleLabel(s, null);
                const note = sampleNote(s);
                return (
                  <Tr key={s.id}>
                    <Td dataLabel="Sample">
                      {SAMPLE_INFO[s.id]?.name ?? s.name}
                      {note && <Content component="small" className="pf-v6-u-display-block pf-v6-u-mt-xs">{note}</Content>}
                    </Td>
                    <Td dataLabel="State">{label ? <EnvStatusLabel status={label.status} text={label.text} /> : null}</Td>
                    <Td dataLabel="Link" modifier="nowrap">
                      <Flex gap={{ default: "gapMd" }} flexWrap={{ default: "nowrap" }}>
                      {s.actions.includes("add") && (
                        <ProjectActionButton project={project} action="mlflow-samples.add" target={s.id} busy={busy} variant="link"
                          onClick={() => start(`Add ${SAMPLE_INFO[s.id]?.name ?? s.name} in ${project}`, sampleRun("add", s.id))}>
                          Add
                        </ProjectActionButton>
                      )}
                      {s.actions.includes("remove") && (
                        <ProjectActionButton project={project} action="mlflow-samples.remove" busy={busy} variant="link" isDanger
                          onClick={() => start(`Remove ${SAMPLE_INFO[s.id]?.name ?? s.name} from ${project}`, sampleRun("remove", s.id),
                            { changes: [`${SAMPLE_INFO[s.id]?.name ?? s.name} in the MLflow workspace of ${project}`], label: "Remove" })}>
                          Remove
                        </ProjectActionButton>
                      )}
                      {s.link && (
                        <Button variant="link" isInline component="a" href={s.link} target="_blank" rel="noopener noreferrer" icon={<ExternalLinkAltIcon />} iconPosition="end">
                          Open in MLflow
                        </Button>
                      )}
                      </Flex>
                    </Td>
                  </Tr>
                );
              })}
            </Tbody>
          </Table>
        </StackItem>
        <CapabilityReasons project={project} actions={[
          ...(data.samples.some((s) => s.actions.includes("add")) ? [{ action: "mlflow-samples.add" }] : []),
          ...(data.samples.some((s) => s.actions.includes("remove")) ? [{ action: "mlflow-samples.remove" }] : []),
        ]} />
      </Stack>
    );
  }
  return <Part title="MLflow sample data" id={PART_HEADING.mlflow} recipe={recipe}>{body}</Part>;
};

const loadWorkbench = (project: string, signal?: AbortSignal) => getWorkbench(project, signal);

const WorkbenchPart: React.FC<{ project: string; read: ProjectRead<WorkbenchStatus>; busy: boolean; start: StartAction; recipe?: PartRecipe | null }> = ({ project, read, busy, start, recipe }) => {
  const data = read.data;
  const item = data?.items?.find((i) => !i.namespace || i.namespace === project);
  const kept = keptStorage(data, project);
  const exists = !!item?.deployed || !!item?.terminating;
  // Deleting the storage too needs more of the user's role than the Delete that keeps it.
  const deleteStorage = useProjectCapability(project, "workbench.teardown", WORKBENCH_DELETE_STORAGE);
  const wbRun = (action: "setup" | "start" | "stop" | "teardown" | "delete-storage", deleteStorage = false): ProjectRunRequest => ({ kind: "workbench", req: { action, project, ...(deleteStorage ? { deleteStorage } : {}) } });
  const storageName = item?.storage?.name ?? "nightly-workbench-storage";
  // Delete's choice to delete the storage too: only this tool's storage, and not while another workbench or pod mounts it (the teardown refuses both).
  const ownStorage = !!item?.storage?.managedByTool;
  const storageInUse = storageInUseText(item?.storage?.usedBy);
  let body: React.ReactNode;
  if (read.error && !data) body = <ReadProblem what="the workbench" error={read.error} onRetry={read.reload} />;
  else if (!data) body = <LinesSkeleton what="the workbench" lines={1} />;
  else if (data.blocked) body = <Note>{data.blocked.reason}</Note>;
  else if (data.unsupported) body = <Note>{data.unsupported}</Note>;
  else if (!item || !exists) {
    // What Set up refuses now (the storage it would use, the workbench not read), as the admin's tab decides it; the plan's own problem is the text below.
    const setUpBlocked = data.plan ? workbenchSetUpReason(data, project) : null;
    const keptInUse = kept ? storageInUseText(kept.usedBy) : null;
    const setupText = data.plan && !setUpBlocked
      ? `No workbench of this tool in ${project}. Set up creates nightly-workbench with ${data.plan.image} on hardware profile ${data.plan.hardwareProfile} and ${kept ? `the kept storage ${kept.name} with its files` : `${data.plan.storageSize} of storage`}.`
      : `No workbench of this tool in ${project}.${data.plan ? "" : ` ${data.planProblem ?? ""}`}`;
    body = (
      <Stack hasGutter>
        <StackItem><Note>{setupText}</Note></StackItem>
        {(data.plan || kept) && (
          <StackItem>
            <Flex gap={{ default: "gapSm" }}>
              {data.plan && (
                <FlexItem>
                  <ProjectActionButton project={project} action="workbench.setup" busy={busy} variant="primary" blockedReason={setUpBlocked}
                    onClick={() => start(`Set up the workbench in ${project}`, wbRun("setup"))}>
                    Set up workbench
                  </ProjectActionButton>
                </FlexItem>
              )}
              {kept && (
                <FlexItem>
                  <ProjectActionButton project={project} action="workbench.delete-storage" busy={busy} variant="secondary" isDanger blockedReason={keptInUse}
                    onClick={() => start(`Delete the kept storage in ${project}`, wbRun("delete-storage"),
                      { changes: [`Storage ${kept.name} in ${project} and the files on it`], label: "Delete storage" })}>
                    Delete storage
                  </ProjectActionButton>
                </FlexItem>
              )}
            </Flex>
          </StackItem>
        )}
        <CapabilityReasons project={project} actions={[...(data.plan ? [{ action: "workbench.setup" }] : []), ...(kept ? [{ action: "workbench.delete-storage" }] : [])]}
          notes={[setUpBlocked, keptInUse && setUpBlocked !== kept?.setupBlockedReason && keptInUse]} />
      </Stack>
    );
  } else {
    const ours = item.managedByTool;
    const shown = workbenchStatusOf(data, project, IDLE);
    body = (
      <Stack hasGutter>
        <StackItem>
          <Flex gap={{ default: "gapMd" }} alignItems={{ default: "alignItemsCenter" }}>
            <FlexItem><strong>{item.name}</strong></FlexItem>
            <FlexItem><EnvStatusLabel status={shown.status} text={shown.word} /></FlexItem>
            {item.url && item.state === "running" && (
              <FlexItem>
                <Button variant="link" isInline component="a" href={item.url} target="_blank" rel="noopener noreferrer" icon={<ExternalLinkAltIcon />} iconPosition="end">Open workbench</Button>
              </FlexItem>
            )}
          </Flex>
        </StackItem>
        {!ours && <StackItem><Note>This workbench was not created by this tool, so it is not changed here. Use it in the RHOAI dashboard.</Note></StackItem>}
        {ours && !item.terminating && (
          <StackItem>
            <Flex gap={{ default: "gapSm" }}>
              {item.state === "stopped" ? (
                <FlexItem><ProjectActionButton project={project} action="workbench.start" busy={busy} onClick={() => start(`Start the workbench in ${project}`, wbRun("start"))}>Start</ProjectActionButton></FlexItem>
              ) : (
                <FlexItem><ProjectActionButton project={project} action="workbench.stop" busy={busy} onClick={() => start(`Stop the workbench in ${project}`, wbRun("stop"))}>Stop</ProjectActionButton></FlexItem>
              )}
              <FlexItem>
                <ProjectActionButton project={project} action="workbench.teardown" target={WORKBENCH_KEEP_STORAGE} busy={busy} variant="secondary" isDanger
                  onClick={() => start(`Delete the workbench in ${project}`, wbRun("teardown"), {
                    changes: [ownStorage || !item.storage
                      ? `Workbench ${item.name} in ${project}; its storage ${storageName} is kept for the next Set up`
                      : `Workbench ${item.name} in ${project}; its storage ${storageName}, which this tool did not create, stays`], label: "Delete",
                    ...(ownStorage ? {
                      choice: {
                        label: `Also delete its storage ${storageName} and the files on it`, run: (checked: boolean) => wbRun("teardown", checked), changes: [`Storage ${storageName} and the files on it`],
                        disabledReason: storageInUse ?? (deleteStorage.allowed ? null : deleteStorage.reason),
                      },
                    } : {}),
                  })}>
                  Delete
                </ProjectActionButton>
              </FlexItem>
            </Flex>
          </StackItem>
        )}
        {ours && !item.terminating && <CapabilityReasons project={project} actions={[{ action: item.state === "stopped" ? "workbench.start" : "workbench.stop" }, { action: "workbench.teardown", target: WORKBENCH_KEEP_STORAGE }]} />}
      </Stack>
    );
  }
  if (data?.pending) {
    // Set up records what the pending create made first.
    body = (
      <Stack hasGutter>
        <StackItem>{body}</StackItem>
        <StackItem><Note>{data.pending}</Note></StackItem>
        <StackItem>
          <ProjectActionButton project={project} action="workbench.setup" busy={busy}
            onClick={() => start(`Set up the workbench in ${project}`, wbRun("setup"))}>
            Set up to record it
          </ProjectActionButton>
        </StackItem>
      </Stack>
    );
  }
  return <Part title="Workbench" id={PART_HEADING.workbench} recipe={recipe}>{body}</Part>;
};

/**
 * What runs in one of the user's projects, read with their own token
 * (docs/research/per-user-views.md): the pipeline server and the sample
 * pipeline, the models, the workbench, the playground and the MLflow
 * sample data. The workbench, the playground, the samples and the models of
 * this tool's catalog (B6: inside the cluster, or through the inference
 * gateway when it admits the project) can be set up and removed here when
 * the user's role in the project allows it, as can the project's own S3
 * storage (its admins: B5) and a pipeline server on it (the non-admin
 * design, B3: GET /api/resources/projects/capabilities); a control they may
 * not use is disabled with the reason. A pipeline server on the cluster's
 * shared storage stays a cluster-admin's. actionRunning: a project action
 * this view did not start runs in the project (another tab, another
 * member): the parts are read as often as during the view's own, so they
 * show what it changes.
 */
export const UserProjectView: React.FC<{ project: string; refreshKey: number; actionRunning?: boolean }> = ({ project, refreshKey, actionRunning = false }) => {
  const [ran, setRan] = useState(0);
  // Such an action ended: everything is read again, as after the view's own.
  const [wasRunning, setWasRunning] = useState(actionRunning);
  if (wasRunning !== actionRunning) {
    setWasRunning(actionRunning);
    if (!actionRunning) setRan((n) => n + 1);
  }
  const key = refreshKey + ran;
  return (
    <ProjectCapabilitiesProvider project={project} refreshKey={key}>
      <UserProjectParts project={project} refreshKey={key} actionRunning={actionRunning} onRunEnd={() => setRan((n) => n + 1)} />
    </ProjectCapabilitiesProvider>
  );
};

const UserProjectParts: React.FC<{ project: string; refreshKey: number; actionRunning: boolean; onRunEnd: () => void }> = ({ project, refreshKey, actionRunning, onRunEnd }) => {
  const { run, start: startRun, running } = useProjectRun(onRunEnd);
  // A project recipe holds the project's lock: the parts' own actions wait,
  // and the parts it sets up say so.
  const [activity, setActivity] = useState<RecipeActivity | null>(null);
  const recipeRunning = !!activity;
  const busy = running || recipeRunning;
  const recipeOn = (id: string): PartRecipe | null => (activity?.steps[id] ? { state: activity.steps[id], cleanup: activity.cleanup } : null);
  const reading = running || actionRunning;
  const status = useProjectRead(loadStatus, project, refreshKey, statusSettling, reading);
  const playground = useProjectRead(loadPlayground, project, refreshKey, playgroundSettling, reading);
  const samples = useProjectRead(loadSamples, project, refreshKey, neverSettling, reading);
  const workbench = useProjectRead(loadWorkbench, project, refreshKey, workbenchSettling, reading);
  const storage = useProjectRead(loadStorage, project, refreshKey, storageSettling, reading);
  const reads = [status, playground, samples, workbench, storage];
  // Whether the user runs the storage's Repair themselves (an admin of the project), for the recipe's storage step.
  const storageRepair = useProjectCapability(project, "project-s3.repair");
  const server = projectServer(status.data, project);
  const [pending, setPending] = useState<PendingAction | null>(null);
  const [choiceChecked, setChoiceChecked] = useState(false);
  // A choice the user may not make stays unchecked.
  const choiceOn = choiceChecked && !pending?.choice?.disabledReason;
  const [typedValue, setTypedValue] = useState("");
  const [deploying, setDeploying] = useState(false);
  const start: StartAction = (title, r, confirm) => {
    if (confirm) {
      setChoiceChecked(false);
      setTypedValue("");
      setPending({ title, changes: confirm.changes, confirm: confirm.label, run: r, choice: confirm.choice, typed: confirm.typed });
    } else startRun(title, r);
  };
  const workbenchItem = workbench.data?.items?.find((i) => !i.namespace || i.namespace === project);
  const playgroundItem = playground.data ? playgroundIn(playground.data, project) : undefined;
  // The parts the project has already, from the page's own reads (unknown: not there).
  const present: Record<string, boolean> = {
    // Ready and this tool's, as the pipeline server's Set up needs it; storage that is not (yet) is left to the recipe's own check.
    "project-s3": !!storage.data?.readyForPipelineServer,
    "project-pipeline-server": !!server?.deployed && !!server.managedByTool && !!server.projectStorage && !server.terminating,
    workbench: !!workbenchItem?.deployed && !!workbenchItem.managedByTool && !workbenchItem.terminating,
    playground: !!playgroundItem?.deployed && !!playgroundItem.managedByTool && !playgroundItem.terminating,
    "mlflow-samples": !!samples.data?.available && samples.data.samples.length > 0 && samples.data.samples.every((s) => !s.actions.includes("add")),
  };
  // The catalog models the recipe's model step would refuse to set up (in the project in another shape), with why.
  const modelBlocked = Object.fromEntries((status.data?.models ?? []).flatMap((m) => {
    const why = m.name ? projectModelRefusal(m, project) : null;
    return why ? [[m.name as string, why]] : [];
  }));
  const plan = workbench.data?.plan;
  const details: Record<string, string> = {
    "project-s3": `S3 storage (SeaweedFS) in ${project}, reachable only inside the cluster`,
    "project-pipeline-server": `Pipeline server on the project's S3 storage, with the dashboard connection nightly-s3-connection`,
    ...(plan ? { workbench: `Workbench nightly-workbench: ${plan.image} on hardware profile ${plan.hardwareProfile}, ${plan.storageSize} of storage` } : {}),
    playground: `Gen AI playground with the project's ready chat models`,
    "mlflow-samples": `MLflow sample data in the project's MLflow workspace`,
  };
  // What Clean up of each part keeps and deletes besides it, as the part's own Delete does.
  const runHistory = server?.dataPVCs ?? [];
  const cleanupNotes = {
    kept: {
      "project-s3": `The S3 storage's volume ${storage.data?.dataVolume || "nightly-s3-data"} and its files stay.`,
      workbench: `The workbench's storage ${workbenchItem?.storage?.name ?? "nightly-workbench-storage"} and its files stay.`,
    } as Record<string, string>,
    deleted: {
      ...(runHistory.length > 0 ? { "project-pipeline-server": `The pipeline server's run history (database volume ${runHistory.join(", ")}) is deleted with it.` } : {}),
      playground: "The playground's configuration and database are deleted with it.",
    } as Record<string, string>,
  };
  return (
    <Stack hasGutter>
      {run && <StackItem><Card><CardBody><ProjectRunPanel run={run} idPrefix="user-env-run" /></CardBody></Card></StackItem>}
      <StackItem>
        <ProjectRecipeCard key={project} project={project} refreshKey={refreshKey} catalog={status.data?.modelCatalog ?? []} busy={running}
          blocked={{ "project-s3": recipeStorageBlocked(storage, project, storageRepair.allowed), "project-pipeline-server": recipePipelineBlocked(status, project), workbench: recipeWorkbenchBlocked(workbench, project), playground: recipePlaygroundBlocked(playground, project), "mlflow-samples": recipeSamplesBlocked(samples, project) }} present={present}
          deployedModels={(status.data?.models ?? []).map((m) => m.name ?? "")} modelBlocked={modelBlocked} details={details}
          connectionWorkbenches={server?.connectionWorkbenches ?? []} cleanupNotes={cleanupNotes}
          onActivity={setActivity} onRunEnd={onRunEnd} />
      </StackItem>
      {reads.some((r) => r.gaveUp) && (
        <StackItem>
          <Alert variant="info" title="Stopped checking automatically after 10 minutes" isInline component="p"
            actionLinks={<AlertActionLink onClick={() => reads.forEach((r) => r.reload())}>Check again</AlertActionLink>} />
        </StackItem>
      )}
      <StackItem><StoragePart project={project} read={storage} busy={busy} start={start} recipe={recipeOn("project-s3")} /></StackItem>
      <StackItem><PipelinesPart project={project} read={status} storage={storage.data} busy={busy} start={start} recipe={recipeOn("project-pipeline-server")} /></StackItem>
      <StackItem><ModelsPart project={project} read={status} busy={busy} start={start} onDeploy={() => setDeploying(true)} recipe={recipeOn("model")} /></StackItem>
      <StackItem><WorkbenchPart project={project} read={workbench} busy={busy} start={start} recipe={recipeOn("workbench")} /></StackItem>
      <StackItem><PlaygroundPart project={project} read={playground} busy={busy} start={start} recipe={recipeOn("playground")} /></StackItem>
      <StackItem><SamplesPart project={project} read={samples} busy={busy} start={start} recipe={recipeOn("mlflow-samples")} /></StackItem>
      {deploying && (
        <DeployProjectModel project={project} catalog={offeredModels(status.data?.modelCatalog ?? [])} models={status.data?.models ?? []} onClose={() => setDeploying(false)}
          onDeploy={(choice) => { setDeploying(false); startRun(choice.title, { kind: "models", req: choice.req }); }} />
      )}
      {pending && (
        <ConfirmActionModal isOpen title={`${pending.title}?`} confirmLabel={pending.confirm} confirmVariant="danger" changesIntro={`This changes project ${project}:`}
          changes={pending.choice && choiceOn ? [...pending.changes, ...pending.choice.changes]
            : pending.typed && typedValue === pending.typed.expect ? [...pending.changes, ...pending.typed.changes] : pending.changes}
          choice={pending.choice ? (
            <Checkbox id="user-env-confirm-choice" label={pending.choice.label} isChecked={choiceOn} isDisabled={!!pending.choice.disabledReason}
              description={pending.choice.disabledReason ?? undefined} onChange={(_e, checked) => setChoiceChecked(checked)} />
          ) : pending.typed && (
            <Stack>
              <StackItem><label htmlFor="user-env-confirm-typed">{pending.typed.label}</label></StackItem>
              <StackItem><TextInput id="user-env-confirm-typed" value={typedValue} onChange={(_e, v) => setTypedValue(v)} aria-label={pending.typed.label} /></StackItem>
            </Stack>
          )}
          onConfirm={() => {
            const p = pending;
            setPending(null);
            startRun(p.title, p.choice ? p.choice.run(choiceOn) : p.typed ? p.typed.run(typedValue === p.typed.expect) : p.run);
          }}
          onCancel={() => setPending(null)} />
      )}
    </Stack>
  );
};
