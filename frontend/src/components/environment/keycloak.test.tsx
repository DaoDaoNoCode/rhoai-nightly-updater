import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { KeycloakStatus } from "../../types";
import * as api from "../../services/api";
import { KEYCLOAK_LABEL, KeycloakSection, keycloakConfirm, keycloakSteps } from "./KeycloakSection";

const users: KeycloakStatus["users"] = [
  { username: "rnu-kc-org-admin", kind: "org-admin", description: "In the test organization, with the role admins" },
  { username: "rnu-kc-org-member", kind: "org-member", description: "In the test organization, without a role" },
  { username: "rnu-kc-no-org", kind: "no-org", description: "In no organization" },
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
    fireEvent.click(screen.getByRole("button", { name: "Set up the test sign-in" }));
    expect(setPending).toHaveBeenCalledWith({ kind: "setup-keycloak" });
    expect(screen.queryByRole("button", { name: "Clean up the test sign-in" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Check" })).toBeNull();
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
    fireEvent.click(screen.getAllByRole("button", { name: "Check" })[2]);
    await waitFor(() => expect(screen.getByRole("grid", { name: "Token claims of rnu-kc-no-org" })).toBeInTheDocument());
    expect(check).toHaveBeenCalledWith("rnu-kc-no-org");
    expect(screen.getByText("Does not")).toBeInTheDocument();
    expect(screen.getByText(/MaaS refused the token \(401\)/)).toBeInTheDocument();
  });

  it("Show password reads it on request and Hide drops it", async () => {
    const read = vi.spyOn(api, "getKeycloakPassword").mockResolvedValue({ user: "rnu-kc-org-admin", password: "s3cret-value", command: "oc get secret" });
    renderSection(connected);
    expect(read).not.toHaveBeenCalled();
    fireEvent.click(screen.getAllByRole("button", { name: "Show password" })[0]);
    await waitFor(() => expect(screen.getByText("s3cret-value")).toBeInTheDocument());
    fireEvent.click(screen.getByRole("button", { name: "Hide password" }));
    expect(screen.queryByText("s3cret-value")).toBeNull();
  });

  it("a pending create says so and offers Set up to record it", () => {
    const { setPending } = renderSection({ ...connected, pending: "1 object this tool created is not recorded yet (pending)." });
    expect(screen.getByText(/not recorded yet \(pending\)/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Set up to record it" }));
    expect(setPending).toHaveBeenCalledWith({ kind: "setup-keycloak" });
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
    expect(keycloakSteps({ kind: "teardown-keycloak" }).map((s) => s.id)).toEqual(["keycloak-check", "keycloak-keys", "keycloak-tenant", "keycloak-tenant-secret", "keycloak-server"]);
    expect(keycloakSteps({ kind: "setup-keycloak" }).map((s) => s.id)).toEqual(["keycloak-check", "keycloak-operator", "keycloak-secrets", "keycloak-database", "keycloak-server", "keycloak-realm", "keycloak-tenant"]);
    expect(keycloakConfirm({ kind: "setup-observability" }, fresh)).toBeNull();
  });
});
