/**
 * The name to show for the Deployment Dashboard Dev overrides. The backend
 * discovers it (the dashboard module's operator; dashboard-operator on RHOAI
 * 3.6) and reports it as operatorName; without it the text stays generic.
 */
export function dashboardOperatorLabel(operatorName?: string | null): string {
  return operatorName || "the dashboard operator";
}

/** What the dashboard operator is opted out of: Platform management, or its PlatformModule's on RHOAI 3.7 and later. */
export function optedOutOf(override: { platformModule?: string } | null | undefined): string {
  return override?.platformModule ? `management by PlatformModule ${override.platformModule}` : "Platform management";
}
