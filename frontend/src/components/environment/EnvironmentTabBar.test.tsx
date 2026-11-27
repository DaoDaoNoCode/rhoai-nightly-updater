import React, { useState } from "react";
import { act, fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { EnvironmentTabBar } from "./EnvironmentTabBar";
import type { EnvironmentTab } from "./environmentTabs";

/**
 * Lays the tab list out as 600px wide with each tab 100px wide, so the
 * first six fit and the rest overflow (PatternFly measures them with
 * getBoundingClientRect after its 100 ms debounce).
 */
function layOutTabs() {
  return vi.spyOn(Element.prototype, "getBoundingClientRect").mockImplementation(function (this: Element) {
    const box = (left: number, width: number) => ({ left, right: left + width, width, top: 0, bottom: 40, height: 40, x: left, y: 0, toJSON: () => ({}) }) as DOMRect;
    if (this.classList.contains("pf-v6-c-tabs__list")) return box(0, 600);
    if (this.classList.contains("pf-v6-c-tabs__item")) return box([...(this.parentElement?.children ?? [])].indexOf(this) * 100, 100);
    return box(0, 0);
  });
}

const Bar: React.FC<{ start: EnvironmentTab; onSelect: (t: EnvironmentTab) => void }> = ({ start, onSelect }) => {
  const [tab, setTab] = useState<EnvironmentTab>(start);
  return <EnvironmentTabBar tab={tab} onSelect={(t) => { setTab(t); onSelect(t); }} />;
};

describe("Environment tabs", () => {
  beforeEach(() => { vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] }); });
  afterEach(() => { vi.useRealTimers(); });

  it("puts the tabs that do not fit into More, which names the selected tab", async () => {
    layOutTabs();
    render(<Bar start="maas" onSelect={() => {}} />);
    await act(async () => { vi.advanceTimersByTime(150); });
    // MaaS is selected and does not fit: the overflow tab carries its name, not a clipped tab.
    const more = screen.getByRole("tab", { name: /MaaS/ });
    expect(more).toHaveAttribute("aria-haspopup", "menu");
    expect(screen.queryByRole("tab", { name: "Observability" })).toBeNull();
    expect(screen.getByRole("tab", { name: "Overview" })).toBeInTheDocument();
  });

  it("without the selected tab in it, More says how many tabs it holds", async () => {
    layOutTabs();
    render(<Bar start="overview" onSelect={() => {}} />);
    await act(async () => { vi.advanceTimersByTime(150); });
    expect(screen.getByRole("tab", { name: /^More \(\d+\)$/ })).toBeInTheDocument();
  });

  it("a tab in More can be chosen with the keyboard", async () => {
    layOutTabs();
    const onSelect = vi.fn();
    render(<Bar start="overview" onSelect={onSelect} />);
    await act(async () => { vi.advanceTimersByTime(150); });
    const more = screen.getByRole("tab", { name: /^More \(\d+\)$/ });
    more.focus();
    await act(async () => { fireEvent.click(more); vi.advanceTimersByTime(10); });
    const menu = screen.getByRole("menu");
    const item = within(menu).getByRole("menuitem", { name: "Observability" });
    item.focus();
    fireEvent.keyDown(item, { key: "Enter" });
    expect(onSelect).toHaveBeenCalledWith("observability");
    await act(async () => { vi.advanceTimersByTime(150); });
    expect(screen.getByRole("tab", { name: /Observability/ })).toHaveAttribute("aria-haspopup", "menu");
  });
});
