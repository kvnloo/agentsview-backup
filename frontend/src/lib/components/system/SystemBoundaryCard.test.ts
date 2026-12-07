// @vitest-environment jsdom
import { afterEach, describe, expect, it } from "vite-plus/test";
import { flushSync, mount, unmount } from "svelte";
// @ts-ignore
import SystemBoundaryCard from "./SystemBoundaryCard.svelte";

afterEach(() => {
  document.body.innerHTML = "";
});

describe("SystemBoundaryCard", () => {
  it("renders a human label for a known subtype", () => {
    const c = mount(SystemBoundaryCard, {
      target: document.body,
      props: {
        subtype: "continuation",
        content: "This session is being continued from...",
        timestamp: "2026-04-18T12:00:00Z",
      },
    });
    expect(document.body.textContent).toMatch(/Session continuation/);
    unmount(c);
  });

  it("labels a message from another session", () => {
    const c = mount(SystemBoundaryCard, {
      target: document.body,
      props: {
        subtype: "peer_message",
        content: '<cross-session-message from-name="peer">\nhello\n</cross-session-message>',
        timestamp: "2026-04-18T12:00:00Z",
      },
    });
    expect(document.body.textContent).toMatch(/Message from another session/);
    unmount(c);
  });

  it("shows only the request and sender of an Antigravity delegation", () => {
    const c = mount(SystemBoundaryCard, {
      target: document.body,
      props: {
        subtype: "peer_message",
        content:
          "[Message] timestamp=2026-12-02T20:40:34Z sender=parent priority=MESSAGE_PRIORITY_HIGH content=Inspect the parser.",
        timestamp: "2026-12-02T20:40:34Z",
      },
    });
    expect(document.body.querySelector(".sender")?.textContent?.trim()).toBe("From parent");
    expect(document.body.querySelector("pre")?.textContent).toBe("Inspect the parser.");
    expect(document.body.textContent).not.toMatch(/MESSAGE_PRIORITY_HIGH|·/);
    unmount(c);
  });

  it("names the toggle after the next action", () => {
    const c = mount(SystemBoundaryCard, {
      target: document.body,
      props: { subtype: "stop_hook", content: "details", timestamp: "" },
    });
    const summary = document.body.querySelector("summary");
    expect(summary?.textContent?.trim()).toBe("Show content");
    // jsdom does not toggle <details> on click, so open it the way a browser does.
    const details = document.body.querySelector("details")!;
    details.open = true;
    details.dispatchEvent(new Event("toggle"));
    flushSync();
    expect(summary?.textContent?.trim()).toBe("Hide content");
    unmount(c);
  });

  it("falls back to the raw subtype when unknown", () => {
    const c = mount(SystemBoundaryCard, {
      target: document.body,
      props: {
        subtype: "future_unknown_subtype",
        content: "anything",
        timestamp: "2026-04-18T12:00:00Z",
      },
    });
    expect(document.body.textContent).toMatch(/future_unknown_subtype/);
    unmount(c);
  });

  it("shows the content preview as collapsed details", () => {
    const c = mount(SystemBoundaryCard, {
      target: document.body,
      props: {
        subtype: "stop_hook",
        content: "line one\nline two\nline three",
        timestamp: "2026-04-18T12:00:00Z",
      },
    });
    // <details> contains the full content; hidden until expanded.
    const details = document.body.querySelector("details");
    expect(details).toBeTruthy();
    expect(details?.querySelector("pre")?.textContent).toBe("line one\nline two\nline three");
    unmount(c);
  });
});
