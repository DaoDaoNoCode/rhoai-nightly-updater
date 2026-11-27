import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { KeycloakStatus } from "../../types";
import * as api from "../../services/api";
import { KEYCLOAK_LABEL, KeycloakSection, keycloakConfirm, keycloakSteps, keycloakVisible } from "./KeycloakSection";

const users: KeycloakStatus["users"] = [
  { username: "rnu-kc-org-admin", kind: "org-admin", description: "In the test organization, with the role admins", passwordCommand: "oc get secret keycloak-realm-secrets -n rhoai-nightly-updater-keycloak -o jsonpath='{.data.password-org-admin}' | base64 -d; echo" },
  { username: "rnu-kc-org-member", kind: "org-member", description: "In the test organization, without a role", passwordCommand: "oc get secret keycloak-realm-secrets -n rhoai-nightly-updater-keycloak -o jsonpath='{.data.password-org-member}' | base64 -d; echo" },
  { username: "rnu-kc-no-org", kind: "no-org", description: "In no organization", passwordCommand: "oc get secret keycloak-realm-secrets -n rhoai-nightly-updater-keycloak -o jsonpath='{.data.password-no-org}' | base64 -d; echo" },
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
    expect(screen.queryByRole("button", { name: "Check rnu-kc-org-admin" })).toBeNull();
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
      user: "rnu-kc-no-org", ok: false, modelsStatus: 401, modelsMessage: "MaaS refused the token (401)",
      claims: [{ name: "iss", value: "https://x/realms/rnu-maas-test", want: "https://x/realms/rnu-maas-test", ok: true }, { name: "email_verified", value: "false", want: "true", ok: false }],
    });
    renderSection(connected);
    fireEvent.click(screen.getByRole("button", { name: "Check rnu-kc-no-org" }));
    // The result opens under the user's row; a failing claim shows the claims open.
    await waitFor(() => expect(screen.getByRole("grid", { name: "Token claims of rnu-kc-no-org" })).toBeInTheDocument());
    expect(check).toHaveBeenCalledWith("rnu-kc-no-org");
    expect(screen.getByText("Doesn't match")).toBeInTheDocument();
    expect(screen.getAllByText("Meets")).toHaveLength(1);
    expect(screen.getByText("Something is missing")).toBeInTheDocument();
    expect(screen.getByText(/MaaS refused the token \(401\)/)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Details" })).toHaveAttribute("aria-expanded", "true");
  });

  it("claims that all meet MaaS's needs stay collapsed; a claim not in the token reads Missing", async () => {
    vi.spyOn(api, "checkKeycloakUser").mockResolvedValueOnce({
      user: "rnu-kc-org-admin", ok: true, modelsStatus: 200, modelsMessage: "MaaS accepted the token",
      claims: [{ name: "iss", value: "https://x/realms/rnu-maas-test", want: "https://x/realms/rnu-maas-test", ok: true }],
    }).mockResolvedValueOnce({
      user: "rnu-kc-org-member", ok: false, modelsStatus: 0,
      claims: [{ name: "org_id", value: "(absent)", want: "a lowercase UUID", ok: false }],
    });
    renderSection(connected);
    fireEvent.click(screen.getByRole("button", { name: "Check rnu-kc-org-admin" }));
    await waitFor(() => expect(screen.getByText("Can sign in")).toBeInTheDocument());
    expect(screen.getByRole("button", { name: "All 1 token claims meet MaaS's needs" })).toHaveAttribute("aria-expanded", "false");
    fireEvent.click(screen.getByRole("button", { name: "Check rnu-kc-org-member" }));
    await waitFor(() => expect(screen.getByText("Missing")).toBeInTheDocument());
  });

  it("Show password reads it into the user's row on request and Hide drops it", async () => {
    const read = vi.spyOn(api, "getKeycloakPassword").mockResolvedValue({ user: "rnu-kc-org-admin", password: "s3cret-value", command: "oc get secret" });
    renderSection(connected);
    expect(read).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole("button", { name: "Show the password of rnu-kc-org-admin" }));
    await waitFor(() => expect(screen.getByText("s3cret-value")).toBeInTheDocument());
    fireEvent.click(screen.getByRole("button", { name: "Hide the password of rnu-kc-org-admin" }));
    expect(screen.queryByText("s3cret-value")).toBeNull();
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
    expect(code).toContain("# rnu-kc-org-member\noc get secret keycloak-realm-secrets -n rhoai-nightly-updater-keycloak -o jsonpath='{.data.password-org-member}'");
    expect(code).toContain("{.data.password-no-org}");
  });

  it("keys that Clean up could not verify: first, with only the ways to finish the clean-up", () => {
    // As the backend reports it after a Clean up with Keycloak stopped: recorded, the parts missing, no Set up planned.
    const unverified: KeycloakStatus = {
      ...fresh, recorded: true, keysUnverified: ["rnu-kc-org-member"], keysCommands: "oc port-forward -n redhat-ai-gateway-infra svc/maas-api 18443:8443",
      setupPlan: [], setupBlockedReason: "Clean up is not finished. Finish it before you set up the test sign-in again.", cleanupPlan: ["Try again to revoke the MaaS API keys of rnu-kc-org-member"],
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

  it("never offers to finish setting up while a Clean up is not finished, even if a Set up plan comes", () => {
    renderSection({ ...fresh, recorded: true, keysUnverified: ["rnu-kc-org-member"] });
    expect(screen.queryByRole("button", { name: "Finish setting up the test sign-in" })).toBeNull();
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
