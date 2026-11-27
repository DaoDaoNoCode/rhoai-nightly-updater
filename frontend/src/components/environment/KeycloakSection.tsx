import React, { useCallback, useEffect, useState } from "react";
import { ActionList, ActionListItem, Alert, AlertActionLink, Button, Content, Label, Stack, StackItem } from "@patternfly/react-core";
import { Table, Tbody, Td, Th, Thead, Tr } from "@patternfly/react-table";
import type { KeycloakCheck, KeycloakPart, KeycloakPassword, KeycloakStatus } from "../../types";
import { checkKeycloakUser, getKeycloak, getKeycloakPassword, toApiError } from "../../services/api";
import { usePolling } from "../../hooks/usePolling";
import { useLatestRequest } from "../../hooks/useLatestRequest";
import { IDLE_REFRESH_MS, RESOURCE_SETTLE_MAX_MS } from "../../constants";
import { type ConfirmSpec, type KeycloakPending, type Pending, WarningAlert } from "./resourceRow";
import { CreatesList, FeatureSection, PartItem, PartList, PrimaryAction, TabSection } from "./FeatureLayout";
import { CopyableCode } from "./UseIt";
import { LoadFailed, PartsSkeleton } from "./Loading";
import type { EnvStatus } from "./resourceStatus";

/** How often the test sign-in is read again while a part settles. */
export const KEYCLOAK_POLL_MS = 5_000;

/** The owner's label: what this is, and what it is not. */
export const KEYCLOAK_LABEL = "Test identity provider, not a supported production setup";

/** What the keys a test user makes bind to (no test organization subscriptions in this version). */
export const KEYCLOAK_ORG_GAP =
  "MaaS API keys a test user makes bind to the catch-all subscription with organization null, also for the organization's users: this tool sets up no MaaSSubscription or MaaSAuthPolicy for the test organization. RUNBOOK.md, \"Test sign-in (Keycloak)\", has the manual steps.";

export function keycloakSettling(k: KeycloakStatus | null): boolean {
  return !!k && (k.parts.some((p) => p.state === "waiting") || !!k.gatewayNamesRealm);
}

/** What Clean up still owes: something recorded, pending, a stale mark, or keys not verified. */
export function keycloakOwes(k: KeycloakStatus | null): boolean {
  return !!k && (k.recorded || !!k.pending || !!k.staleMark || (k.keysUnverified ?? []).length > 0);
}

/**
 * The section shows once MaaS's tenant is Ready (Set up), and whenever
 * Clean up still owes something, also when the tenant is not Ready.
 */
export function keycloakVisible(tenantReady: boolean, k: KeycloakStatus | null): boolean {
  return tenantReady || keycloakOwes(k);
}

/**
 * GET /api/resources/maas/keycloak, read again when refreshKey changes,
 * every few seconds while a part settles, else every IDLE_REFRESH_MS.
 */
export function useKeycloakStatus(refreshKey: number, busy: boolean, enabled = true) {
  const [data, setData] = useState<KeycloakStatus | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [pollRound, setPollRound] = useState(0);
  const latest = useLatestRequest();
  const fetchNow = useCallback(async () => {
    if (!enabled) return;
    const ticket = latest.start();
    try {
      const k = await getKeycloak(ticket.signal);
      if (!ticket.isLatest()) return;
      setData(k);
      setError(null);
    } catch (e) {
      if (!ticket.isLatest()) return;
      setError(toApiError(e, "Cannot read the test sign-in").message);
    }
  }, [enabled, latest]);
  useEffect(() => {
    setPollRound((n) => n + 1);
    void fetchNow();
  }, [fetchNow, refreshKey]);
  const settling = busy || keycloakSettling(data);
  usePolling(fetchNow, {
    enabled,
    restartKey: `${pollRound}|${settling}`,
    delay: ({ elapsedMs }) => (settling && elapsedMs < RESOURCE_SETTLE_MAX_MS ? KEYCLOAK_POLL_MS : IDLE_REFRESH_MS),
  });
  return { data, error, reload: fetchNow };
}

const partStatus = (p: KeycloakPart): EnvStatus => {
  switch (p.state) {
    case "ready":
      return "ready";
    case "waiting":
      return "setting-up";
    case "missing":
      return "not-set-up";
    case "problem":
      return "needs-attention";
    case "unknown":
      return "unknown";
  }
};

/** One test user's check result: each claim next to what MaaS requires, then the models call. */
const CheckResult: React.FC<{ c: KeycloakCheck }> = ({ c }) => (
  <Stack hasGutter>
    {c.tokenProblem ? (
      <Alert variant="danger" isInline component="p" title={`No token for ${c.user}`}>{c.tokenProblem}</Alert>
    ) : (
      <Alert variant={c.ok ? "success" : "warning"} isInline component="p" title={c.ok ? `${c.user} can sign in to MaaS` : `${c.user}: something MaaS needs is missing`}>
        {c.modelsMessage ?? ""}{c.modelsStatus ? ` (HTTP ${c.modelsStatus})` : ""}
      </Alert>
    )}
    {c.claims.length > 0 && (
      <Table aria-label={`Token claims of ${c.user}`} variant="compact">
        <Thead><Tr><Th>Claim</Th><Th>In the token</Th><Th>MaaS needs</Th><Th modifier="nowrap">Result</Th></Tr></Thead>
        <Tbody>
          {c.claims.map((cl) => (
            <Tr key={cl.name}>
              <Td dataLabel="Claim"><code>{cl.name}</code></Td>
              <Td dataLabel="In the token">{cl.value}</Td>
              <Td dataLabel="MaaS needs">{cl.want}</Td>
              <Td dataLabel="Result">{cl.ok ? <Label color="green" isCompact>Meets it</Label> : <Label color="red" isCompact>Does not</Label>}</Td>
            </Tr>
          ))}
        </Tbody>
      </Table>
    )}
  </Stack>
);

/** The realm's test users, each with Check and Show password (fetched only on request, gone when hidden). */
const TestUsers: React.FC<{ k: KeycloakStatus }> = ({ k }) => {
  const [checks, setChecks] = useState<Record<string, KeycloakCheck>>({});
  const [passwords, setPasswords] = useState<Record<string, KeycloakPassword>>({});
  const [busy, setBusy] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const ready = k.connected;
  const run = async (key: string, fn: () => Promise<void>) => {
    setBusy(key);
    setError(null);
    try {
      await fn();
    } catch (e) {
      setError(toApiError(e, "The request failed").message);
    } finally {
      setBusy(null);
    }
  };
  return (
    <Stack hasGutter>
      <Table aria-label="Test users" variant="compact">
        <Thead><Tr><Th>User</Th><Th>In the realm</Th><Th screenReaderText="Actions" /></Tr></Thead>
        <Tbody>
          {k.users.map((u) => (
            <Tr key={u.username}>
              <Td dataLabel="User"><code>{u.username}</code></Td>
              <Td dataLabel="In the realm">{u.description}</Td>
              <Td dataLabel="Actions" isActionCell>
                <ActionList isIconList={false}>
                  <ActionListItem>
                    <Button variant="secondary" size="sm" isDisabled={!ready || busy !== null} isLoading={busy === `check-${u.username}`}
                      onClick={() => void run(`check-${u.username}`, async () => { const c = await checkKeycloakUser(u.username); setChecks((m) => ({ ...m, [u.username]: c })); })}>
                      Check
                    </Button>
                  </ActionListItem>
                  <ActionListItem>
                    {passwords[u.username] ? (
                      <Button variant="link" size="sm" onClick={() => setPasswords(({ [u.username]: _gone, ...rest }) => rest)}>Hide password</Button>
                    ) : (
                      <Button variant="link" size="sm" isDisabled={!ready || busy !== null} isLoading={busy === `pw-${u.username}`}
                        onClick={() => void run(`pw-${u.username}`, async () => { const p = await getKeycloakPassword(u.username); setPasswords((m) => ({ ...m, [u.username]: p })); })}>
                        Show password
                      </Button>
                    )}
                  </ActionListItem>
                </ActionList>
              </Td>
            </Tr>
          ))}
        </Tbody>
      </Table>
      {error && <Alert variant="danger" isInline component="p" title="The request failed">{error}</Alert>}
      {Object.values(passwords).map((p) => (
        <Stack key={p.user}>
          <Content component="p">Password of <code>{p.user}</code> (Hide password drops it from the page):</Content>
          <CopyableCode id={`keycloak-password-${p.user}`} label={`the password of ${p.user}`} code={p.password} />
        </Stack>
      ))}
      {Object.values(checks).map((c) => <CheckResult key={c.user} c={c} />)}
      <FeatureSection title="Read a password from the CLI instead">
        <CopyableCode id="keycloak-password-command" label="the commands" code={k.users.map((u) => `# ${u.username}\n${u.passwordCommand}`).join("\n")} />
      </FeatureSection>
    </Stack>
  );
};

export interface KeycloakSectionProps {
  keycloak: KeycloakStatus | null;
  keycloakError: string | null;
  onRetry: () => void;
  baseReason: string | null;
  readOnly: boolean;
  setPending: (p: Pending) => void;
}

/**
 * The MaaS tab's "Test sign-in (Keycloak)", for cluster-admins once MaaS's
 * tenant is Ready: a Red Hat build of Keycloak as a test identity provider
 * for MaaS's external OIDC sign-in (a MaaS Tech Preview).
 */
export const KeycloakSection: React.FC<KeycloakSectionProps> = ({ keycloak: k, keycloakError, onRetry, baseReason, readOnly, setPending }) => {
  if (readOnly) return null;
  return (
    <TabSection title="Test sign-in (Keycloak)" id="maas-keycloak">
      <Content component="p">
        <Label color="orange" isCompact>{KEYCLOAK_LABEL}</Label>{" "}
        A Red Hat build of Keycloak with three test users, connected to MaaS&apos;s external OIDC sign-in (a Tech Preview of MaaS).
        It changes sign-in for the whole tenant: every MaaS user can then also sign in with these test users. OpenShift sign-in and API keys keep working.
      </Content>
      {k && keycloakError && (
        <Alert variant="warning" isInline component="p" title="The test sign-in may be out of date" actionLinks={<AlertActionLink onClick={onRetry}>Try again</AlertActionLink>}>
          The parts below are from the last successful read. {keycloakError}
        </Alert>
      )}
      {k?.warning && <WarningAlert text={k.warning} />}
      {k?.readProblem && <Alert variant="warning" isInline component="p" title="Some parts could not be read">{k.readProblem}</Alert>}
      {k?.pending && (
        <Content component="p">
          {k.pending}{" "}
          <Button variant="link" isInline isDisabled={!!baseReason} onClick={() => setPending({ kind: "setup-keycloak" })}>Set up to record it</Button>
        </Content>
      )}
      {k ? (
        <PartList aria-label="What the test sign-in needs">
          {k.parts.map((p) => (
            <PartItem key={p.id} id={`keycloak-${p.id}`} title={p.title} scope={p.id === "tenant" ? "Shared by every MaaS user" : `In ${k.namespace}`} unmanaged={false} status={partStatus(p)}>
              {p.message && <Content component="p">{p.message}</Content>}
            </PartItem>
          ))}
        </PartList>
      ) : keycloakError ? <LoadFailed title="Cannot read the test sign-in" error={keycloakError} onRetry={onRetry} />
        : <PartsSkeleton aria-label="What the test sign-in needs" what="what the test sign-in needs" count={5} />}
      {k?.gatewayNamesRealm && (
        <Alert variant="info" isInline component="p" title="The MaaS gateway still accepts the realm">
          The tenant no longer names the realm, but maas-controller has not updated the gateway&apos;s AuthPolicy yet. Clean up waits for it before it deletes Keycloak.
        </Alert>
      )}
      {k && (k.keysUnverified ?? []).length > 0 && (
        <Alert variant="warning" isInline component="div" title="Test users' MaaS API keys may still work">
          <Content component="p">
            Clean up could not verify that the keys of {(k.keysUnverified ?? []).join(", ")} are revoked, and keys outlive the realm. Revoke them with these commands:
            they reach maas-api through a port-forward, never through the MaaS gateway, and send no token.
          </Content>
          {k.keysCommands && <CopyableCode id="keycloak-keys-commands" label="the commands" code={k.keysCommands} />}
          {!readOnly && (
            <Button variant="link" isInline isDisabled={!!baseReason} onClick={() => setPending({ kind: "teardown-keycloak", confirmKeysRevoked: true })}>I revoked them: forget them and clean up</Button>
          )}
        </Alert>
      )}
      {k && k.tenantReady && k.setupPlan.length > 0 && (
        <PrimaryAction label={k.recorded ? "Finish setting up the test sign-in" : "Set up the test sign-in"} variant="secondary" onClick={() => setPending({ kind: "setup-keycloak" })}
          reason={baseReason ?? k.setupBlockedReason ?? null} />
      )}
      {/* The users, Check and Show password only while the realm is connected. */}
      {k && k.connected && <TestUsers k={k} />}
      {k && k.connected && <Content component="p">{KEYCLOAK_ORG_GAP}</Content>}
      <FeatureSection title="What this creates">
        <CreatesList items={[
          <>Namespace <code>{k?.namespace ?? "rhoai-nightly-updater-keycloak"}</code> with the Red Hat build of Keycloak operator from <code>redhat-operators</code> (the catalog&apos;s default channel). Both stay after Clean up, like this tool&apos;s other prerequisite operators</>,
          <>PostgreSQL 16 (RHOAI&apos;s own image) as a StatefulSet with a 2Gi volume, Keycloak with a host name the operator picks under the apps domain, and realm <code>rnu-maas-test</code> with client <code>{k?.clientId ?? "rnu-maas-test"}</code> and the three test users. Passwords and the client secret are generated into a Secret; nothing shows them until you ask</>,
          <>A copy of the client secret in the tenant namespace, and the tenant&apos;s <code>spec.oidc</code> with this tool&apos;s mark (one merge patch). Set up refuses when someone else set <code>spec.oidc</code></>,
        ]} />
      </FeatureSection>
      {keycloakOwes(k) && (
        <PrimaryAction label="Clean up the test sign-in" variant="secondary" isDanger onClick={() => setPending({ kind: "teardown-keycloak" })} reason={baseReason} />
      )}
    </TabSection>
  );
};

/** The steps of a test sign-in operation, in its order (pkg/cluster serving RunKeycloak). */
export function keycloakSteps(p: KeycloakPending): { id: string; title: string }[] {
  if (p.kind === "teardown-keycloak") {
    return [
      { id: "keycloak-check", title: "Check what this tool's Set up created" },
      { id: "keycloak-keys", title: "Revoke the test users' MaaS API keys" },
      { id: "keycloak-tenant", title: "Remove the realm from MaaS's tenant" },
      { id: "keycloak-tenant-secret", title: "Delete the client secret's copy" },
      { id: "keycloak-server", title: "Delete Keycloak, its database and the Secrets" },
    ];
  }
  return [
    { id: "keycloak-check", title: "Check MaaS's tenant" },
    { id: "keycloak-operator", title: "Red Hat build of Keycloak operator" },
    { id: "keycloak-secrets", title: "Generated passwords and client secret" },
    { id: "keycloak-database", title: "PostgreSQL for Keycloak" },
    { id: "keycloak-server", title: "Keycloak" },
    { id: "keycloak-realm", title: "Realm with the test users" },
    { id: "keycloak-tenant", title: "Connect MaaS's tenant" },
  ];
}

/** The confirmation of a test sign-in change. */
export function keycloakConfirm(p: Pending, k: KeycloakStatus | null): ConfirmSpec | null {
  if (p.kind === "teardown-keycloak" && p.confirmKeysRevoked) {
    return {
      title: "Forget the unverified keys and clean up?",
      confirm: "Forget and clean up",
      danger: true,
      titleIcon: "warning",
      summary: <>Only after you revoked the MaaS API keys of {(k?.keysUnverified ?? []).join(", ")} with the commands shown: this tool then stops reporting them, and Clean up removes what is left.</>,
      changes: (k?.cleanupPlan ?? []).map((line) => <>{line}</>),
      changesOpen: true,
      runTitle: "Clean up the test sign-in",
    };
  }
  if (p.kind === "setup-keycloak") {
    return {
      title: "Set up the test sign-in (Keycloak)",
      confirm: "Set up",
      titleIcon: "warning",
      summary: <>{KEYCLOAK_LABEL}. Changes sign-in for the whole MaaS tenant: every MaaS user can then also sign in with the realm&apos;s test users. OpenShift sign-in and API keys keep working.</>,
      changes: (k?.setupPlan ?? []).map((line) => <>{line}</>),
      changesOpen: true,
      runTitle: "Set up the test sign-in",
    };
  }
  if (p.kind === "teardown-keycloak") {
    return {
      title: "Clean up the test sign-in?",
      confirm: "Clean up",
      danger: true,
      titleIcon: "danger",
      summary: <>Revokes the test users&apos; MaaS API keys with their own tokens first (keys keep working after the realm is gone), then removes the realm from the tenant and deletes what Set up created.</>,
      changes: (k?.cleanupPlan ?? []).map((line) => <>{line}</>),
      changesOpen: true,
      dataLoss: <>Deletes the realm, its users and the database volume. They cannot be brought back.</>,
      extra: (
        <Stack hasGutter>
          <StackItem><Content component="p">Kept: {(k?.cleanupKept ?? []).join(". ")}.</Content></StackItem>
          {k?.cleanupCommands && <StackItem><CopyableCode id="keycloak-cleanup-commands" label="the commands that remove them by hand" code={k.cleanupCommands} /></StackItem>}
        </Stack>
      ),
      runTitle: "Clean up the test sign-in",
    };
  }
  return null;
}
