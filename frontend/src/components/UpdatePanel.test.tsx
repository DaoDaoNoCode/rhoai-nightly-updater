import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, fireEvent, screen, within } from "@testing-library/react";
import { UpdatePanel } from "./UpdatePanel";
import { OperationProgress } from "./OperationProgress";
import { useClusterStatus, useOperation } from "../state/AppState";
import { ADMIN_PERMISSIONS, nightlyStatus, renderWithApp, settleApps } from "../test/providers";
import { BACKGROUND_POLL_MS } from "../constants";

const START = new Date("2026-10-06T14:30:00Z").getTime();
const tick = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms));

// As StatusPage passes it: the status from the app state, polled every minute.
const FromAppState: React.FC = () => {
  const { status } = useClusterStatus();
  return <UpdatePanel status={status} latest={null} onRequestUpdate={vi.fn()} />;
};

beforeEach(() => {
  vi.useFakeTimers({ now: START, toFake: ["setTimeout", "clearTimeout", "setInterval", "clearInterval", "Date"] });
});
afterEach(() => {
  vi.useRealTimers();
});

describe("the warning that someone else changed the operator", () => {
  it("counts up with the status polls and goes away 10 minutes after their change, also when the status does not change", async () => {
    // alice updated 2 minutes before the page opened; every poll answers the same status.
    const status = nightlyStatus({
      activity: [{ timestamp: new Date(START - 2 * 60_000).toISOString(), user: "alice", action: "update", detail: "", success: true, category: "operator", label: "Update to nightly" }],
    });
    // A new object per answer, as the API's JSON is.
    renderWithApp(<FromAppState />, { status: async () => structuredClone(status) });
    await tick(0);
    await tick(0);
    expect(screen.getByText("alice changed the operator 2 min ago")).toBeInTheDocument();
    for (let i = 0; i < 3; i++) await tick(BACKGROUND_POLL_MS);
    expect(screen.getByText("alice changed the operator 5 min ago")).toBeInTheDocument();
    for (let i = 0; i < 6; i++) await tick(BACKGROUND_POLL_MS);
    expect(screen.queryByText(/alice changed the operator/)).not.toBeInTheDocument();
    await settleApps();
  });
});

// Live (2026-12-01, a fresh cluster): after "Install this build", the
// checklist showed a red "Your update is still running. Wait for it to
// finish.", which read like a failed prerequisite.
describe("the checklist's operation item", () => {
  // Starts an update whose stream never ends (it keeps running).
  const Starter: React.FC = () => {
    const op = useOperation();
    return <button onClick={() => op.start("update", () => new AbortController())}>start</button>;
  };
  // The checklist item that holds text.
  const item = (text: RegExp | string) => within(document.getElementById("preflight-checks")!).getByText(text).closest("li")!;
  const running = async (status: ReturnType<typeof nightlyStatus>) => {
    const app = renderWithApp(<><Starter /><OperationProgress /><FromAppState /></>, { status: async () => structuredClone(status) });
    await app.settled();
    fireEvent.click(screen.getByRole("button", { name: "start" }));
    await app.settled();
    return app;
  };

  it("idle: no other operation is running, a pass", async () => {
    const app = renderWithApp(<FromAppState />);
    await app.settled();
    expect(within(item("No other operation is running")).getByLabelText("Ready")).toBeInTheDocument();
    await settleApps();
  });

  it("an update of this tab: a note that says where its progress is, never a failure", async () => {
    await running(nightlyStatus());
    const li = item(/^Your update is running\./);
    expect(li).toHaveTextContent("Your update is running. Its progress is shown above; you can start another once it finishes.");
    expect(within(li).getByLabelText("Note")).toBeInTheDocument();
    expect(within(li).queryByLabelText("Blocking")).toBeNull();
    expect(screen.getByRole("heading", { name: "Update: starting" })).toBeInTheDocument();
    await settleApps();
  });

  it("a first install is named an install", async () => {
    await running(nightlyStatus({ csv: { name: "", version: "", phase: "Not Found" }, nightly: undefined }));
    expect(item(/^Your install is running\./)).toHaveTextContent("Your install is running. Its progress is shown above; you can start another once it finishes.");
    // The progress card names it the same way.
    expect(screen.getByRole("heading", { name: "Install: starting" })).toBeInTheDocument();
    await settleApps();
  });

  it("a teammate's operation: the same note, naming it", async () => {
    const app = renderWithApp(<FromAppState />, { operation: async () => ({ inProgress: true, operation: { id: "op-1", type: "update", label: "Update to nightly", user: "alice", startedAt: new Date(START).toISOString() } }) });
    await app.settled();
    const li = item(/^alice is running/);
    expect(li).toHaveTextContent(`alice is running "Update to nightly". Its progress is shown above; you can start another once it finishes.`);
    expect(within(li).getByLabelText("Note")).toBeInTheDocument();
    await settleApps();
  });

  it("a reason that is not a running operation still blocks", async () => {
    const app = renderWithApp(<FromAppState />, { permissions: async () => ({ ...ADMIN_PERMISSIONS, canMutate: false, reason: "Sign in again to make changes." }) });
    await app.settled();
    expect(within(item("Sign in again to make changes.")).getByLabelText("Blocking")).toBeInTheDocument();
    expect(screen.queryByText("No other operation is running")).toBeNull();
    await settleApps();
  });
});
