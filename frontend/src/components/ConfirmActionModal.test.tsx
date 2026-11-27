import React, { useState } from "react";
import { fireEvent, render, screen, within } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { Checkbox } from "@patternfly/react-core";
import { ConfirmActionModal } from "./ConfirmActionModal";

/** A dialog whose choice changes what is lost, as Clean up dialogs do. */
const Dialog: React.FC = () => {
  const [keep, setKeep] = useState(true);
  return (
    <ConfirmActionModal isOpen title="Clean up?" confirmLabel="Clean up" confirmVariant="danger" onConfirm={() => {}} onCancel={() => {}}
      summary={<p>SUMMARY removes the setup.</p>}
      changesIntro="CHANGES intro:"
      changes={[<>Deletes the server</>]}
      changesOpen
      choice={<Checkbox id="keep" label="CHOICE keep the volume" isChecked={keep} onChange={(_e, v) => setKeep(v)} />}
      dataLoss={keep ? <>DATALOSS the server only.</> : <>DATALOSS the server and its volume.</>}>
      <p>CHILDREN what stays.</p>
    </ConfirmActionModal>
  );
};

describe("ConfirmActionModal", () => {
  it("leads with the summary and the changes, then the choice, the data-loss alert and the extra text", () => {
    render(<Dialog />);
    const dialog = screen.getByRole("dialog");
    const text = dialog.textContent ?? "";
    const order = ["SUMMARY", "CHANGES", "CHOICE", "DATALOSS", "CHILDREN"].map((w) => text.indexOf(w));
    expect(order.every((i) => i >= 0)).toBe(true);
    expect([...order].sort((a, b) => a - b)).toEqual(order);
    // The choice changes what the data-loss alert says, in place.
    expect(within(dialog).getByText("DATALOSS the server only.")).toBeInTheDocument();
    fireEvent.click(within(dialog).getByRole("checkbox", { name: "CHOICE keep the volume" }));
    expect(within(dialog).getByText("DATALOSS the server and its volume.")).toBeInTheDocument();
    const after = dialog.textContent ?? "";
    expect(after.indexOf("CHOICE")).toBeLessThan(after.indexOf("DATALOSS"));
    expect(after.indexOf("CHANGES")).toBeLessThan(after.indexOf("CHOICE"));
  });
});
