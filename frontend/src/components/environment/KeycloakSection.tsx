import React, { useCallback, useEffect, useRef, useState } from "react";
import {
  Alert,
  AlertActionLink,
  Button,
  ClipboardCopy,
  Content,
  DescriptionList,
  DescriptionListDescription,
  DescriptionListGroup,
  DescriptionListTerm,
  EmptyState,
  EmptyStateBody,
  EmptyStateFooter,
  EmptyStateVariant,
  ExpandableSection,
  Flex,
  FlexItem,
  HelperText,
  HelperTextItem,
  Stack,
  StackItem,
  Title,
} from "@patternfly/react-core";
import { ExpandableRowContent, Table, Tbody, Td, Th, Thead, Tr } from "@patternfly/react-table";
import type { KeycloakCheck, KeycloakPart, KeycloakPassword, KeycloakStatus } from "../../types";
import { checkKeycloakUser, getKeycloak, getKeycloakPassword, toApiError } from "../../services/api";
import { usePolling } from "../../hooks/usePolling";
import { useLatestRequest } from "../../hooks/useLatestRequest";
import { IDLE_REFRESH_MS, RESOURCE_SETTLE_MAX_MS } from "../../constants";
import { type ConfirmSpec, type KeycloakPending, type Pending, WarningAlert } from "./resourceRow";
import { CreatesList, FeatureSection, PartItem, PartList, PrimaryAction } from "./FeatureLayout";
import { CopyableCode } from "./UseIt";
import { LoadFailed, PartsSkeleton } from "./Loading";
import type { EnvStatus } from "./resourceStatus";
import { StatusLabel } from "../StatusLabel";
import { TooltipButton } from "../TooltipButton";
import { DocLink } from "../DocLink";

/** How often the test sign-in is read again while a part settles. */
export const KEYCLOAK_POLL_MS = 5_000;

/** The owner's label: what this is, and what it is not. */
export const KEYCLOAK_LABEL = "Test identity provider, not a supported production setup";

/** What the keys a test user makes bind to (no test organization subscriptions in this version). */
export const KEYCLOAK_ORG_GAP =
  "MaaS API keys a test user makes bind to the catch-all subscription with organization null, also for the organization's users: this tool sets up no MaaSSubscription or MaaSAuthPolicy for the test organization.";

/** The RUNBOOK section with the manual steps for test organization subscriptions. */
export const KEYCLOAK_RUNBOOK_ANCHOR = "1041-test-sign-in-keycloak";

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

/** A claim's result: it meets MaaS's need, is missing from the token, or holds another value. */
const ClaimResult: React.FC<{ value: string; ok: boolean }> = ({ value, ok }) => {
  if (ok) return <StatusLabel status="success">Meets</StatusLabel>;
  return <StatusLabel status="danger">{value === "" || value === "(absent)" ? "Missing" : "Doesn't match"}</StatusLabel>;
};

/** A test user's check in the users table: whether MaaS accepts the user's token. */
const checkLabel = (c: KeycloakCheck | undefined) => {
  if (!c) return <StatusLabel status="neutral">Not checked</StatusLabel>;
  if (c.tokenProblem) return <StatusLabel status="danger">No token</StatusLabel>;
  return c.ok ? <StatusLabel status="success">Can sign in</StatusLabel> : <StatusLabel status="warning">Something is missing</StatusLabel>;
};

/**
 * One test user's check result, in the user's expanded row: the outcome,
 * then each claim next to what MaaS requires. Claims that all meet MaaS's
 * needs stay collapsed; a failing one opens them.
 */
const CheckResult: React.FC<{ c: KeycloakCheck }> = ({ c }) => {
  const passing = c.claims.length > 0 && c.claims.every((cl) => cl.ok);
  const [claimsOpen, setClaimsOpen] = useState(!passing);
  const claims = (
    <Table aria-label={`Token claims of ${c.user}`} variant="compact">
      <Thead><Tr><Th>Claim</Th><Th>In the token</Th><Th>MaaS needs</Th><Th modifier="nowrap">Result</Th></Tr></Thead>
      <Tbody>
        {c.claims.map((cl) => (
          <Tr key={cl.name}>
            <Td dataLabel="Claim"><code>{cl.name}</code></Td>
            <Td dataLabel="In the token" modifier="breakWord">{cl.value}</Td>
            <Td dataLabel="MaaS needs" modifier="breakWord">{cl.want}</Td>
            <Td dataLabel="Result"><ClaimResult value={cl.value} ok={cl.ok} /></Td>
          </Tr>
        ))}
      </Tbody>
    </Table>
  );
  return (
    <Stack hasGutter>
      <StackItem>
        {c.tokenProblem ? (
          <Alert variant="danger" isInline isPlain component="p" title={`Keycloak gave ${c.user} no token`}>{c.tokenProblem}</Alert>
        ) : (
          <Alert variant={c.ok ? "success" : "warning"} isInline isPlain component="p" title={c.ok ? `${c.user} can sign in to MaaS` : `${c.user}: something MaaS needs is missing`}>
            {c.modelsMessage ?? ""}{c.modelsStatus ? ` (HTTP ${c.modelsStatus})` : ""}
          </Alert>
        )}
      </StackItem>
      {c.claims.length > 0 && (
        <StackItem>
          {passing ? (
            <ExpandableSection toggleText={`All ${c.claims.length} token claims meet MaaS's needs`} isExpanded={claimsOpen} onToggle={(_e, v) => setClaimsOpen(v)} isIndented>
              {claims}
            </ExpandableSection>
          ) : claims}
        </StackItem>
      )}
    </Stack>
  );
};

/**
 * The realm's test users: each row has its password (read only on request,
 * gone when hidden) and Check, whose result opens under the row.
 */
const TestUsers: React.FC<{ k: KeycloakStatus; revealAllowed: boolean }> = ({ k, revealAllowed }) => {
  const [checks, setChecks] = useState<Record<string, KeycloakCheck>>({});
  const [passwords, setPasswords] = useState<Record<string, KeycloakPassword>>({});
  const [expanded, setExpanded] = useState<Record<string, boolean>>({});
  const [busy, setBusy] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const ready = k.connected && revealAllowed;
  // Shown passwords leave the page as soon as revealing is no longer right (a
  // clean-up or another change starts, the status is stale or the realm is
  // gone); an answer that arrives after that is dropped (the epoch moved on).
  const epoch = useRef(0);
  useEffect(() => {
    if (ready) return;
    epoch.current += 1;
    setPasswords({});
  }, [ready]);
  useEffect(() => () => { epoch.current += 1; }, []);
  const reveal = (user: string) => {
    const asked = epoch.current;
    return run(`pw-${user}`, async () => {
      const pw = await getKeycloakPassword(user);
      if (epoch.current === asked) setPasswords((m) => ({ ...m, [user]: pw }));
    });
  };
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
      <StackItem>
        <Title headingLevel="h4" size="md">Test users</Title>
      </StackItem>
      <StackItem>
        <Table aria-label="Test users" variant="compact">
          <Thead>
            <Tr>
              <Th screenReaderText="Check result" />
              <Th>User</Th>
              <Th>In the realm</Th>
              <Th width={25}>Password</Th>
              <Th modifier="nowrap">MaaS sign-in</Th>
              <Th screenReaderText="Actions" />
            </Tr>
          </Thead>
          {k.users.map((u, rowIndex) => {
            const c = checks[u.username];
            const p = passwords[u.username];
            const open = !!c && !!expanded[u.username];
            return (
              <Tbody key={u.username} isExpanded={open}>
                <Tr>
                  <Td expand={c ? { rowIndex, isExpanded: open, expandId: `keycloak-user-${u.username}`, onToggle: () => setExpanded((m) => ({ ...m, [u.username]: !m[u.username] })) } : undefined} />
                  <Td dataLabel="User" modifier="nowrap"><code>{u.username}</code></Td>
                  <Td dataLabel="In the realm">{u.description}</Td>
                  <Td dataLabel="Password" modifier="nowrap">
                    {p ? (
                      <Flex gap={{ default: "gapSm" }} alignItems={{ default: "alignItemsCenter" }} flexWrap={{ default: "nowrap" }}>
                        {/* A generated password is long: shortened in the middle here; Copy takes all of it. */}
                        <FlexItem flex={{ default: "flexNone" }}>
                          <ClipboardCopy isReadOnly isCode truncation={{ maxCharsDisplayed: 20, position: "middle", tooltipProps: { trigger: "manual", isVisible: false } }} hoverTip={`Copy the password of ${u.username}`} clickTip="Copied" variant="inline-compact">{p.password}</ClipboardCopy>
                        </FlexItem>
                        <FlexItem>
                          <Button variant="link" isInline aria-label={`Hide the password of ${u.username}`} onClick={() => setPasswords(({ [u.username]: _gone, ...rest }) => rest)}>Hide</Button>
                        </FlexItem>
                      </Flex>
                    ) : (
                      <Button variant="link" isInline aria-label={`Show the password of ${u.username}`} isDisabled={!ready || busy !== null} isLoading={busy === `pw-${u.username}`}
                        onClick={() => void reveal(u.username)}>
                        Show
                      </Button>
                    )}
                  </Td>
                  <Td dataLabel="MaaS sign-in">{checkLabel(c)}</Td>
                  <Td isActionCell>
                    <Button variant="secondary" size="sm" aria-label={`Check ${u.username}`} isDisabled={!ready || busy !== null} isLoading={busy === `check-${u.username}`}
                      onClick={() => void run(`check-${u.username}`, async () => {
                        const res = await checkKeycloakUser(u.username);
                        setChecks((m) => ({ ...m, [u.username]: res }));
                        setExpanded((m) => ({ ...m, [u.username]: true }));
                      })}>
                      Check
                    </Button>
                  </Td>
                </Tr>
                {c && (
                  <Tr isExpanded={open}>
                    <Td colSpan={6}>
                      <ExpandableRowContent><CheckResult key={`${c.user}-${c.ok}`} c={c} /></ExpandableRowContent>
                    </Td>
                  </Tr>
                )}
              </Tbody>
            );
          })}
        </Table>
      </StackItem>
      <StackItem>
        <HelperText>
          <HelperTextItem>Check signs the user in to Keycloak and calls MaaS&apos;s model list with that token. A shown password is read when you ask for it and leaves the page when you hide it.</HelperTextItem>
        </HelperText>
      </StackItem>
      {error && <StackItem><Alert variant="danger" isInline component="p" title="The request failed">{error}</Alert></StackItem>}
      <StackItem>
        <FeatureSection title="Read a password from the CLI instead">
          <CopyableCode id="keycloak-password-command" label="the commands" code={k.users.map((u) => `# ${u.username}\n${u.passwordCommand}`).join("\n")} />
        </FeatureSection>
      </StackItem>
    </Stack>
  );
};

/** The test sign-in once it is connected: where it signs in, and its parts below. */
const ConnectedSummary: React.FC<{ k: KeycloakStatus }> = ({ k }) => (
  <DescriptionList isHorizontal isCompact aria-label="The test sign-in">
    {k.issuer && (
      <DescriptionListGroup>
        <DescriptionListTerm>Issuer</DescriptionListTerm>
        <DescriptionListDescription>
          <ClipboardCopy isReadOnly hoverTip="Copy the issuer URL" clickTip="Copied" variant="inline-compact">{k.issuer}</ClipboardCopy>
        </DescriptionListDescription>
      </DescriptionListGroup>
    )}
    {k.clientId && (
      <DescriptionListGroup>
        <DescriptionListTerm>Client</DescriptionListTerm>
        <DescriptionListDescription><code>{k.clientId}</code></DescriptionListDescription>
      </DescriptionListGroup>
    )}
    <DescriptionListGroup>
      <DescriptionListTerm>Namespace</DescriptionListTerm>
      <DescriptionListDescription><code>{k.namespace}</code></DescriptionListDescription>
    </DescriptionListGroup>
    <DescriptionListGroup>
      <DescriptionListTerm>Test users</DescriptionListTerm>
      <DescriptionListDescription>{k.users.length}</DescriptionListDescription>
    </DescriptionListGroup>
  </DescriptionList>
);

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
 * for MaaS's external OIDC sign-in (a MaaS Tech Preview). What needs the
 * admin now (keys a Clean up could not verify) comes first; a sign-in that
 * is not set up is an empty state with its one action; a connected one is
 * a summary, its users and its parts.
 */
export const KeycloakSection: React.FC<KeycloakSectionProps> = ({ keycloak: k, keycloakError, onRetry, baseReason, readOnly, setPending }) => {
  const [partsOpen, setPartsOpen] = useState(false);
  if (readOnly) return null;
  const unverified = k?.keysUnverified ?? [];
  // What Set up waits for comes from the backend (setupWaits), which refuses Set up then too.
  const waits = !!k?.setupWaits;
  const parts = k?.parts ?? [];
  const readyParts = parts.filter((p) => p.state === "ready").length;
  const troubled = parts.some((p) => p.state === "problem" || p.state === "waiting" || p.state === "unknown");
  // Not set up: nothing recorded, nothing connected, no part in trouble (the operator may stay after a Clean up).
  const notSetUp = !!k && !k.recorded && !k.connected && !troubled && !k.pending && !k.staleMark;
  // A half-done Set up or a part in trouble shows its parts open; otherwise they wait behind a toggle.
  const showPartsOpen = !!k && (troubled || (k.recorded && !k.connected && !waits));
  const offerSetup = !!k && k.tenantReady && k.setupPlan.length > 0 && !waits;
  const setupReason = baseReason ?? k?.setupBlockedReason ?? null;
  const partList = k && (
    <PartList aria-label="What the test sign-in needs">
      {parts.map((p) => (
        <PartItem key={p.id} id={`keycloak-${p.id}`} headingLevel="h4" title={p.title} scope={p.id === "tenant" ? "Shared by every MaaS user" : `In ${k.namespace}`} unmanaged={false} status={partStatus(p)}>
          {p.message && <Content component="p">{p.message}</Content>}
        </PartItem>
      ))}
    </PartList>
  );
  return (
    <section aria-labelledby="maas-keycloak">
      <Stack hasGutter>
        <StackItem>
          <Flex gap={{ default: "gapMd" }} alignItems={{ default: "alignItemsCenter" }}>
            <FlexItem><Title headingLevel="h3" size="lg" id="maas-keycloak" tabIndex={-1}>Test sign-in (Keycloak)</Title></FlexItem>
            <FlexItem><StatusLabel status="warning">{KEYCLOAK_LABEL}</StatusLabel></FlexItem>
          </Flex>
        </StackItem>
        <StackItem>
          <Content component="p">
            A Red Hat build of Keycloak with three test users, connected to MaaS&apos;s external OIDC sign-in (a Tech Preview of MaaS).
            It changes sign-in for the whole tenant: every MaaS user can then also sign in with these test users. OpenShift sign-in and API keys keep working.
          </Content>
        </StackItem>
        {/* What needs the admin now comes first: keys a Clean up could not verify as revoked. */}
        {k && unverified.length > 0 && (
          <StackItem>
            <Alert variant="warning" isInline component="div" title="Test users' MaaS API keys may still work"
              actionLinks={
                <>
                  <TooltipButton variant="link" isInline disabledReason={baseReason ?? (k.keysCommands ? null : "Clean up first has to see the MaaS gateway stop accepting the realm")} onClick={() => setPending({ kind: "teardown-keycloak", confirmKeysRevoked: true })}>I revoked them, finish clean-up</TooltipButton>
                  <TooltipButton variant="link" isInline disabledReason={baseReason ?? (k.keysCommands && !k.connected ? "MaaS no longer accepts the realm's tokens, so Clean up cannot revoke them: use the commands" : null)} onClick={() => setPending({ kind: "teardown-keycloak" })}>{k.connected ? "Try to revoke them again" : "Run Clean up again"}</TooltipButton>
                </>
              }>
              <Stack hasGutter>
                <StackItem>
                  <Content component="p">
                    Clean up could not verify that the keys of {unverified.join(", ")} are revoked, and keys outlive the realm.{" "}
                    {k.keysCommands
                      ? `List them with these commands and ${k.keysCaution ? "revoke only keys you can attribute to the test user (made after the realm was connected)" : "revoke any listed"}: they reach maas-api through a port-forward, never through the MaaS gateway, and send no token. Then finish the clean-up.`
                      : "Clean up has not yet seen the MaaS gateway stop accepting the realm, so a listing now would prove nothing. Run Clean up again: it gives the commands once the gateway no longer accepts the realm."}
                  </Content>
                </StackItem>
                {k.keysCaution && <StackItem><Content component="p">{k.keysCaution}</Content></StackItem>}
                {k.keysCommands && <StackItem><CopyableCode id="keycloak-keys-commands" label="the commands" code={k.keysCommands} /></StackItem>}
                {baseReason && <StackItem><HelperText><HelperTextItem>{baseReason}</HelperTextItem></HelperText></StackItem>}
              </Stack>
            </Alert>
          </StackItem>
        )}
        {/* Why Set up is not offered: the backend's own words (a Clean up to finish, the gateway, a read it could not make). */}
        {k?.setupWaits && k.setupBlockedReason && (
          <StackItem>
            <HelperText><HelperTextItem>{k.setupBlockedReason}</HelperTextItem></HelperText>
          </StackItem>
        )}
        {k?.gatewayNamesRealm && (
          <StackItem>
            <Alert variant="info" isInline component="p" title="The MaaS gateway still accepts the realm">
              The tenant no longer names the realm, but maas-controller has not updated the gateway&apos;s AuthPolicy yet. Clean up waits for it before it deletes Keycloak.
            </Alert>
          </StackItem>
        )}
        {k && keycloakError && (
          <StackItem>
            <Alert variant="warning" isInline component="p" title="The test sign-in may be out of date" actionLinks={<AlertActionLink onClick={onRetry}>Try again</AlertActionLink>}>
              The parts below are from the last successful read. {keycloakError}
            </Alert>
          </StackItem>
        )}
        {k?.warning && <StackItem><WarningAlert text={k.warning} /></StackItem>}
        {k?.readProblem && <StackItem><Alert variant="warning" isInline component="p" title="Some parts could not be read">{k.readProblem}</Alert></StackItem>}
        {k?.pending && (
          <StackItem>
            <Content component="p">
              {k.pending}{" "}
              <TooltipButton variant="link" isInline disabledReason={baseReason ?? k.setupBlockedReason ?? null} onClick={() => setPending({ kind: "setup-keycloak" })}>Set up to record it</TooltipButton>
            </Content>
          </StackItem>
        )}
        {!k && (
          <StackItem>
            {keycloakError ? <LoadFailed title="Cannot read the test sign-in" error={keycloakError} onRetry={onRetry} />
              : <PartsSkeleton aria-label="What the test sign-in needs" what="what the test sign-in needs" count={5} />}
          </StackItem>
        )}
        {k && notSetUp && (
          <StackItem>
            <EmptyState headingLevel="h4" titleText="Test sign-in isn't set up" variant={EmptyStateVariant.sm}>
              <EmptyStateBody>Set up adds Keycloak with three test users and connects it to MaaS&apos;s sign-in. It takes a few minutes.</EmptyStateBody>
              {offerSetup && (
                <EmptyStateFooter>
                  <PrimaryAction label="Set up the test sign-in" variant="secondary" onClick={() => setPending({ kind: "setup-keycloak" })} reason={setupReason} />
                </EmptyStateFooter>
              )}
            </EmptyState>
          </StackItem>
        )}
        {k?.connected && <StackItem><ConnectedSummary k={k} /></StackItem>}
        {k && (showPartsOpen ? <StackItem>{partList}</StackItem> : (
          <StackItem>
            <ExpandableSection toggleText={`Parts: ${readyParts} of ${parts.length} ready`} isExpanded={partsOpen} onToggle={(_e, v) => setPartsOpen(v)}>
              {partList}
            </ExpandableSection>
          </StackItem>
        ))}
        {k && !notSetUp && offerSetup && (
          <StackItem>
            {/* "Finish" only when a Set up is half done: a Clean up that is not finished offers no Set up. */}
            <PrimaryAction label={k.recorded ? "Finish setting up the test sign-in" : "Set up the test sign-in"} variant="secondary" onClick={() => setPending({ kind: "setup-keycloak" })}
              reason={setupReason} />
          </StackItem>
        )}
        {k?.connected && <StackItem><TestUsers k={k} revealAllowed={!keycloakError && !baseReason} /></StackItem>}
        {k?.connected && (
          <StackItem>
            <Alert variant="info" isInline isPlain component="p" title="Test organization keys use the catch-all subscription">
              {KEYCLOAK_ORG_GAP} <DocLink path="RUNBOOK.md" anchor={KEYCLOAK_RUNBOOK_ANCHOR}>The runbook has the manual steps</DocLink>.
            </Alert>
          </StackItem>
        )}
        <StackItem>
          <FeatureSection title="What the test sign-in creates">
            <CreatesList items={[
              <>Namespace <code>{k?.namespace ?? "rhoai-nightly-updater-keycloak"}</code> with the Red Hat build of Keycloak operator from <code>redhat-operators</code> (the catalog&apos;s default channel). Both stay after Clean up, like this tool&apos;s other prerequisite operators</>,
              <>PostgreSQL 16 (RHOAI&apos;s own image) as a StatefulSet with a 2Gi volume, Keycloak with a host name the operator picks under the apps domain, and realm <code>rnu-maas-test</code> with client <code>{k?.clientId ?? "rnu-maas-test"}</code> and the three test users. Passwords and the client secret are generated into a Secret; nothing shows them until you ask</>,
              <>A copy of the client secret in the tenant namespace, and the tenant&apos;s <code>spec.oidc</code> with this tool&apos;s mark (one merge patch). Set up refuses when someone else set <code>spec.oidc</code></>,
            ]} />
          </FeatureSection>
        </StackItem>
        {/* Keys not verified: their alert above holds the way to finish. */}
        {keycloakOwes(k) && unverified.length === 0 && (
          <StackItem>
            <PrimaryAction label="Clean up the test sign-in" variant="secondary" isDanger onClick={() => setPending({ kind: "teardown-keycloak" })} reason={baseReason} />
          </StackItem>
        )}
      </Stack>
    </section>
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

/** What Clean up leaves, and the commands that remove it by hand: after what it removes, collapsed. */
const KeptByCleanup: React.FC<{ k: KeycloakStatus | null }> = ({ k }) => {
  const [open, setOpen] = useState(false);
  return (
    <ExpandableSection toggleText="What stays, and how to remove it by hand" isExpanded={open} onToggle={(_e, v) => setOpen(v)}>
      <Stack hasGutter>
        <StackItem><Content component="p">Kept: {(k?.cleanupKept ?? []).join(". ")}.</Content></StackItem>
        {k?.cleanupCommands && <StackItem><CopyableCode id="keycloak-cleanup-commands" label="the commands that remove them by hand" code={k.cleanupCommands} /></StackItem>}
      </Stack>
    </ExpandableSection>
  );
};

/** The confirmation of a test sign-in change. */
export function keycloakConfirm(p: Pending, k: KeycloakStatus | null): ConfirmSpec | null {
  if (p.kind === "teardown-keycloak" && p.confirmKeysRevoked) {
    return {
      title: "Finish the clean-up without checking the keys?",
      confirm: "Finish clean-up",
      danger: true,
      titleIcon: "warning",
      summary: <>Do this only after you revoked the MaaS API keys of {(k?.keysUnverified ?? []).join(", ")} with the commands shown. This tool then stops reporting them, and Clean up removes what is left.</>,
      changesIntro: "Clean up then does this, in order:",
      // The backend's first line offers to retry or forget the keys: this is the forget.
      changes: (k?.cleanupPlan ?? []).slice((k?.keysUnverified ?? []).length > 0 ? 1 : 0).map((line) => <>{line}</>),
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
      // The status says Set up cannot run (or has nothing to do): the dialog cannot start it either. A pending create is recorded by Set up even with no plan.
      confirmDisabled: !k || !!k.setupBlockedReason || (k.setupPlan.length === 0 && !k.pending),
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
      changesIntro: "Clean up does this, in order:",
      changes: (k?.cleanupPlan ?? []).map((line) => <>{line}</>),
      changesOpen: true,
      // Only while Keycloak, its realm or its database is still on the cluster (a retry after them has nothing to lose).
      dataLoss: !k || k.parts.some((part) => ["database", "keycloak", "realm"].includes(part.id) && part.state !== "missing")
        ? <>Deletes the realm, its users and the database volume. They cannot be brought back.</>
        : undefined,
      extra: <KeptByCleanup k={k} />,
      runTitle: "Clean up the test sign-in",
    };
  }
  return null;
}
