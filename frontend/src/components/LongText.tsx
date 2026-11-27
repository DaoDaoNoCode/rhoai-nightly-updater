import React, { useState } from "react";
import { CodeBlock, CodeBlockCode, ExpandableSection } from "@patternfly/react-core";

/**
 * The first clause of a backend message, for a one-line summary: up to the
 * first line break, sentence end or ": " that starts a nested error.
 */
export function firstClause(text: string, max = 120): string {
  const firstLine = text.trim().split("\n")[0];
  const cut = firstLine.search(/(\.\s)|(:\s)|(;\s)/);
  let clause = cut > 0 ? firstLine.slice(0, cut) : firstLine.replace(/[.:;]$/, "");
  // eslint-disable-next-line no-restricted-syntax -- truncation: the dots mark the cut, not a label
  if (clause.length > max) clause = `${clause.slice(0, max - 1).trimEnd()}…`;
  return clause;
}

/**
 * Prose that may be long (operator and Kubernetes messages): shown in full
 * up to `lines` lines, with "Show more" when it is longer.
 */
export const TruncatedText: React.FC<{ children: React.ReactNode; lines?: number }> = ({ children, lines = 2 }) => {
  const [expanded, setExpanded] = useState(false);
  return (
    <ExpandableSection
      variant="truncate"
      truncateMaxLines={lines}
      isExpanded={expanded}
      onToggle={(_e, value) => setExpanded(value)}
      toggleTextCollapsed="Show more"
      toggleTextExpanded="Show less"
    >
      {children}
    </ExpandableSection>
  );
};

/**
 * The first sentence of a backend message, and the rest: the text up to the
 * first ". " (or "? ", "! ") followed by a capital letter, outside
 * parentheses and brackets, so a kubelet or registry answer quoted in them
 * stays whole. "quay.io/rhoai" has no space after its dot.
 */
export function splitFirstSentence(text: string): [string, string] {
  let depth = 0;
  for (let i = 0; i + 2 < text.length; i++) {
    const ch = text[i];
    if (ch === "(" || ch === "[") depth++;
    else if ((ch === ")" || ch === "]") && depth > 0) depth--;
    else if (depth === 0 && ".?!".includes(ch) && text[i + 1] === " " && /[A-Z]/.test(text[i + 2])) {
      return [text.slice(0, i + 1), text.slice(i + 2)];
    }
  }
  return [text, ""];
}

/**
 * A long backend message as its first sentence, the summary, with the rest
 * under "Show more". `after` (a hint) follows the summary.
 */
export const SummaryWithMore: React.FC<{ text: string; after?: React.ReactNode }> = ({ text, after }) => {
  const [expanded, setExpanded] = useState(false);
  const [summary, rest] = splitFirstSentence(text);
  return (
    <>
      {summary}
      {after && <> {after}</>}
      {rest && (
        <ExpandableSection
          isExpanded={expanded}
          onToggle={(_e, value) => setExpanded(value)}
          toggleTextCollapsed="Show more"
          toggleTextExpanded="Show less"
        >
          {rest}
        </ExpandableSection>
      )}
    </>
  );
};

/**
 * Machine output (logs, raw errors, JSON) behind a "Show details" toggle,
 * in a code block that keeps line breaks and wraps long tokens.
 */
export const TechnicalDetails: React.FC<{ text: string | string[]; toggleText?: string }> = ({ text, toggleText = "Show details" }) => {
  const [expanded, setExpanded] = useState(false);
  const body = Array.isArray(text) ? text.join("\n") : text;
  if (!body.trim()) return null;
  return (
    <ExpandableSection
      toggleText={expanded ? "Hide details" : toggleText}
      isExpanded={expanded}
      onToggle={(_e, value) => setExpanded(value)}
    >
      <CodeBlock>
        <CodeBlockCode>{body}</CodeBlockCode>
      </CodeBlock>
    </ExpandableSection>
  );
};
