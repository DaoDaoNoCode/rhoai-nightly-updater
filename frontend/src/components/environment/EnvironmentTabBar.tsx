import React from "react";
import { Tab, Tabs, TabTitleText } from "@patternfly/react-core";
import { ENVIRONMENT_TABS, TAB_TITLES, type EnvironmentTab } from "./environmentTabs";

/** The id of the Environment page's one tab panel (each tab controls it). */
export const ENVIRONMENT_TAB_PANEL = "environment-tab-content";

/**
 * The Environment page's tabs. Tabs that do not fit go into PatternFly's
 * "More" menu, which names the selected tab: no tab is clipped or hidden
 * behind a scroll arrow.
 */
export const EnvironmentTabBar: React.FC<{ tab: EnvironmentTab; onSelect: (tab: EnvironmentTab) => void }> = ({ tab, onSelect }) => (
  <Tabs activeKey={tab} onSelect={(_e, k) => onSelect(k as EnvironmentTab)} usePageInsets aria-label="Environment features"
    isOverflowHorizontal={{ showTabCount: true }}>
    {ENVIRONMENT_TABS.map((key) => (
      <Tab key={key} eventKey={key} id={`environment-tab-${key}`} title={<TabTitleText>{TAB_TITLES[key]}</TabTitleText>} tabContentId={ENVIRONMENT_TAB_PANEL} />
    ))}
  </Tabs>
);
