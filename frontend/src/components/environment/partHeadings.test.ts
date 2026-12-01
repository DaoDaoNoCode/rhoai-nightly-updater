import { describe, expect, it } from "vitest";
import { PART_HEADING, partHeadingForOperation } from "./partHeadings";

describe("partHeadingForOperation", () => {
  // Every project action's operation type (pkg/api operationTypes, the project routes and the project recipe).
  it.each([
    ["project-recipe", PART_HEADING.recipe],
    ["project-s3", PART_HEADING.s3],
    ["project-pipeline-server", PART_HEADING.pipelines],
    ["project-model", PART_HEADING.models],
    ["workbench", PART_HEADING.workbench],
    ["playground", PART_HEADING.playground],
    ["mlflow-samples", PART_HEADING.mlflow],
  ])("%s lands on %s", (type, heading) => {
    expect(partHeadingForOperation(type)).toBe(heading);
  });

  it.each([[undefined], [""], ["update"], ["models"]])("%s names no part", (type) => {
    expect(partHeadingForOperation(type)).toBeUndefined();
  });
});
