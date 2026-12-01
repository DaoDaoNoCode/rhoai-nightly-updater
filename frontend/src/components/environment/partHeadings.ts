import { useEffect, useRef } from "react";

/** The heading IDs of a user's Environment page: the recipe card and each part's card. */
export const PART_HEADING = {
  recipe: "user-env-recipe",
  s3: "user-env-s3",
  pipelines: "user-env-pipelines",
  models: "user-env-models",
  workbench: "user-env-workbench",
  playground: "user-env-playground",
  mlflow: "user-env-mlflow",
} as const;

/** A heading that only takes focus from code (tabIndex -1): no outline box across the card, as it is not a control. */
export const HEADING_FOCUS_STYLE = { outline: "none" } as const;

/** The part each project action acts on, by its operation type (pkg/api operationTypes). */
const HEADING_BY_OPERATION: Record<string, string> = {
  "project-recipe": PART_HEADING.recipe,
  "project-s3": PART_HEADING.s3,
  "project-pipeline-server": PART_HEADING.pipelines,
  "project-model": PART_HEADING.models,
  workbench: PART_HEADING.workbench,
  playground: PART_HEADING.playground,
  "mlflow-samples": PART_HEADING.mlflow,
};

/** The heading of the part a project action of this operation type acts on, or undefined when it names none. */
export function partHeadingForOperation(type: string | undefined): string | undefined {
  return type ? HEADING_BY_OPERATION[type] : undefined;
}

/** Where to land: the heading the address names (#id), once per navigation (the location's key). */
export interface LandingTarget {
  id: string;
  key: string;
}

/** The landing target of a location: its #id, if any. */
export function landingTarget(hash: string, key: string): LandingTarget | undefined {
  return hash.length > 1 ? { id: hash.slice(1), key } : undefined;
}

/**
 * Land on target's heading once the page is ready: scroll its card to the
 * top and move the focus to the heading (it takes tabIndex -1 and
 * HEADING_FOCUS_STYLE), as an in-page link does. Once per navigation, so the
 * page's later reads do not pull the reader back.
 */
export function useLandOnHeading(target: LandingTarget | undefined, ready: boolean): void {
  const landed = useRef<string | null>(null);
  const id = target?.id;
  const key = target?.key;
  useEffect(() => {
    if (!ready || !id || landed.current === key) return;
    const el = document.getElementById(id);
    if (!el) return;
    landed.current = key ?? null;
    const reduce = window.matchMedia?.("(prefers-reduced-motion: reduce)").matches;
    // Its card to the top, so the card's edge shows above the heading. Optional call: jsdom has no scrollIntoView.
    (el.closest("section") ?? el).scrollIntoView?.({ block: "start", behavior: reduce ? "auto" : "smooth" });
    el.focus({ preventScroll: true });
  }, [ready, id, key]);
}
