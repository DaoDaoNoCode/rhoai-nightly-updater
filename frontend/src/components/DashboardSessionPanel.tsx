import React from "react";
import {
  ActionList,
  ActionListGroup,
  ActionListItem,
  Alert,
  Button,
  Card,
  CardBody,
  CardFooter,
  CardHeader,
  CardTitle,
  Content,
  DescriptionList,
  DescriptionListDescription,
  DescriptionListGroup,
  DescriptionListTerm,
  Flex,
  FlexItem,
  HelperText,
  HelperTextItem,
  List,
  ListItem,
  Stack,
  StackItem,
  Title,
} from "@patternfly/react-core";
import ExternalLinkAltIcon from "@patternfly/react-icons/dist/esm/icons/external-link-alt-icon";
import type { DashboardOverride } from "../types";
import { RelativeTime } from "./RelativeTime";
import { StatusLabel, TagLabel } from "./StatusLabel";
import { TooltipButton } from "./TooltipButton";
import { dashboardOperatorLabel } from "./dashboardOperator";

export function flavorName(flavor?: string): string {
  return flavor === "odh" ? "ODH build (OpenShift CI)" : flavor === "rhoai" ? "RHOAI build (Konflux)" : "";
}

/** "PR #222", "Latest main", or a fallback when the session was not recorded. */
export function sessionTitle(o: Pick<DashboardOverride, "mode" | "prNumber" | "sessionRecorded" | "operatorPaused" | "operatorName">): string {
  if (o.mode === "pr" && o.prNumber) return `PR #${o.prNumber}`;
  if (o.mode === "main") return "Latest main";
  return o.operatorPaused ? `${dashboardOperatorLabel(o.operatorName)} at 0 replicas` : "Custom dashboard images";
}

const When: React.FC<{ at?: string }> = ({ at }) => (at ? <RelativeTime date={at} size="inherit" /> : <>unknown</>);

/**
 * Titled alerts for the backend's override warnings (B4). The backend sends
 * full sentences in a fixed order (stale release, then left at 0 replicas or
 * opted out outside the tool); the flags say which of them are present, so
 * each gets the right title and severity without parsing the text.
 */
export function overrideAlerts(o: DashboardOverride): { title: string; body: string; variant: "danger" | "warning"; list?: string[] }[] {
  const warnings = [...(o.warnings ?? [])];
  const take = (fallback: string) => warnings.shift() ?? fallback;
  const op = dashboardOperatorLabel(o.operatorName);
  // How Revert returns the operator: through the Platform, or on RHOAI 3.7 and later its PlatformModule.
  const returns = o.platformModule
    ? `removes the opt-out; when PlatformModule ${o.platformModule} does not take ${op} back by itself, it shows the oc annotate platformmodules.config.opendatahub.io commands to run`
    : `returns ${op} to the Platform`;
  const out: { title: string; body: string; variant: "danger" | "warning"; list?: string[] }[] = [];
  if (o.stale) {
    out.push({
      title: `RHOAI was updated during the session`,
      body: take("The dashboard keeps its images from before the update. Revert to default to apply the new release."),
      variant: "warning",
      list: o.staleReasons ?? undefined,
    });
  }
  if (o.operatorPaused) {
    out.push({
      title: `${op} is at 0 replicas`,
      body: take("The dashboard does not follow RHOAI updates. Revert to default scales it back up."),
      variant: "warning",
    });
  } else if ((o.optedOut || o.detached) && !o.sessionRecorded) {
    out.push({
      title: `${op} was opted out outside Dashboard Dev`,
      body: take(`The dashboard does not follow RHOAI updates. Revert to default ${returns}.`),
      variant: "warning",
    });
  }
  for (const w of warnings) out.push({ title: "Warning", body: w, variant: "warning" });
  if (o.sessionError) {
    out.push({
      title: "The saved session cannot be read",
      body: `${o.sessionError}. Revert to default still works: it ${returns}.`,
      variant: "warning",
    });
  }
  return out;
}

interface DashboardSessionPanelProps {
  override: DashboardOverride;
  dashboardURL?: string;
  revertDisabledReason: string | null;
  reverting: boolean;
  onRevert: () => void;
  /** Alerts about the session's builds (a newer build of the same PR), each with its action. */
  notices?: React.ReactNode[];
}

/**
 * The active Dashboard Dev session (A04-1): what runs, who started it and
 * when, the build flavor, per-component sources, every warning, and a
 * prominent Revert.
 */
export const DashboardSessionPanel: React.FC<DashboardSessionPanelProps> = ({ override: o, dashboardURL, revertDisabledReason, reverting, onRevert, notices = [] }) => {
  const components = o.components ?? [];
  const fromBuild = components.filter((c) => c.source === "pr" || c.source === "main").length;
  const alerts = overrideAlerts(o);
  const title = sessionTitle(o);
  return (
    <Card>
      <CardHeader
        actions={{
          actions: (
            <Flex gap={{ default: "gapSm" }} alignItems={{ default: "alignItemsCenter" }}>
              {o.flavor && <FlexItem><TagLabel color="blue">{flavorName(o.flavor)}</TagLabel></FlexItem>}
              {o.operatorBuild === "build" && <FlexItem><TagLabel color="purple">Dev operator</TagLabel></FlexItem>}
              {o.operatorPaused && <FlexItem><StatusLabel status="warning">Operator at 0 replicas</StatusLabel></FlexItem>}
            </Flex>
          ),
          hasNoOffset: true,
        }}
      >
        <CardTitle><Title headingLevel="h2" size="lg">Dashboard Dev session active: {title}</Title></CardTitle>
      </CardHeader>
      <CardBody>
        <Stack hasGutter>
          <StackItem>
            <Content component="p" className="pf-v6-u-text-color-subtle">Everyone using this cluster sees this dashboard until someone reverts.</Content>
          </StackItem>
          {alerts.map((a) => (
            <StackItem key={a.title}>
              <Alert component="p" variant={a.variant} isInline title={a.title}>
                {a.body}
                {a.list && a.list.length > 0 && <List>{a.list.map((r) => <ListItem key={r}>{r}</ListItem>)}</List>}
              </Alert>
            </StackItem>
          ))}
          {notices.map((n, i) => <StackItem key={i}>{n}</StackItem>)}
          <StackItem>
            <DescriptionList isCompact isHorizontal columnModifier={{ default: "1Col", lg: "2Col" }}>
              <DescriptionListGroup>
                <DescriptionListTerm>Started</DescriptionListTerm>
                <DescriptionListDescription>
                  {o.startedBy ? <><strong>{o.startedBy}</strong>, </> : null}<When at={o.startedAt} />
                </DescriptionListDescription>
              </DescriptionListGroup>
              {(o.updatedAt && o.updatedAt !== o.startedAt) && (
                <DescriptionListGroup>
                  <DescriptionListTerm>Last changed</DescriptionListTerm>
                  <DescriptionListDescription>{o.updatedBy ? <><strong>{o.updatedBy}</strong>, </> : null}<When at={o.updatedAt} /></DescriptionListDescription>
                </DescriptionListGroup>
              )}
              {o.lastAction && (
                <DescriptionListGroup>
                  <DescriptionListTerm>Last action</DescriptionListTerm>
                  <DescriptionListDescription>
                    {o.lastAction.detail || o.lastAction.action} ({o.lastAction.by}, <When at={o.lastAction.at} />)
                  </DescriptionListDescription>
                </DescriptionListGroup>
              )}
              {components.length > 0 && (
                <DescriptionListGroup>
                  <DescriptionListTerm>Containers</DescriptionListTerm>
                  <DescriptionListDescription>
                    {fromBuild} of {components.length} run the {o.mode === "main" ? "main" : "PR"} build; {components.length - fromBuild} run the release image
                  </DescriptionListDescription>
                </DescriptionListGroup>
              )}
              {(o.releaseVersion || o.releaseVersionAtStart) && (
                <DescriptionListGroup>
                  <DescriptionListTerm>RHOAI release</DescriptionListTerm>
                  <DescriptionListDescription>
                    {o.releaseVersionAtStart && o.releaseVersion && o.releaseVersionAtStart !== o.releaseVersion
                      ? `${o.releaseVersionAtStart} at start, now ${o.releaseVersion}`
                      : o.releaseVersion || o.releaseVersionAtStart}
                  </DescriptionListDescription>
                </DescriptionListGroup>
              )}
            </DescriptionList>
          </StackItem>
        </Stack>
      </CardBody>
      <CardFooter>
        {/* One action group: PatternFly's action-to-action spacing and full-size
            buttons (no isInline), so the links line up with Revert. */}
        <ActionList>
          <ActionListGroup>
            <ActionListItem>
              <TooltipButton variant="primary" onClick={onRevert} isLoading={reverting} disabledReason={revertDisabledReason}>
                Revert to default
              </TooltipButton>
            </ActionListItem>
            {o.mode === "pr" && o.prNumber ? (
              <ActionListItem>
                <Button variant="link" component="a" href={`https://github.com/opendatahub-io/odh-dashboard/pull/${o.prNumber}`} target="_blank" rel="noopener noreferrer" icon={<ExternalLinkAltIcon />} iconPosition="end">
                  PR #{o.prNumber} on GitHub
                </Button>
              </ActionListItem>
            ) : null}
            {dashboardURL && (
              <ActionListItem>
                <Button variant="link" component="a" href={dashboardURL} target="_blank" rel="noopener noreferrer" icon={<ExternalLinkAltIcon />} iconPosition="end">
                  Open the dashboard
                </Button>
              </ActionListItem>
            )}
          </ActionListGroup>
        </ActionList>
        {/* Why Revert is off, visible and not only on hover. */}
        {revertDisabledReason && <HelperText className="pf-v6-u-mt-sm"><HelperTextItem>{revertDisabledReason}</HelperTextItem></HelperText>}
      </CardFooter>
    </Card>
  );
};
