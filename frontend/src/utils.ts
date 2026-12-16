import type { StatusResponse } from "./types";

/**
 * A release version (vMAJOR.MINOR.PATCH) or a pre-release of one
 * (vX.Y.Z-alpha.N, -beta.N, -rc.N, as scripts/release.sh tags them); main
 * and commit builds are not. The update check runs for both: the backend
 * offers a pre-release its release once that exists, and never offers one.
 */
export function isReleaseVersion(version: string | undefined): version is string {
  return !!version && /^v(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(-(alpha|beta|rc)\.[1-9]\d*)?$/.test(version);
}

/**
 * The gitops profile does not use additional-pull-secret: it reads no Secret
 * and contacts no registry, and the cluster's own pull secrets (which Git or
 * ACM manage) are used (pkg/cluster/internal/gitops/gitops_profile.go,
 * gitOpsProfileNoPullSecret). The backend does not read it there, so the
 * status says nothing about it.
 */
export function pullSecretNotUsed(status: StatusResponse | null, gitOpsProfile: boolean): boolean {
  return gitOpsProfile && !!status;
}

/** The pull secret is ready, or not used (the gitops profile without one). */
export function pullSecretReady(status: StatusResponse | null, gitOpsProfile = false): boolean {
  return !!(status?.pullSecret.exists && status.pullSecret.valid) || pullSecretNotUsed(status, gitOpsProfile);
}

/**
 * The nodes may not have the quay.io/rhoai credentials and nothing shows
 * that they do: a self-managed (or unknown) cluster whose nodes pull with
 * openshift-config/pull-secret, which the updater cannot read, and no
 * nightly catalog runs its quay.io/rhoai image yet. Once additional-pull-secret
 * is saved, the setup card stays open at the top with the command for it.
 * Update is not held back: its own catalog check is the real test.
 */
export function nodePullUnverified(status: StatusResponse | null, gitOpsProfile = false): boolean {
  const nodes = status?.pullSecret.nodes;
  return !gitOpsProfile && !!nodes && !nodes.pulled && pullSecretReady(status);
}

/** Why a change waits for prerequisitesMet: the disabled reason of Update, Reinstall and their actions. */
export const SETUP_FIRST_REASON = "Finish the one-time cluster setup first (pull secret and image mirror).";

export function prerequisitesMet(status: StatusResponse | null, gitOpsProfile = false): boolean {
  return pullSecretReady(status, gitOpsProfile) && !!status?.imageMirror.exists;
}

/** "a", "a and b", "a, b and c". */
function joinNames(names: string[]): string {
  return names.length <= 1 ? names.join("") : `${names.slice(0, -1).join(", ")} and ${names[names.length - 1]}`;
}

/**
 * Why Update, Install a different build and Re-deploy are disabled: two or
 * more Subscriptions have RHOAI's package (subscription.conflicting), so the
 * tool cannot tell which one is RHOAI's to delete and recreate. null otherwise.
 */
export function subscriptionConflictReason(status: StatusResponse | null): string | null {
  const names = status?.subscription.conflicting ?? [];
  if (names.length < 2) return null;
  return `Subscriptions ${joinNames(names)} have RHOAI's package, so the tool cannot tell which one is RHOAI's. Keep one and delete the others first.`;
}

/**
 * The gitops profile only: other Subscriptions than rhods-operator that own
 * RHOAI's InstallPlans (subscription.outsideProfile). OLM makes every
 * Subscription of the namespace an owner, so their package is not known; the
 * profile cannot read them, and its Update refuses while they own them.
 * null otherwise.
 */
export function subscriptionOutsideProfileReason(status: StatusResponse | null): string | null {
  const names = status?.subscription.outsideProfile ?? [];
  if (names.length === 0) return null;
  return `RHOAI's InstallPlans are also owned by Subscription ${joinNames(names)}, which the gitops profile cannot read; Update refuses while it owns them.`;
}

export function operatorInstalled(status: StatusResponse | null): boolean {
  return !!(status?.subscription.source || (status?.csv.phase && status.csv.phase !== "Not Found"));
}

/** Elapsed time since startMs as "42s" or "3m 5s". */
export function formatElapsed(startMs: number, now = Date.now()): string {
  const elapsed = Math.max(0, Math.floor((now - startMs) / 1000));
  if (elapsed < 60) return `${elapsed}s`;
  const min = Math.floor(elapsed / 60);
  const sec = elapsed % 60;
  return `${min}m ${sec}s`;
}

/** The local time of day of a timestamp as "HH:MM" (24-hour), or "" when it cannot be read. */
export function formatClockTime(dateStr: string | undefined): string {
  const date = dateStr ? new Date(dateStr) : null;
  if (!date || Number.isNaN(date.getTime())) return "";
  return `${String(date.getHours()).padStart(2, "0")}:${String(date.getMinutes()).padStart(2, "0")}`;
}

export function formatRelativeTime(dateStr: string): string {
  try {
    const date = new Date(dateStr);
    const now = new Date();
    const diffMs = now.getTime() - date.getTime();
    if (Number.isNaN(diffMs)) return dateStr;
    if (diffMs < 0) return "just now";

    const mins = Math.floor(diffMs / 60000);
    if (mins < 1) return "just now";
    if (mins < 60) return `${mins}m ago`;

    const hours = Math.floor(mins / 60);
    if (hours < 24) return `${hours}h ago`;

    const days = Math.floor(hours / 24);
    if (days < 7) return `${days}d ago`;
    if (days < 30) return `${Math.floor(days / 7)}w ago`;
    if (days < 365) return `${Math.floor(days / 30)}mo ago`;
    return `${Math.floor(days / 365)}y ago`;
  } catch {
    return dateStr;
  }
}

/**
 * Deep equality of JSON data (what the API answers): plain objects, arrays,
 * strings, numbers, booleans and null; an undefined value counts like a
 * missing key, as in JSON. A poll whose answer equals the last one keeps the
 * last object, so React sees no change and renders nothing again.
 */
export function sameData(a: unknown, b: unknown): boolean {
  if (a === b) return true;
  if (typeof a !== "object" || typeof b !== "object" || a === null || b === null) return false;
  if (Array.isArray(a) !== Array.isArray(b)) return false;
  if (Array.isArray(a) && Array.isArray(b)) return a.length === b.length && a.every((v, i) => sameData(v, b[i]));
  const x = a as Record<string, unknown>;
  const y = b as Record<string, unknown>;
  for (const k of new Set([...Object.keys(x), ...Object.keys(y)])) {
    if (!sameData(x[k], y[k])) return false;
  }
  return true;
}
