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

/** Input by which the reader takes over the page: they move the focus or scroll it themselves. */
const READER_INPUT = ["keydown", "pointerdown", "wheel", "touchmove"] as const;

/**
 * Land on target's heading as soon as it is on the page, while the cards'
 * bodies may still load: scroll its card to the top and move the focus to
 * the heading (it takes tabIndex -1 and HEADING_FOCUS_STYLE), as an in-page
 * link and PatternFly's JumpLinks do. The cards above it still grow as their
 * reads answer: the card is kept at the top (before the browser paints, as
 * scroll anchoring would) until the reader takes over. Once per navigation,
 * and not at all once the reader has pressed a key, pointed, or scrolled
 * since the navigation: neither the focus nor the page moves under them
 * (WCAG 3.2, Predictable). Their input, or the focus leaving the heading,
 * ends the keeping, so the page's later reads do not pull them back.
 */
export function useLandOnHeading(target: LandingTarget | undefined): void {
  const settled = useRef<string | null>(null);
  const id = target?.id;
  const key = target?.key;
  useEffect(() => {
    if (!id || settled.current === key) return;
    let card: Element | null = null;
    let heading: HTMLElement | null = null;
    const end = () => {
      observer.disconnect();
      READER_INPUT.forEach((type) => window.removeEventListener(type, readerTookOver, true));
      heading?.removeEventListener("focusout", readerTookOver);
    };
    const readerTookOver = () => {
      settled.current = key ?? null;
      end();
    };
    const land = () => {
      if (card) {
        // Optional call: jsdom has no scrollIntoView.
        card.scrollIntoView?.({ block: "start", behavior: "auto" });
        return;
      }
      const el = document.getElementById(id);
      if (!el) return;
      settled.current = key ?? null;
      // Its card to the top, so the card's edge shows above the heading.
      card = el.closest("section") ?? el;
      const reduce = window.matchMedia?.("(prefers-reduced-motion: reduce)").matches;
      card.scrollIntoView?.({ block: "start", behavior: reduce ? "auto" : "smooth" });
      el.focus({ preventScroll: true });
      heading = el;
      el.addEventListener("focusout", readerTookOver);
    };
    // Every change to the page: the heading mounts with its card, before the page's reads answer; then the cards above it grow.
    const observer = new MutationObserver(land);
    READER_INPUT.forEach((type) => window.addEventListener(type, readerTookOver, { capture: true, passive: true }));
    observer.observe(document.body, { childList: true, subtree: true, characterData: true });
    land();
    return end;
  }, [id, key]);
}
