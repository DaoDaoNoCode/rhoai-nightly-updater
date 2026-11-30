import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { KeycloakStatus } from "../../types";
import * as api from "../../services/api";
import { KEYCLOAK_LABEL, KeycloakSection, keycloakConfirm, keycloakSteps, keycloakVisible } from "./KeycloakSection";
import { runOutcome } from "./SetupRun";
import { StepProgress } from "./StepProgress";

const users: KeycloakStatus["users"] = [
  { username: "rnu-kc:org-admin", kind: "org-admin", description: "In the test organization, with the role admins", passwordCommand: "oc get secret keycloak-realm-secrets -n rhoai-nightly-updater-keycloak -o jsonpath='{.data.password-org-admin}' | base64 -d; echo" },
  { username: "rnu-kc:org-member", kind: "org-member", description: "In the test organization, without a role", passwordCommand: "oc get secret keycloak-realm-secrets -n rhoai-nightly-updater-keycloak -o jsonpath='{.data.password-org-member}' | base64 -d; echo" },
  { username: "rnu-kc:no-org", kind: "no-org", description: "In no organization", passwordCommand: "oc get secret keycloak-realm-secrets -n rhoai-nightly-updater-keycloak -o jsonpath='{.data.password-no-org}' | base64 -d; echo" },
];

const fresh: KeycloakStatus = {
  tenantReady: true, recorded: false, connected: false, namespace: "rhoai-nightly-updater-keycloak", clientId: "rnu-maas-test", gatewayHost: "maas.apps.example.com",
  parts: [
    { id: "operator", title: "Red Hat build of Keycloak operator (rhbk-operator)", state: "missing", message: "Set up installs it" },
    { id: "tenant", title: "MaaS tenant sign-in (spec.oidc)", state: "missing", message: "The tenant has no external OIDC sign-in." },
  ],
  users, setupPlan: ["Namespace rhoai-nightly-updater-keycloak", "Keycloak keycloak (one instance)"], cleanupPlan: [], cleanupKept: ["Namespace rhoai-nightly-updater-keycloak with the RHBK operator"],
  cleanupCommands: "oc delete namespace rhoai-nightly-updater-keycloak",
};

const connected: KeycloakStatus = {
  ...fresh, recorded: true, connected: true, issuer: "https://keycloak-ingress-rhoai-nightly-updater-keycloak.apps.example.com/realms/rnu-maas-test",
  parts: fresh.parts.map((p) => ({ ...p, state: "ready" as const, message: "Ready" })), setupPlan: [], cleanupPlan: ["Revoke the MaaS API keys of the three test users"],
};

function renderSection(k: KeycloakStatus | null, readOnly = false) {
  const setPending = vi.fn();
  render(
    <MemoryRouter>
      <KeycloakSection keycloak={k} keycloakError={null} onRetry={() => {}} baseReason={null} readOnly={readOnly} setPending={setPending} />
    </MemoryRouter>,
  );
  return { setPending };
}

afterEach(() => vi.restoreAllMocks());

describe("MaaS test sign-in (Keycloak)", () => {
  it("labels itself and offers Set up with what it creates", () => {
    const { setPending } = renderSection(fresh);
    expect(screen.getByRole("heading", { name: "Test sign-in (Keycloak)" })).toBeInTheDocument();
    expect(screen.getByText(KEYCLOAK_LABEL)).toBeInTheDocument();
    expect(screen.getByText(/changes sign-in for the whole tenant/)).toBeInTheDocument();
    // Not set up: an empty state with its one action; the parts wait behind a toggle.
    expect(screen.getByRole("heading", { name: "Test sign-in isn't set up" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Parts: 0 of 2 ready" })).toHaveAttribute("aria-expanded", "false");
    expect(screen.getByRole("button", { name: "What the test sign-in creates" })).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Set up the test sign-in" }));
    expect(setPending).toHaveBeenCalledWith({ kind: "setup-keycloak" });
    expect(screen.queryByRole("button", { name: "Clean up the test sign-in" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Check rnu-kc:org-admin" })).toBeNull();
  });

  it("titles its parts one level under the section's heading", () => {
    renderSection({ ...fresh, recorded: true });
    expect(screen.getByRole("heading", { level: 3, name: "Test sign-in (Keycloak)" })).toBeInTheDocument();
    expect(screen.getByRole("heading", { level: 4, name: "MaaS tenant sign-in (spec.oidc)" })).toBeInTheDocument();
  });

  it("a half-done Set up shows its parts and offers to finish it", () => {
    const { setPending } = renderSection({ ...fresh, recorded: true });
    expect(screen.queryByRole("heading", { name: "Test sign-in isn't set up" })).toBeNull();
    expect(screen.getByRole("list", { name: "What the test sign-in needs" })).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "Finish setting up the test sign-in" }));
    expect(setPending).toHaveBeenCalledWith({ kind: "setup-keycloak" });
  });

  it("connected: a summary first, the parts behind a toggle, and the organization caveat with its runbook link", () => {
    renderSection(connected);
    expect(screen.getByText(connected.issuer!)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Parts: 2 of 2 ready" })).toHaveAttribute("aria-expanded", "false");
    expect(screen.getByText("Test organization keys use the catch-all subscription")).toBeInTheDocument();
    expect(screen.getByRole("link", { name: /The runbook has the manual steps/ })).toHaveAttribute("href", expect.stringContaining("RUNBOOK.md#1041-test-sign-in-keycloak"));
  });

  it("is not shown to a user who is not a cluster-admin", () => {
    renderSection(fresh, true);
    expect(screen.queryByRole("heading", { name: "Test sign-in (Keycloak)" })).toBeNull();
  });

  it("Check shows the claims next to MaaS's requirements, never a token", async () => {
    const check = vi.spyOn(api, "checkKeycloakUser").mockResolvedValue({
      user: "rnu-kc:no-org", ok: false, modelsStatus: 401, modelsMessage: "MaaS refused the token (401)",
      claims: [{ name: "iss", value: "https://x/realms/rnu-maas-test", want: "https://x/realms/rnu-maas-test", ok: true }, { name: "email_verified", value: "false", want: "true", ok: false }],
    });
    renderSection(connected);
    fireEvent.click(screen.getByRole("button", { name: "Check rnu-kc:no-org" }));
    // The result opens under the user's row; a failing claim shows the claims open.
    await waitFor(() => expect(screen.getByRole("grid", { name: "Token claims of rnu-kc:no-org" })).toBeInTheDocument());
    expect(check).toHaveBeenCalledWith("rnu-kc:no-org");
    expect(screen.getByText("Doesn't match")).toBeInTheDocument();
    expect(screen.getAllByText("Meets")).toHaveLength(1);
    expect(screen.getByText("Something is missing")).toBeInTheDocument();
    expect(screen.getByText(/MaaS refused the token \(401\)/)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Details" })).toHaveAttribute("aria-expanded", "true");
  });

  it("claims that all meet MaaS's needs stay collapsed; a claim not in the token reads Missing", async () => {
    vi.spyOn(api, "checkKeycloakUser").mockResolvedValueOnce({
      user: "rnu-kc:org-admin", ok: true, modelsStatus: 200, modelsMessage: "MaaS accepted the token",
      claims: [{ name: "iss", value: "https://x/realms/rnu-maas-test", want: "https://x/realms/rnu-maas-test", ok: true }],
    }).mockResolvedValueOnce({
      user: "rnu-kc:org-member", ok: false, modelsStatus: 0,
      claims: [{ name: "org_id", value: "(absent)", want: "a lowercase UUID", ok: false }],
    });
    renderSection(connected);
    fireEvent.click(screen.getByRole("button", { name: "Check rnu-kc:org-admin" }));
    await waitFor(() => expect(screen.getByText("Can sign in")).toBeInTheDocument());
    expect(screen.getByRole("button", { name: "All 1 token claims meet MaaS's needs" })).toHaveAttribute("aria-expanded", "false");
    fireEvent.click(screen.getByRole("button", { name: "Check rnu-kc:org-member" }));
    await waitFor(() => expect(screen.getByText("Missing")).toBeInTheDocument());
  });

  it("Show password reads it into the user's row on request and Hide drops it", async () => {
    const read = vi.spyOn(api, "getKeycloakPassword").mockResolvedValue({ user: "rnu-kc:org-admin", password: "s3cret-value", command: "oc get secret" });
    renderSection(connected);
    expect(read).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole("button", { name: "Show the password of rnu-kc:org-admin" }));
    await waitFor(() => expect(screen.getByText("s3cret-value")).toBeInTheDocument());
    fireEvent.click(screen.getByRole("button", { name: "Hide the password of rnu-kc:org-admin" }));
    expect(screen.queryByText("s3cret-value")).toBeNull();
  });

  it("a shown password leaves the page when a change starts, the status turns stale or the realm is disconnected", async () => {
    vi.spyOn(api, "getKeycloakPassword").mockResolvedValue({ user: "rnu-kc:org-admin", password: "s3cret-value", command: "oc get secret" });
    const props = { keycloakError: null as string | null, onRetry: () => {}, baseReason: null as string | null, readOnly: false, setPending: vi.fn() };
    const view = render(<MemoryRouter><KeycloakSection keycloak={connected} {...props} /></MemoryRouter>);
    const show = async () => {
      fireEvent.click(screen.getByRole("button", { name: "Show the password of rnu-kc:org-admin" }));
      await waitFor(() => expect(screen.getByText("s3cret-value")).toBeInTheDocument());
    };
    await show();
    // A clean-up (any change) starts: the page-wide reason is set.
    view.rerender(<MemoryRouter><KeycloakSection keycloak={connected} {...props} baseReason="Another operation is in progress" /></MemoryRouter>);
    expect(screen.queryByText("s3cret-value")).toBeNull();
    view.rerender(<MemoryRouter><KeycloakSection keycloak={connected} {...props} /></MemoryRouter>);
    await show();
    // The status turns stale.
    view.rerender(<MemoryRouter><KeycloakSection keycloak={connected} {...props} keycloakError="Cannot read the test sign-in" /></MemoryRouter>);
    expect(screen.queryByText("s3cret-value")).toBeNull();
    view.rerender(<MemoryRouter><KeycloakSection keycloak={connected} {...props} /></MemoryRouter>);
    await show();
    // The realm is disconnected, then connected again: nothing comes back by itself.
    view.rerender(<MemoryRouter><KeycloakSection keycloak={{ ...connected, connected: false }} {...props} /></MemoryRouter>);
    expect(screen.queryByText("s3cret-value")).toBeNull();
    view.rerender(<MemoryRouter><KeycloakSection keycloak={connected} {...props} /></MemoryRouter>);
    expect(screen.queryByText("s3cret-value")).toBeNull();
  });

  it("a password that answers after a change started is dropped", async () => {
    let answer: (p: { user: string; password: string; command: string }) => void = () => {};
    vi.spyOn(api, "getKeycloakPassword").mockReturnValue(new Promise((resolve) => { answer = resolve; }));
    const props = { keycloakError: null, onRetry: () => {}, readOnly: false, setPending: vi.fn() };
    const view = render(<MemoryRouter><KeycloakSection keycloak={connected} {...props} baseReason={null} /></MemoryRouter>);
    fireEvent.click(screen.getByRole("button", { name: "Show the password of rnu-kc:org-admin" }));
    view.rerender(<MemoryRouter><KeycloakSection keycloak={connected} {...props} baseReason="Another operation is in progress" /></MemoryRouter>);
    view.rerender(<MemoryRouter><KeycloakSection keycloak={connected} {...props} baseReason={null} /></MemoryRouter>);
    await act(async () => { answer({ user: "rnu-kc:org-admin", password: "late-value", command: "oc get secret" }); });
    expect(screen.queryByText("late-value")).toBeNull();
  });

  it("a pending create says so and offers Set up to record it", () => {
    const { setPending } = renderSection({ ...connected, pending: "1 object this tool created is not recorded yet (pending)." });
    expect(screen.getByText(/not recorded yet \(pending\)/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Set up to record it" }));
    expect(setPending).toHaveBeenCalledWith({ kind: "setup-keycloak" });
  });

  it("the CLI commands read each user's own password", () => {
    renderSection(connected);
    fireEvent.click(screen.getByRole("button", { name: "Read a password from the CLI instead" }));
    const code = document.getElementById("keycloak-password-command-code")?.textContent ?? "";
    expect(code).toContain("# rnu-kc:org-member\noc get secret keycloak-realm-secrets -n rhoai-nightly-updater-keycloak -o jsonpath='{.data.password-org-member}'");
    expect(code).toContain("{.data.password-no-org}");
  });

  it("keys that Clean up could not verify: first, with only the ways to finish the clean-up", () => {
    // As the backend reports it after a Clean up with Keycloak stopped: recorded, the parts missing, no Set up planned.
    const unverified: KeycloakStatus = {
      ...fresh, recorded: true, connected: true, keysUnverified: ["rnu-kc:org-member"], keysCommands: "oc port-forward -n redhat-ai-gateway-infra svc/maas-api 18443:8443",
      setupPlan: [], setupWaits: true, setupBlockedReason: "Clean up is not finished: the MaaS API keys of rnu-kc:org-member are not verified as revoked. Finish it before you set up the test sign-in again.",
      cleanupPlan: ["Try again to revoke the MaaS API keys of rnu-kc:org-member"],
    };
    const { setPending } = renderSection(unverified);
    const alert = screen.getByText("Test users' MaaS API keys may still work");
    // The alert comes before the parts.
    expect(alert.compareDocumentPosition(screen.getByRole("button", { name: /^Parts:/ })) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(screen.queryByRole("button", { name: /setting up|Set up the test sign-in/ })).toBeNull();
    expect(screen.queryByRole("button", { name: "Clean up the test sign-in" })).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "I revoked them, finish clean-up" }));
    expect(setPending).toHaveBeenCalledWith({ kind: "teardown-keycloak", confirmKeysRevoked: true });
    fireEvent.click(screen.getByRole("button", { name: "Try to revoke them again" }));
    expect(setPending).toHaveBeenLastCalledWith({ kind: "teardown-keycloak" });
    const forget = keycloakConfirm({ kind: "teardown-keycloak", confirmKeysRevoked: true }, { ...unverified, cleanupPlan: [...unverified.cleanupPlan, "Secret rhoai-nightly-updater-keycloak-client"] });
    expect(forget?.title).toBe("Finish the clean-up without checking the keys?");
    // Not "try again to revoke": this dialog forgets them.
    expect(forget?.changes).toHaveLength(1);
  });

  it("a Clean up that leaves the keys to confirm asks for that check, not as stopped", () => {
    const run = { title: "Clean up the test sign-in", kind: "delete" as const, startedAt: 0, steps: [], states: {}, running: false };
    expect(runOutcome({ ...run, result: { success: false, errorCode: "keys_unverified", message: "One step left: confirm that the MaaS API keys of rnu-kc:org-admin are revoked" } }))
      .toEqual({ variant: "warning", title: "Check the test users' MaaS API keys" });
    expect(runOutcome({ ...run, result: { success: false, errorCode: "timeout", message: "x" } })).toEqual({ variant: "danger", title: "Clean up the test sign-in: stopped" });
  });

  it("a Clean up whose key commands cannot be given leads with that, offers only Run Clean up again, and still reads as a warning", () => {
    const run = { title: "Clean up the test sign-in", kind: "delete" as const, startedAt: 0, steps: [], states: {}, running: false };
    const message = "Not finished: the MaaS API keys of rnu-kc:org-admin may still work (keys outlive the realm), and the commands that list them cannot be given: maas-api's namespace cannot be read (HTTP 403). Run Clean up again once that is fixed: it gives the commands, and you then confirm that the keys are revoked.";
    expect(runOutcome({ ...run, result: { success: false, errorCode: "keys_unverified", message } })?.variant).toBe("warning");
    renderSection({ ...fresh, recorded: true, connected: false, keysUnverified: ["rnu-kc:org-admin"], keysCommands: "", setupPlan: [], setupWaits: true, cleanupPlan: ["The commands that list the MaaS API keys of rnu-kc:org-admin cannot be shown: maas-api's namespace cannot be read (HTTP 403)"] });
    expect(screen.getByRole("button", { name: "I revoked them, finish clean-up" })).toHaveAttribute("aria-disabled", "true");
    expect(screen.getByRole("button", { name: "Run Clean up again" })).not.toHaveAttribute("aria-disabled", "true");
  });

  it("the keys step of a Clean up that leaves them to the admin is a warning in the run dialog; a real failure stays danger", () => {
    const steps = keycloakSteps({ kind: "teardown-keycloak" });
    const { container } = render(<StepProgress idPrefix="kc" aria-label="progress" running={false} steps={steps} states={{
      "keycloak-keys": { status: "failed", message: "Not verified", errorCode: "keys_unverified" },
      "keycloak-tenant": { status: "failed", message: "Cannot read the tenant", errorCode: "internal" },
    }} />);
    expect(container.querySelector("#kc-keycloak-keys")).toHaveClass("pf-m-warning");
    expect(container.querySelector("#kc-keycloak-keys")).not.toHaveClass("pf-m-danger");
    expect(container.querySelector("#kc-keycloak-tenant")).toHaveClass("pf-m-danger");
  });

  it("gives the key commands and the confirmation only once the gateway was seen to drop the realm", () => {
    const base: KeycloakStatus = {
      ...fresh, recorded: true, connected: false, keysUnverified: ["rnu-kc:org-member"],
      setupPlan: [], setupWaits: true, cleanupPlan: ["Run Clean up again: it waits until the MaaS gateway no longer accepts the realm"],
    };
    renderSection({ ...base, keysCommands: "" });
    expect(screen.getByText(/a listing now would prove nothing/)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "I revoked them, finish clean-up" })).toHaveAttribute("aria-disabled", "true");
    expect(screen.getByRole("button", { name: "Run Clean up again" })).not.toHaveAttribute("aria-disabled", "true");
    cleanup();
    renderSection({ ...base, keysCommands: "oc port-forward -n redhat-ai-gateway-infra svc/maas-api 18443:8443" });
    expect(screen.getByRole("button", { name: "I revoked them, finish clean-up" })).not.toHaveAttribute("aria-disabled", "true");
    expect(screen.queryByText(/Caution:/)).toBeNull();
    cleanup();
    renderSection({ ...base, keysUnverified: ["rnu-kc-org-member"], keysCommands: "oc port-forward", keysCaution: "Caution: listing the keys of rnu-kc-org-member shows every key owned by that user name" });
    expect(screen.getByText(/Caution: listing the keys of rnu-kc-org-member/)).toBeInTheDocument();
    expect(screen.getByText(/revoke only keys you can attribute to the test user \(made after the realm was connected\)/)).toBeInTheDocument();
    // MaaS no longer accepts the realm: Clean up cannot revoke them any more.
    expect(screen.getByRole("button", { name: "Run Clean up again" })).toHaveAttribute("aria-disabled", "true");
  });

  it("takes what Set up waits for from the backend, and says it in the backend's words", () => {
    // The gateway still names the realm, which only the backend can tell: no keys to verify here.
    const why = "Clean up is not finished: it waits for the MaaS gateway to stop accepting the realm. Run Clean up again to finish it before you set up the test sign-in again.";
    renderSection({ ...fresh, recorded: true, setupWaits: true, setupBlockedReason: why });
    expect(screen.queryByRole("button", { name: "Finish setting up the test sign-in" })).toBeNull();
    expect(screen.getByText(why)).toBeInTheDocument();
  });

  it("the Set up dialog cannot start what the status says waits or has no plan", () => {
    expect(keycloakConfirm({ kind: "setup-keycloak" }, fresh)?.confirmDisabled).toBe(false);
    expect(keycloakConfirm({ kind: "setup-keycloak" }, { ...fresh, setupWaits: true, setupBlockedReason: "Clean up is not finished.", setupPlan: [] })?.confirmDisabled).toBe(true);
    expect(keycloakConfirm({ kind: "setup-keycloak" }, { ...fresh, setupBlockedReason: "MaaS's tenant is not Ready" })?.confirmDisabled).toBe(true);
    expect(keycloakConfirm({ kind: "setup-keycloak" }, { ...fresh, setupPlan: [] })?.confirmDisabled).toBe(true);
    // A pending create is recorded by Set up even with nothing else to do.
    expect(keycloakConfirm({ kind: "setup-keycloak" }, { ...connected, pending: "1 object" })?.confirmDisabled).toBe(false);
  });

  it("Set up to record a pending create is off with the reason while Set up waits", () => {
    const { setPending } = renderSection({ ...connected, pending: "1 object this tool created is not recorded yet (pending).", setupWaits: true, setupBlockedReason: "Clean up is not finished." });
    const link = screen.getByRole("button", { name: "Set up to record it" });
    expect(link).toHaveAttribute("aria-disabled", "true");
    fireEvent.click(link);
    expect(setPending).not.toHaveBeenCalled();
  });

  it("a retry after Keycloak and its database are gone warns of no data loss", () => {
    const gone: KeycloakStatus = { ...connected, connected: false, parts: [{ id: "operator", title: "Operator", state: "ready" }, { id: "database", title: "Database", state: "missing" }, { id: "keycloak", title: "Keycloak", state: "missing" }] };
    expect(keycloakConfirm({ kind: "teardown-keycloak" }, gone)?.dataLoss).toBeUndefined();
    const left: KeycloakStatus = { ...gone, parts: [...gone.parts.slice(0, 2), { id: "keycloak", title: "Keycloak", state: "ready" }] };
    expect(keycloakConfirm({ kind: "teardown-keycloak" }, left)?.dataLoss).toBeDefined();
  });

  it("shows with Clean up while something is owed, also when the tenant is not Ready; Set up only when it is", () => {
    expect(keycloakVisible(false, null)).toBe(false);
    expect(keycloakVisible(true, null)).toBe(true);
    expect(keycloakVisible(false, { ...fresh, tenantReady: false, staleMark: true })).toBe(true);
    expect(keycloakVisible(false, { ...fresh, tenantReady: false, pending: "1 object" })).toBe(true);
    expect(keycloakVisible(false, { ...fresh, tenantReady: false, recorded: true })).toBe(true);
    renderSection({ ...fresh, tenantReady: false, staleMark: true, gatewayNamesRealm: true });
    expect(screen.queryByRole("button", { name: "Set up the test sign-in" })).toBeNull();
    expect(screen.getByRole("button", { name: "Clean up the test sign-in" })).toBeInTheDocument();
    expect(screen.getByText("The MaaS gateway still accepts the realm")).toBeInTheDocument();
  });

  it("Clean up is offered once something is recorded", () => {
    const { setPending } = renderSection(connected);
    fireEvent.click(screen.getByRole("button", { name: "Clean up the test sign-in" }));
    expect(setPending).toHaveBeenCalledWith({ kind: "teardown-keycloak" });
  });

  it("confirmations and steps follow the backend's", () => {
    const setup = keycloakConfirm({ kind: "setup-keycloak" }, fresh);
    expect(setup?.changes).toHaveLength(2);
    const teardown = keycloakConfirm({ kind: "teardown-keycloak" }, connected);
    expect(teardown?.danger).toBe(true);
    // What Clean up removes comes before what stays, which is collapsed.
    expect(teardown?.changesIntro).toBe("Clean up does this, in order:");
    render(<>{teardown?.extra}</>);
    expect(screen.getByRole("button", { name: "What stays, and how to remove it by hand" })).toHaveAttribute("aria-expanded", "false");
    expect(keycloakSteps({ kind: "teardown-keycloak" }).map((s) => s.id)).toEqual(["keycloak-check", "keycloak-keys", "keycloak-tenant", "keycloak-tenant-secret", "keycloak-server"]);
    expect(keycloakSteps({ kind: "setup-keycloak" }).map((s) => s.id)).toEqual(["keycloak-check", "keycloak-operator", "keycloak-secrets", "keycloak-database", "keycloak-server", "keycloak-realm", "keycloak-tenant"]);
    expect(keycloakConfirm({ kind: "setup-observability" }, fresh)).toBeNull();
  });
});
