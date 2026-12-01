/** Environment recipes: plan, run, resume, stop and the last run (cluster-admins only; not in the gitops profile). */

import type { EnvironmentRecipe, ProjectRecipeCleanupPreview, ProjectRecipeStatus, RecipePlan, RecipeRunAccepted, RecipeRunStatus } from '../../types';
import { request } from './client';

/** The last recipe run, and whether it runs now. */
export function getRecipeRun(signal?: AbortSignal): Promise<RecipeRunStatus> {
  return request('/api/recipes/run', { signal });
}

/** What a run of the recipe would do; read-only. A recipe that is not valid fails with 400 validation (details.problems). */
export function planRecipe(recipe: EnvironmentRecipe): Promise<RecipePlan> {
  return request('/api/recipes/plan', { method: 'POST', body: JSON.stringify({ recipe }) });
}

/**
 * Starts a run: 202 with its ID. A refusal throws: 422 prerequisites
 * (details.problems and details.plan), 400 validation, 409 cluster_busy.
 */
export function runRecipe(recipe: EnvironmentRecipe): Promise<RecipeRunAccepted> {
  return request('/api/recipes/run', { method: 'POST', body: JSON.stringify({ recipe }) });
}

/** Runs the recorded run again: each step skips what is set up. reresolveBuild looks up the recipe's build again. */
export function resumeRecipe(runId: string, reresolveBuild = false): Promise<RecipeRunAccepted> {
  return request('/api/recipes/resume', { method: 'POST', body: JSON.stringify(reresolveBuild ? { runId, reresolveBuild } : { runId }) });
}

/** Stop after this step; 409 not_running when this updater process runs none. */
export function stopRecipe(): Promise<{ stopRequested: boolean }> {
  return request('/api/recipes/stop', { method: 'POST' });
}

/** A project's last project recipe run, and the steps a run offers (every signed-in user, in their own projects). */
export function getProjectRecipe(project: string, signal?: AbortSignal): Promise<ProjectRecipeStatus> {
  return request(`/api/recipes/project/run?project=${encodeURIComponent(project)}`, { signal });
}

/** Starts a project recipe run: 202 with its ID. A step the user may not run refuses the whole run (details.problems). */
export function runProjectRecipe(project: string, steps: string[], model?: string): Promise<RecipeRunAccepted> {
  return request('/api/recipes/project/run', { method: 'POST', body: JSON.stringify(model ? { project, steps, model } : { project, steps }) });
}

/** Runs the project's recorded run again; each step skips what is set up. */
export function resumeProjectRecipe(project: string, runId: string): Promise<RecipeRunAccepted> {
  return request('/api/recipes/project/resume', { method: 'POST', body: JSON.stringify({ project, runId }) });
}

/**
 * Removes what the project's recorded run created, each part with its own removal. confirmRemove is what the user
 * reviewed as removed (the preview's remove, [] for none): the server removes no other part. confirmWorkbenches as
 * the pipeline server's Delete.
 */
export function cleanupProjectRecipe(project: string, runId: string, confirmRemove: string[], confirmWorkbenches?: Record<string, string>): Promise<RecipeRunAccepted> {
  return request('/api/recipes/project/cleanup', { method: 'POST', body: JSON.stringify(confirmWorkbenches ? { project, runId, confirmRemove, confirmWorkbenches } : { project, runId, confirmRemove }) });
}

/** What Clean up would remove and leave unchanged now; changes nothing. */
export function previewProjectRecipeCleanup(project: string, runId: string): Promise<ProjectRecipeCleanupPreview> {
  return request('/api/recipes/project/cleanup', { method: 'POST', body: JSON.stringify({ project, runId, preview: true }) });
}

/** Stop after this step; 409 not_running when no run of the user's runs there in this updater pod. */
export function stopProjectRecipe(project: string): Promise<{ stopRequested: boolean }> {
  return request('/api/recipes/project/stop', { method: 'POST', body: JSON.stringify({ project }) });
}
