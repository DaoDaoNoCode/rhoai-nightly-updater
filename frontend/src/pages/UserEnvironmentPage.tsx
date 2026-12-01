import React, { useCallback, useEffect, useState } from "react";
import {
  Alert,
  Content,
  EmptyState,
  EmptyStateBody,
  EmptyStateVariant,
  Form,
  FormGroup,
  PageSection,
  Stack,
  StackItem,
} from "@patternfly/react-core";
import CubesIcon from "@patternfly/react-icons/dist/esm/icons/cubes-icon";
import { useLocation, useNavigate, useSearchParams } from "react-router-dom";
import { getDSProjects, toApiError, type ApiError } from "../services/api";
import { PageHeader } from "../components/PageHeader";
import { LoadErrorAlert } from "../components/LoadErrorAlert";
import { PageErrorState, PageLoading } from "../components/PageStates";
import { ProjectSelect } from "../components/environment/ProjectSelect";
import { UserProjectView } from "../components/environment/UserProjectView";
import { landingTarget, useLandOnHeading } from "../components/environment/partHeadings";
import { useOperation } from "../state/AppState";

/**
 * Environment for a user who is not a cluster-admin: their own data
 * science projects (the projects API with their token) and, per project,
 * what runs there. The workbench, the playground and the MLflow sample
 * data can be set up and removed there when the user's role in the project
 * allows it (UserProjectView, the non-admin design B3); the shared parts
 * (S3 storage, the inference gateway, MaaS, prerequisites), pipeline
 * servers and models are a cluster-admin's.
 */
export const UserEnvironmentPage: React.FC = () => {
  const [searchParams, setSearchParams] = useSearchParams();
  const { hash, key: locationKey, state } = useLocation();
  const navigate = useNavigate();
  // The address the page completes with its project (below) continues the navigation it came by: one landing.
  const navigationKey = (state as { landingKey?: string } | null)?.landingKey ?? locationKey;
  // View progress of a project action names the part it acts on (#heading): land there as soon as its card shows.
  useLandOnHeading(landingTarget(hash, navigationKey));
  const [projects, setProjects] = useState<string[] | null>(null);
  const [error, setError] = useState<ApiError | null>(null);
  const [loading, setLoading] = useState(true);
  const [lastRefreshed, setLastRefreshed] = useState<Date | null>(null);
  const [refreshKey, setRefreshKey] = useState(0);
  const { server } = useOperation();

  useEffect(() => {
    document.title = "Environment — RHOAI Nightly Updater";
  }, []);

  useEffect(() => {
    let live = true;
    setLoading(true);
    getDSProjects().then(
      (res) => {
        if (!live) return;
        setProjects([...(res.projects ?? [])].sort());
        setError(null);
        setLastRefreshed(new Date());
      },
      (e: unknown) => { if (live) setError(toApiError(e, "Could not load your projects")); },
    ).finally(() => { if (live) setLoading(false); });
    return () => { live = false; };
  }, [refreshKey]);
  const refresh = useCallback(() => setRefreshKey((n) => n + 1), []);

  const urlProject = searchParams.get("project");
  const missing = !!projects && !!urlProject && !projects.includes(urlProject) ? urlProject : null;
  const project = projects?.length ? (urlProject && projects.includes(urlProject) ? urlProject : projects[0]) : null;
  // The project shown when the address names none is written into it (replacing the entry, so Back
  // is unchanged), keeping its #heading: the address always says which project shows, as the banners' View progress reads it.
  // A project that is not theirs stays in the address: its notice names it.
  useEffect(() => {
    if (!project || urlProject) return;
    const next = new URLSearchParams(searchParams);
    next.set("project", project);
    navigate({ search: `?${next}`, hash }, { replace: true, state: { landingKey: navigationKey } });
  }, [project, urlProject, searchParams, hash, navigationKey, navigate]);
  // A project action runs there that this page did not start (the banners' View progress opens it).
  const actionRunning = !!project && (server.projectActions ?? []).some((a) => a.project === project);
  const choose = (p: string) => setSearchParams((params) => {
    const next = new URLSearchParams(params);
    next.set("project", p);
    return next;
  });

  let content: React.ReactNode;
  if (!projects && error) {
    content = <PageErrorState error={error} title="Can't load your projects" onRetry={refresh} diagnostics={false} />;
  } else if (!projects) {
    content = <PageLoading title="Loading your projects" />;
  } else if (!project) {
    content = (
      <PageSection isFilled>
        <EmptyState headingLevel="h2" titleText="You have no data science projects" icon={CubesIcon} variant={EmptyStateVariant.lg}>
          <EmptyStateBody>Create one in the RHOAI dashboard, or ask a project admin to add you to theirs. Your projects show here.</EmptyStateBody>
        </EmptyState>
      </PageSection>
    );
  } else {
    content = (
      <PageSection isFilled>
        <Stack hasGutter>
          <StackItem>
            <Form onSubmit={(e) => e.preventDefault()}>
              <FormGroup label="Project" fieldId="user-env-project">
                <ProjectSelect id="user-env-project" projects={projects.map((name) => ({ name }))} selected={project} onSelect={choose} />
              </FormGroup>
            </Form>
          </StackItem>
          {missing && (
            <StackItem>
              <Alert variant="warning" isInline component="p" title={`${missing} is not one of your projects`}>
                It does not exist, or you have no access to it. Showing {project}.
              </Alert>
            </StackItem>
          )}
          <StackItem>
            <Alert variant="info" isInline isExpandable toggleAriaLabel="Show what a cluster-admin sets up" component="div" title="A cluster-admin sets up the shared parts">
              <Content component="p">
                S3 storage, the inference gateway, Models as a Service and the operators these features need, and the
                project's pipeline server on the cluster's shared storage. You can set up and remove the workbench, the
                playground, the MLflow sample data and the models of this tool's catalog here when your role in the
                project allows it, and a pipeline server on the project's own S3 storage, which the project's admins set up.
              </Content>
            </Alert>
          </StackItem>
          <StackItem>
            <UserProjectView project={project} refreshKey={refreshKey} actionRunning={actionRunning} />
          </StackItem>
        </Stack>
      </PageSection>
    );
  }

  return (
    <>
      <PageHeader
        title="Environment"
        description="What runs in your data science projects, and the parts you may set up there."
        lastRefreshed={lastRefreshed}
        loading={loading}
        onRefresh={refresh}
      />
      {projects && error && <LoadErrorAlert error={error} genericTitle="Could not refresh your projects" onRetry={refresh} stale />}
      {content}
    </>
  );
};
