import React from "react";
import { ProgressStep, ProgressStepper } from "@patternfly/react-core";
import InProgressIcon from "@patternfly/react-icons/dist/esm/icons/in-progress-icon";
import type { UpdateStep } from "../../types";

export interface StepState {
  status: UpdateStep["status"];
  message: string;
  /** The step's errorCode, when it failed with one. */
  errorCode?: string;
}

/**
 * Failed steps that leave work to the admin rather than a fault: shown as a
 * warning, as the run's outcome is (SetupRun runOutcome). keys_unverified:
 * pkg/cluster serving keycloakTeardown, the test users' keys wait for the
 * admin's check.
 */
const WARNING_CODES = new Set(["keys_unverified"]);

/**
 * The ordered steps of a run as a vertical PatternFly ProgressStepper: one
 * step per part, with its state and latest message. A failed step's message
 * is left out when it is the run's outcome (shownElsewhere): the outcome
 * alert under the steps already says it, and the same text twice reads as
 * two problems. A step that has not started shows its `pending` text, if
 * any (how long it usually takes).
 */
export const StepProgress: React.FC<{
  idPrefix: string;
  "aria-label": string;
  steps: { id: string; title: string; pending?: string }[];
  states: Record<string, StepState>;
  running: boolean;
  shownElsewhere?: string;
  /** Renders a step's message (for example with its identifiers as code); plain text by default. */
  formatMessage?: (message: string) => React.ReactNode;
}> = ({ idPrefix, "aria-label": ariaLabel, steps, states, running, shownElsewhere, formatMessage }) => (
  <ProgressStepper isVertical aria-label={ariaLabel}>
    {steps.map(({ id, title, pending }) => {
      const s = states[id];
      const current = running && s?.status === "running";
      const variant = !s ? "pending" : s.status === "success" ? "success" : s.status === "failed" ? (WARNING_CODES.has(s.errorCode ?? "") ? "warning" : "danger") : s.status === "skipped" ? "default" : "info";
      const message = !s ? pending : !((s.status === "failed" || s.status === "success") && s.message === shownElsewhere) ? s.message : undefined;
      const description = message && formatMessage ? formatMessage(message) : message;
      return (
        <ProgressStep key={id} id={`${idPrefix}-${id}`} titleId={`${idPrefix}-${id}-title`} variant={variant} isCurrent={current}
          aria-label={current ? `${title}: in progress` : undefined} description={description}
          // The same in-progress icon as the running banner and the Running label (PatternFly's custom-icon example).
          icon={current ? <InProgressIcon /> : undefined}>
          {formatMessage ? formatMessage(title) : title}
        </ProgressStep>
      );
    })}
  </ProgressStepper>
);
