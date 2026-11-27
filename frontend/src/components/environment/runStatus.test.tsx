import { render, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { RunStatusLabel, runStateStatus, runStatusText, runStepStatus, type RunStatus } from "./resourceStatus";

describe("the run vocabulary", () => {
  it("names a step that never started Waiting while the run goes on, Not run once it ended", () => {
    expect(runStepStatus("pending", false)).toBe("waiting");
    expect(runStepStatus("pending", true)).toBe("not-run");
    expect(runStepStatus("running", false)).toBe("running");
    expect(runStepStatus("running", true)).toBe("interrupted");
    expect(runStepStatus("success", true)).toBe("done");
    expect(runStepStatus("skipped", true)).toBe("already-set-up");
    expect(runStepStatus("failed", true)).toBe("failed");
  });

  it("names a step a Stop or cancel keeps from running Will not run, and a step its cancel stopped Cancelled", () => {
    expect(runStepStatus("pending", false, { ending: true })).toBe("will-not-run");
    expect(runStepStatus("pending", true, { ending: true })).toBe("not-run");
    expect(runStepStatus("failed", true, { errorCode: "cancelled" })).toBe("cancelled");
    expect(runStepStatus("failed", true, { errorCode: "timeout" })).toBe("failed");
  });

  it("maps a run's recorded state", () => {
    expect(runStateStatus("running")).toBe("running");
    expect(runStateStatus("succeeded")).toBe("done");
    expect(runStateStatus("failed")).toBe("failed");
    expect(runStateStatus("stopped")).toBe("stopped");
    expect(runStateStatus("cancelled")).toBe("cancelled");
  });

  it.each<[RunStatus, string, string]>([
    ["waiting", "Waiting", "grey"],
    ["running", "Running", "blue"],
    ["stopping", "Stopping", "blue"],
    ["cancelling", "Cancelling", "blue"],
    ["done", "Done", "green"],
    ["already-set-up", "Already set up", "green"],
    ["failed", "Failed", "red"],
    ["stopped", "Stopped", "orange"],
    ["interrupted", "Interrupted", "orange"],
    ["cancelled", "Cancelled", "grey"],
    ["not-run", "Not run", "grey"],
    ["will-not-run", "Will not run", "grey"],
  ])("%s reads %s in %s, with an icon where colour alone would say it", (status, text, color) => {
    const { container } = render(<RunStatusLabel status={status} />);
    expect(screen.getByText(text)).toBeInTheDocument();
    expect(runStatusText(status)).toBe(text);
    const label = container.querySelector(".pf-v6-c-label")!;
    if (color !== "grey") expect(label.className).toContain(`pf-m-${color}`);
    // Every state but "Not run" and "Will not run" (nothing happened) carries an icon.
    expect(!!label.querySelector(".pf-v6-c-label__icon")).toBe(status !== "not-run" && status !== "will-not-run");
  });

  it("takes a longer text for the same state", () => {
    render(<RunStatusLabel status="stopped" text="Stopped: sign in again" />);
    expect(screen.getByText("Stopped: sign in again")).toBeInTheDocument();
  });
});
