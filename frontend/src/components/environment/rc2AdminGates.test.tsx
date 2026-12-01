import { afterEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { QuickResourceCreator } from "../QuickResourceCreator";
import { stubApi } from "../../test/apiStub";
import type { LegacyStorageState, MaaSStatus, ResourceState, ResourcesStatus } from "../../types";

// rc.2: actions the server refuses in the state the page shows are not offered; the reason is the server's.

const none: ResourceState = { deployed: false, ready: false, managedByTool: false, message: "Not deployed" };
const dspa: ResourceState = { deployed: true, ready: true, managedByTool: true, namespace: "dev", name: "dspa", message: "Running", uiRoute: "https://dash/dev" };
const legacy: LegacyStorageState = { namespace: "minio", server: "SeaweedFS", ready: true, endpoint: "minio-service.minio.svc:9000", objects: ["Deployment seaweedfs"], stage: "migrate", namespaceDeletable: false, usedBy: ["dev/dspa"] };
const statusOf = (over: Partial<ResourcesStatus>): ResourcesStatus => ({ minio: none, mlflow: none, pipelineServers: [], ...over });

function renderAt(path: string) {
  return render(<MemoryRouter initialEntries={[path]}><QuickResourceCreator mutateBlocker={null} readBlocker={null} /></MemoryRouter>);
}

afterEach(() => {
  vi.unstubAllGlobals();
});

/** The disabled reason a TooltipButton shows on hover. */
async function reasonOf(button: HTMLElement): Promise<string> {
  expect(button).toHaveAttribute("aria-disabled", "true");
  fireEvent.mouseEnter(button);
  const tip = await screen.findByRole("tooltip");
  const text = tip.textContent ?? "";
  fireEvent.mouseLeave(button);
  return text;
}

describe("A1/B6: Migrate storage while the old storage's server does not run", () => {
  const notRunning = "SeaweedFS in namespace minio is not running, so its objects cannot be copied. Start it again (Deployment seaweedfs), then use Migrate storage.";

  it("disables Migrate storage with the server's reason, and the banner does not say the servers keep working", async () => {
    stubApi({ "/api/resources/status": statusOf({ minio: { ...none, namespace: "seaweedfs", migrationPending: true }, legacyStorage: { ...legacy, ready: false, migrateBlockedReason: notRunning }, pipelineServers: [dspa] }), "/api/resources/projects": { projects: ["dev"] } });
    renderAt("/test-resources?tab=storage");
    const migrate = await screen.findByRole("button", { name: "Migrate storage" });
    expect(await reasonOf(migrate)).toBe(notRunning);
    const banner = screen.getByText("Your pipeline data is in storage from an earlier version").closest(".pf-v6-c-alert") as HTMLElement;
    expect(banner).not.toHaveTextContent("keep working on the old storage");
    expect(banner).toHaveTextContent("Pipeline servers still on the old storage cannot reach their artifacts while SeaweedFS there is not running.");
    expect(banner).toHaveTextContent(`Migrate storage is not available now: ${notRunning}`);
  });

  it("no server left: says so", async () => {
    const gone = "No server runs in namespace minio any more, so its objects cannot be copied.";
    stubApi({ "/api/resources/status": statusOf({ minio: { ...none, namespace: "seaweedfs", migrationPending: true }, legacyStorage: { ...legacy, server: undefined, ready: false, migrateBlockedReason: gone }, pipelineServers: [dspa] }), "/api/resources/projects": { projects: ["dev"] } });
    renderAt("/test-resources?tab=storage");
    const migrate = await screen.findByRole("button", { name: "Migrate storage" });
    expect(await reasonOf(migrate)).toBe(gone);
    const banner = screen.getByText("Your pipeline data is in storage from an earlier version").closest(".pf-v6-c-alert") as HTMLElement;
    expect(banner).toHaveTextContent("no server runs there any more");
  });

  it("a running old server: Migrate storage stays offered, and the servers keep working", async () => {
    stubApi({ "/api/resources/status": statusOf({ minio: { ...none, namespace: "seaweedfs", migrationPending: true }, legacyStorage: legacy, pipelineServers: [dspa] }), "/api/resources/projects": { projects: ["dev"] } });
    renderAt("/test-resources?tab=storage");
    const migrate = await screen.findByRole("button", { name: "Migrate storage" });
    expect(migrate).not.toHaveAttribute("aria-disabled", "true");
    const banner = screen.getByText("Your pipeline data is in storage from an earlier version").closest(".pf-v6-c-alert") as HTMLElement;
    expect(within(banner).getByText(/keep working on the old storage meanwhile/)).toBeInTheDocument();
  });
});

describe("A2: Recreate with the standard name needs the S3 storage that Set up needs", () => {
  const old: ResourceState = { ...dspa, name: "nightly-dspa", nonStandardName: true };
  const readyMinio: ResourceState = { deployed: true, ready: true, managedByTool: true, namespace: "seaweedfs", message: "Running" };
  const recreateIn = async () => {
    const alert = (await screen.findByText(/Workbench pipelines don.t work with this pipeline server/)).closest(".pf-v6-c-alert") as HTMLElement;
    return { alert, link: within(alert).getByRole("button", { name: "Recreate with the standard name" }) };
  };

  it("while the data of an earlier version waits for Migrate storage", async () => {
    stubApi({ "/api/resources/status": statusOf({ minio: { ...none, namespace: "seaweedfs", migrationPending: true }, legacyStorage: { ...legacy, usedBy: ["dev/nightly-dspa"] }, pipelineServers: [old] }), "/api/resources/projects": { projects: ["dev"] } });
    renderAt("/test-resources?tab=pipelines&project=dev");
    const { alert, link } = await recreateIn();
    expect(link).toBeDisabled();
    expect(alert).toHaveTextContent("Not available now: Available once Migrate storage has moved the data of an earlier version to the new storage.");
  });

  it("while the S3 storage is not secured", async () => {
    stubApi({ "/api/resources/status": statusOf({ minio: readyMinio, s3Keys: { secured: false, iamOn: false, needsSecuring: true }, pipelineServers: [old] }), "/api/resources/projects": { projects: ["dev"] } });
    renderAt("/test-resources?tab=pipelines&project=dev");
    const { alert, link } = await recreateIn();
    expect(link).toBeDisabled();
    expect(alert).toHaveTextContent("Not available now: Secure the S3 storage first (S3 storage tab)");
  });

  it("on ready, secured storage it is offered", async () => {
    stubApi({ "/api/resources/status": statusOf({ minio: readyMinio, s3Keys: { secured: true, iamOn: true, needsSecuring: false }, pipelineServers: [old] }), "/api/resources/projects": { projects: ["dev"] } });
    renderAt("/test-resources?tab=pipelines&project=dev");
    const { alert, link } = await recreateIn();
    expect(link).toBeEnabled();
    expect(alert).not.toHaveTextContent("Not available now");
  });
});

describe("A6: Clean up MaaS while the server refuses it", () => {
  const maas = (platform: MaaSStatus["platform"]): MaaSStatus => ({
    platform, parts: [{ id: "dsc", title: "MaaS in the DataScienceCluster", state: "ready" }], subscription: "rhoai-nightly-updater-subscription",
  });
  const renderMaaS = (m: MaaSStatus) => {
    stubApi({ "/api/resources/status": statusOf({ dashboardUrl: "https://rh-ai.apps.example.com" }), "/api/resources/projects": { projects: ["dev"] }, "/api/resources/maas": m });
    renderAt("/test-resources?tab=maas");
  };

  it("others use the platform: Clean up MaaS is disabled with the server's reason", async () => {
    const why = "Others use this MaaS platform: MaaSSubscription models-as-a-service/team-sub. Removing it would break them. They unpublish and remove theirs first.";
    renderMaaS(maas({ deployed: true, ready: true, managedByTool: true, teardownBlockedReason: why }));
    const button = await screen.findByRole("button", { name: "Clean up MaaS" });
    expect(button).toHaveAttribute("aria-disabled", "true");
    expect(button).toHaveAccessibleDescription(why);
  });

  it("nothing in the way: Clean up MaaS is offered", async () => {
    renderMaaS(maas({ deployed: true, ready: true, managedByTool: true }));
    expect(await screen.findByRole("button", { name: "Clean up MaaS" })).not.toHaveAttribute("aria-disabled", "true");
  });
});
