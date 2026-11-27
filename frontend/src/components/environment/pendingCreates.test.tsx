import { describe, expect, it } from "vitest";
import { render, screen, within } from "@testing-library/react";
import { UserProjectView } from "./UserProjectView";
import { stubUserApi } from "../../test/userFixtures";
import { contract } from "../../test/contract";
import { jsonResponse } from "../../test/apiStub";

// A create that could not be recorded yet (a pending create): the part
// shows the status's one neutral line, in both of its states.

const PENDING = "1 object this tool created is not recorded yet (pending). The next Set up, Delete or Clean up here records it as this tool's, or forgets it if it is gone.";

describe("a pending create", () => {
  it("the workbench shows the pending line", async () => {
    stubUserApi({
      "/api/resources/workbench": () => jsonResponse({ ...contract.workbenchUser("team-a"), pending: PENDING }),
    });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const wb = await screen.findByRole("region", { name: "Workbench" });
    expect(await within(wb).findByText(PENDING)).toBeInTheDocument();
  });

  it("the S3 storage shows the pending line before it is set up", async () => {
    stubUserApi({
      "/api/resources/project-s3": () => jsonResponse({ ...contract.projectStorageUser("team-a"), deployed: false, ready: false, pending: PENDING }),
    });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const s3 = await screen.findByRole("region", { name: "S3 storage" });
    expect(await within(s3).findByText(PENDING)).toBeInTheDocument();
  });

  it("shows nothing without one", async () => {
    stubUserApi();
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const s3 = await screen.findByRole("region", { name: "S3 storage" });
    await within(s3).findByText(/it has no address outside the cluster\./);
    expect(screen.queryByText(/not recorded yet \(pending\)/)).not.toBeInTheDocument();
  });
});
