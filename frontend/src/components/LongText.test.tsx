import React from "react";
import { describe, expect, it } from "vitest";
import { fireEvent, render, screen } from "@testing-library/react";
import { SummaryWithMore, splitFirstSentence } from "./LongText";

const LEAD = "The cluster's nodes could not log in to quay.io/rhoai: Quay rejected the login of robot rhoai+testops_rhoai_readonly_bot in the nodes' pull secret (openshift-config/pull-secret).";
const SECOND = "The updater's own saved token works, so the nodes' copy is out of date or wrong: update the quay.io/rhoai entry with the command under Pull secret in the cluster setup (Status page), then click Check that the nodes can pull.";
const DETAILS = "Replacement catalog validation failed: the catalog image quay.io/rhoai/rhoai-fbc-fragment:rhoai-3.4@sha256:abc cannot be pulled (ErrImagePull: [pull image err: unable to retrieve auth token: invalid username/password: unauthorized: Could not find robot with username: rhoai+testops_rhoai_readonly_bot and supplied password.; artifact err: unauthorized]). Nothing was changed.";

describe("splitFirstSentence", () => {
  it.each([
    ["the lead of a rejected login", `${LEAD} ${SECOND} ${DETAILS}`, LEAD, `${SECOND} ${DETAILS}`],
    ["a pull failure without a lead keeps the kubelet's answer whole", DETAILS, DETAILS.replace(" Nothing was changed.", ""), "Nothing was changed."],
    ["one sentence", "The check found no answer.", "The check found no answer.", ""],
    ["no sentence end followed by a capital", "registry quay.io/rhoai. then more", "registry quay.io/rhoai. then more", ""],
    ["an abbreviation does not end the sentence", "Check the registry, e.g. Quay, for the robot. Then retry.", "Check the registry, e.g. Quay, for the robot.", "Then retry."],
    ["a line break ends the first sentence", "The check failed: unauthorized\nThe kubelet's answer is in the events.", "The check failed: unauthorized", "The kubelet's answer is in the events."],
    ["two spaces after the period", "Quay rejected the login.  The token was accepted.", "Quay rejected the login.", "The token was accepted."],
    ["a line break inside brackets keeps the answer whole", "Failed (ErrImagePull: [a\nb]). Next.", "Failed (ErrImagePull: [a\nb]).", "Next."],
  ])("%s", (_name, text, first, rest) => {
    expect(splitFirstSentence(text)).toEqual([first, rest]);
  });
});

describe("SummaryWithMore", () => {
  it("shows the first sentence and the hint, and the rest under Show more", () => {
    render(<SummaryWithMore text={`${LEAD} ${SECOND} ${DETAILS}`} after="Check the pull secret under Cluster setup." />);
    expect(screen.getByText(LEAD, { exact: false })).toBeVisible();
    expect(screen.getByText("Check the pull secret under Cluster setup.", { exact: false })).toBeVisible();
    expect(screen.getByText(`${SECOND} ${DETAILS}`)).not.toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "Show more" }));
    expect(screen.getByText(`${SECOND} ${DETAILS}`)).toBeVisible();
    expect(screen.getByRole("button", { name: "Show less" })).toBeInTheDocument();
  });

  it("has no toggle for one sentence", () => {
    render(<SummaryWithMore text="The check found no answer." />);
    expect(screen.queryByRole("button")).not.toBeInTheDocument();
  });
});
