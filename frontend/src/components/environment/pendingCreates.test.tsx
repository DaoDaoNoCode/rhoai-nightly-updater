import { describe, expect, it } from "vitest";
import { render, screen, within } from "@testing-library/react";
import { UserProjectView } from "./UserProjectView";
import { projectStatus, stubUserApi } from "../../test/userFixtures";
import { contract } from "../../test/contract";
import { jsonResponse } from "../../test/apiStub";

// A create that could not be recorded yet (a pending create): the part
// shows the status's one neutral line, in both of its states.

const PENDING = "1 object this tool created is not recorded yet (pending). The next Set up, Delete or Clean up of this part records it as this tool's, or forgets it if it is gone.";

describe("a pending create", () => {
  it("the workbench shows the pending line", async () => {
    stubUserApi({
      "/api/resources/workbench": () => jsonResponse({ ...contract.workbenchUser("team-a"), pending: PENDING }),
    });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const wb = await screen.findByRole("region", { name: "Workbench" });
    expect(await within(wb).findByText(PENDING)).toBeInTheDocument();
    expect(within(wb).getByRole("button", { name: "Set up to record it" })).toBeInTheDocument();
  });

  it("S3 storage whose objects are not recorded offers Repair, which records them", async () => {
    stubUserApi({
      "/api/resources/project-s3": () => jsonResponse({ ...contract.projectStorageUser("team-a"), managedByTool: false, pending: PENDING }),
    });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const s3 = await screen.findByRole("region", { name: "S3 storage" });
    expect(await within(s3).findByText(PENDING)).toBeInTheDocument();
    expect(within(s3).getByRole("button", { name: "Repair to record it" })).toBeInTheDocument();
  });

  it("the models show the pending line with a Set up", async () => {
    stubUserApi({
      "/api/resources/status": () => jsonResponse({ ...projectStatus("team-a"), modelsPending: PENDING }),
    });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const models = await screen.findByRole("region", { name: "Models" });
    expect(await within(models).findByText(PENDING)).toBeInTheDocument();
    expect(within(models).getByRole("button", { name: "Set up a model to record it" })).toBeInTheDocument();
  });

  it("the S3 storage shows the pending line before it is set up", async () => {
    stubUserApi({
      "/api/resources/project-s3": () => jsonResponse({ ...contract.projectStorageUser("team-a"), deployed: false, ready: false, readyForPipelineServer: false, pending: PENDING }),
    });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const s3 = await screen.findByRole("region", { name: "S3 storage" });
    expect(await within(s3).findByText(PENDING)).toBeInTheDocument();
    expect(within(s3).getByRole("button", { name: "Set up to record it" })).toBeInTheDocument();
  });

  it("shows nothing without one", async () => {
    stubUserApi();
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const s3 = await screen.findByRole("region", { name: "S3 storage" });
    await within(s3).findByText(/it has no address outside the cluster\./);
    expect(screen.queryByText(/not recorded yet \(pending\)/)).not.toBeInTheDocument();
  });
});
