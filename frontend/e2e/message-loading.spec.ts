import { test, expect, type Page } from "@playwright/test";
import { SessionsPage } from "./pages/sessions-page";
import { waitForStableValue, waitForRowCountStable } from "./helpers/virtual-list-helpers";

// The follow-latest test replaces requestAnimationFrame in the page and parks
// the held callbacks here so later evaluate calls can inspect and release them.
type FollowRafWindow = Window & {
  __followRaf?: {
    pending: () => number;
    flush: () => void;
    restore: () => void;
  };
};

test.describe("Message loading", () => {
  test("no request spam on session click", async ({ page }) => {
    const messageRequests: string[] = [];
    page.on("request", (req) => {
      if (req.url().includes("/messages")) {
        messageRequests.push(req.url());
      }
    });

    const sp = new SessionsPage(page);
    await sp.goto();
    await sp.selectFirstSession();

    // Wait for at least one message request to have fired
    await expect.poll(() => messageRequests.length, { timeout: 5_000 }).toBeGreaterThan(0);

    // Wait for requests to stop firing
    await waitForStableValue(() => messageRequests.length, 500);

    // For large sessions we may fetch several pages while loading
    // into memory. With the reactive loop bug, this would be
    // dozens of parallel requests.
    expect(messageRequests.length).toBeLessThanOrEqual(15);
  });

  test("small session loads fast", async ({ page }) => {
    const sp = new SessionsPage(page);
    await sp.goto();
    await sp.selectLastSession();
  });

  test("large session shows first page quickly", async ({ page }) => {
    const sp = new SessionsPage(page);
    await sp.goto();

    // First session is the largest (5500 messages)
    await sp.sessionItems.first().click();

    // First page should render within 3s
    await expect(sp.messageRows.first()).toBeVisible({
      timeout: 3_000,
    });
  });

  test("wheeling up at the top of a long session reaches its first message", async ({ page }) => {
    const sp = new SessionsPage(page);
    await sp.goto();
    // The first session is the largest (5500 messages), so it opens on the oldest of its newest 1000.
    // Hold the older page back to measure where the reader's message sits before it lands.
    let releaseOlder!: () => void;
    const held = new Promise<void>((resolve) => (releaseOlder = resolve));
    await page.route("**/messages?from=4499*", async (route) => {
      await held;
      await route.continue();
    });
    const olderPage = page.waitForResponse(
      (res) => res.url().includes("/messages?from=4499") && res.ok(),
    );
    await sp.selectFirstSession();
    const message = (ordinal: number) => page.getByText(`User message ${ordinal} of 5500.`);

    await expect(message(4500)).toBeInViewport();
    const before = await message(4500).boundingBox();
    expect(before).not.toBeNull();

    // A wheel at the very top fires no scroll event, and still loads the page before.
    await sp.scroller.hover();
    await page.mouse.wheel(0, -100);
    // Count the frames that paint the list with no row in view.
    await sp.scroller.evaluate((scroller) => {
      const w = window as unknown as { emptyFrames: number };
      w.emptyFrames = 0;
      const frame = () => {
        const view = scroller.getBoundingClientRect();
        const covered = [...scroller.querySelectorAll(".virtual-row")].some((row) => {
          const box = row.getBoundingClientRect();
          return box.bottom > view.top && box.top < view.bottom;
        });
        if (!covered) w.emptyFrames++;
        requestAnimationFrame(frame);
      };
      frame();
    });
    releaseOlder();
    await olderPage;
    await expect(async () => {
      const after = await message(4500).boundingBox();
      expect(Math.abs(after!.y - before!.y)).toBeLessThanOrEqual(4);
    }).toPass({ timeout: 5_000 });
    expect(
      await page.evaluate(() => (window as unknown as { emptyFrames: number }).emptyFrames),
    ).toBe(0);

    await expect(async () => {
      await page.mouse.wheel(0, -100_000);
      await expect(message(0)).toBeInViewport({ timeout: 500 });
    }).toPass({ timeout: 30_000 });
  });

  // Serves a 5500-message session whose newest page is `newest` and whose older pages are `older`,
  // holding the first older page until the returned function releases it.
  async function serveSession(
    page: Page,
    messageAt: (ordinal: number) => Record<string, unknown>,
  ): Promise<() => void> {
    const sessionId = "test-session-xlarge-5500";
    let release!: () => void;
    const held = new Promise<void>((resolve) => (release = resolve));
    await page.route(`**/api/v1/sessions/${sessionId}/messages*`, async (route) => {
      const url = new URL(route.request().url());
      const from = url.searchParams.get("from");
      if (from === "4499") await held;
      const limit = Number(url.searchParams.get("limit") ?? 1000);
      const newest = from === null ? 5499 : Number(from);
      const first = Math.max(0, newest - limit + 1);
      const messages = Array.from({ length: newest - first + 1 }, (_, i) => messageAt(first + i));
      await route.fulfill({ json: { messages: messages.reverse(), count: messages.length } });
    });
    return release;
  }

  const baseMessage = (ordinal: number) => ({
    id: ordinal,
    session_id: "test-session-xlarge-5500",
    ordinal,
    role: "assistant",
    content: `Assistant response ${ordinal}.`,
    timestamp: new Date().toISOString(),
    has_thinking: false,
    thinking_text: "",
    has_tool_use: false,
    content_length: 0,
    model: "",
    token_usage: null,
    context_tokens: 0,
    output_tokens: 0,
    has_context_tokens: false,
    has_output_tokens: false,
    is_system: false,
  });

  test("a long tool group keeps its visible call in place when an older page joins it", async ({
    page,
  }) => {
    const releaseOlder = await serveSession(page, (ordinal) => ({
      ...baseMessage(ordinal),
      content: "",
      has_tool_use: true,
      tool_calls: [{ call_index: 0, category: "", tool_name: "Read", input_json: "{}" }],
    }));
    const sp = new SessionsPage(page);
    await sp.goto();
    await sp.selectFirstSession();

    await expect(page.locator(".group-member").first()).toBeAttached();
    // Show enough calls that the viewport stays full below the call being read.
    for (let i = 0; i < 5; i++)
      await page
        .getByRole("button", { name: /show 8 more calls/ })
        .first()
        .click();
    const ordinal = await sp.scroller.evaluate((scroller) => {
      const top = scroller.getBoundingClientRect().top;
      const visible = [...scroller.querySelectorAll<HTMLElement>(".group-member")].find(
        (el) => el.getBoundingClientRect().bottom > top + 40,
      );
      return visible?.dataset.messageOrdinal ?? null;
    });
    expect(ordinal).not.toBeNull();
    const member = page.locator(`.group-member[data-message-ordinal="${ordinal}"]`);

    // The wheel moves the list itself, so measure once it has, with the page still held back.
    await sp.scroller.hover();
    await page.mouse.wheel(0, -100);
    await waitForStableValue(() => sp.scroller.evaluate((el) => el.scrollTop), 300);
    const before = await member.boundingBox();
    expect(before).not.toBeNull();
    releaseOlder();
    // The older part of the group appears above it as its own card.
    await expect(page.locator(".tool-group")).toHaveCount(2);
    await expect(async () => {
      const after = await member.boundingBox();
      expect(after).not.toBeNull();
      expect(Math.abs(after!.y - before!.y)).toBeLessThanOrEqual(4);
    }).toPass({ timeout: 5_000 });
  });

  test("a prompt keeps its text in place when its skill lands on the older page", async ({
    page,
  }) => {
    const releaseOlder = await serveSession(page, (ordinal) => {
      if (ordinal === 4499) {
        return {
          ...baseMessage(ordinal),
          role: "user",
          is_system: true,
          source_subtype: "skill_invocation",
          content: `[Skill: demo]\n${"The skill expands into a long body.\n".repeat(12)}[/Skill]`,
        };
      }
      if (ordinal === 4500)
        return { ...baseMessage(ordinal), role: "user", content: "Prompt after the skill." };
      return baseMessage(ordinal);
    });
    const sp = new SessionsPage(page);
    await sp.goto();
    await sp.selectFirstSession();

    const prompt = page.getByText("Prompt after the skill.");
    await expect(prompt).toBeInViewport();
    const before = await prompt.boundingBox();
    expect(before).not.toBeNull();

    await sp.scroller.hover();
    await page.mouse.wheel(0, -100);
    releaseOlder();
    // The skill lands above the prompt as its own row.
    await expect(page.getByText("Skill: demo")).toBeAttached();
    await expect(async () => {
      const after = await prompt.boundingBox();
      expect(after).not.toBeNull();
      expect(Math.abs(after!.y - before!.y)).toBeLessThanOrEqual(4);
    }).toPass({ timeout: 5_000 });
  });

  test("scroll does not reset to top during loading", async ({ page }) => {
    const sp = new SessionsPage(page);
    await sp.goto();
    await sp.selectFirstSession();

    // Wait for progressive loading to finish by polling
    // the message row count until it stabilizes.
    await waitForRowCountStable(sp);

    // Scroll down
    await sp.scroller.evaluate((el) => {
      el.scrollTop = 3000;
    });

    // Wait for scroll position to settle
    await expect
      .poll(() => sp.scroller.evaluate((el) => el.scrollTop), { timeout: 2_000 })
      .toBeGreaterThan(500);
  });

  test("follow latest scrolls down and exits on manual wheel", async ({ page }) => {
    const sp = new SessionsPage(page);
    await sp.goto();
    await sp.selectFirstSession();

    const follow = page.getByLabel("Follow latest messages");
    await expect(follow).toHaveAttribute("aria-pressed", "false");

    await sp.scroller.evaluate((el) => {
      el.scrollTop = el.scrollHeight;
      el.dispatchEvent(new Event("scroll"));
    });
    await expect
      .poll(() => sp.scroller.evaluate((el) => el.scrollHeight - el.clientHeight - el.scrollTop), {
        timeout: 2_000,
      })
      .toBeLessThanOrEqual(8);

    await follow.click();

    await expect
      .poll(() => sp.scroller.evaluate((el) => el.scrollHeight - el.clientHeight - el.scrollTop), {
        timeout: 2_000,
      })
      .toBeLessThanOrEqual(8);
    await expect(follow).toHaveAttribute("aria-pressed", "true");

    await sp.scroller.hover();
    await page.mouse.wheel(0, -1800);

    await expect(follow).toHaveAttribute("aria-pressed", "false");
  });

  test("follow latest exits on pointer touch and keyboard scroll intent", async ({ page }) => {
    const sp = new SessionsPage(page);
    await sp.goto();
    await sp.selectFirstSession();

    const follow = page.getByLabel("Follow latest messages");
    const cases = ["pointerdown", "touchmove", "keydown"];

    for (const item of cases) {
      await follow.click();
      await expect(follow, item).toHaveAttribute("aria-pressed", "true");

      await sp.scroller.evaluate((el, dispatchName) => {
        if (dispatchName === "pointerdown") {
          el.dispatchEvent(
            new PointerEvent("pointerdown", {
              bubbles: true,
              pointerType: "mouse",
            }),
          );
        } else if (dispatchName === "touchmove") {
          el.dispatchEvent(new Event("touchmove", { bubbles: true }));
        } else {
          el.dispatchEvent(
            new KeyboardEvent("keydown", {
              bubbles: true,
              key: "PageUp",
            }),
          );
        }
      }, item);

      await expect(follow, item).toHaveAttribute("aria-pressed", "false");
    }
  });

  test("follow latest exits on pointer intent inside message rows", async ({ page }) => {
    const sp = new SessionsPage(page);
    await sp.goto();
    await sp.selectFirstSession();

    const follow = page.getByLabel("Follow latest messages");
    await follow.click();
    await expect(follow).toHaveAttribute("aria-pressed", "true");

    await sp.messageRows.first().dispatchEvent("pointerdown", {
      bubbles: true,
      pointerType: "mouse",
    });

    await expect(follow).toHaveAttribute("aria-pressed", "false");
  });

  test("follow latest exits and keeps position when dragging the overlay scrollbar thumb", async ({
    page,
  }) => {
    const sp = new SessionsPage(page);
    await sp.goto();
    await sp.selectFirstSession();
    await waitForRowCountStable(sp);

    const follow = page.getByLabel("Follow latest messages");
    await follow.click();
    await expect(follow).toHaveAttribute("aria-pressed", "true");
    await expect
      .poll(() => sp.scroller.evaluate((el) => el.scrollHeight - el.clientHeight - el.scrollTop), {
        timeout: 2_000,
      })
      .toBeLessThanOrEqual(8);

    const thumb = page.locator(
      '.find-viewport > [data-kit-scrollbar="y"] [data-kit-scrollbar-thumb="y"]',
    );
    await sp.scroller.hover();
    await expect(page.locator('.find-viewport > [data-kit-scrollbar="y"]')).toHaveAttribute(
      "data-visible",
      "true",
    );

    const box = await thumb.boundingBox();
    expect(box).not.toBeNull();
    const startX = box!.x + box!.width / 2;
    const startY = box!.y + box!.height / 2;
    await page.mouse.move(startX, startY);
    await page.mouse.down();
    await page.mouse.move(startX, Math.max(80, startY - 220), { steps: 8 });
    await page.mouse.up();

    await expect(follow).toHaveAttribute("aria-pressed", "false");
    const distanceAfterDrag = await sp.scroller.evaluate(
      (el) => el.scrollHeight - el.clientHeight - el.scrollTop,
    );
    expect(distanceAfterDrag).toBeGreaterThan(200);

    // Wait past several 100ms follow-settle ticks to confirm the transcript
    // does not snap back to the latest edge.
    await page.waitForTimeout(350);
    const distanceAfterSettle = await sp.scroller.evaluate(
      (el) => el.scrollHeight - el.clientHeight - el.scrollTop,
    );
    expect(distanceAfterSettle).toBeGreaterThan(200);
  });

  test("follow latest exits on global keyboard message navigation", async ({ page }) => {
    const sp = new SessionsPage(page);
    await sp.goto();
    await sp.selectFirstSession();

    await sp.scroller.dispatchEvent("pointerdown", {
      bubbles: true,
      pointerType: "mouse",
    });

    const follow = page.getByLabel("Follow latest messages");
    await follow.click();
    await expect(follow).toHaveAttribute("aria-pressed", "true");

    await page.keyboard.press("ArrowUp");

    await expect(follow).toHaveAttribute("aria-pressed", "false");
  });

  test("follow latest settles after a tall final message is measured", async ({ page }) => {
    await page.route("**/api/v1/sessions/test-session-xlarge-5500/messages*", async (route) => {
      const now = new Date().toISOString();
      const messages = Array.from({ length: 1000 }, (_, i) => {
        const ordinal = 4500 + i;
        const isLast = ordinal === 5499;
        const content = isLast
          ? Array.from(
              { length: 120 },
              (_, n) =>
                `Final response paragraph ${n}. This line makes the final message much taller than the virtualizer estimate.`,
            ).join("\n\n")
          : `Message ${ordinal}`;
        return {
          id: ordinal,
          session_id: "test-session-xlarge-5500",
          ordinal,
          role: ordinal % 2 === 0 ? "user" : "assistant",
          content,
          timestamp: now,
          has_thinking: false,
          thinking_text: "",
          has_tool_use: false,
          content_length: content.length,
          model: "",
          token_usage: null,
          context_tokens: 0,
          output_tokens: 0,
          has_context_tokens: false,
          has_output_tokens: false,
          tool_calls: [],
          is_system: false,
        };
      });

      await route.fulfill({
        json: {
          messages: [...messages].reverse(),
          count: messages.length,
        },
      });
    });

    const sp = new SessionsPage(page);
    await sp.goto();
    await sp.selectFirstSession();

    await page.getByLabel("Follow latest messages").click();

    await expect
      .poll(() => sp.scroller.evaluate((el) => el.scrollHeight - el.clientHeight - el.scrollTop), {
        timeout: 3_000,
      })
      .toBeLessThanOrEqual(8);
  });

  test("follow latest remains pinned when final content grows after load", async ({ page }) => {
    await page.route("**/slow-follow-image.svg", async (route) => {
      await new Promise((resolve) => setTimeout(resolve, 600));
      await route.fulfill({
        contentType: "image/svg+xml",
        body: `<svg xmlns="http://www.w3.org/2000/svg" width="800" height="2400">
          <rect width="800" height="2400" fill="#dbeafe"/>
          <text x="40" y="120" font-size="48">slow final content</text>
        </svg>`,
      });
    });

    await page.route("**/api/v1/sessions/test-session-xlarge-5500/messages*", async (route) => {
      const now = new Date().toISOString();
      const messages = Array.from({ length: 1000 }, (_, i) => {
        const ordinal = 4500 + i;
        const isLast = ordinal === 5499;
        const content = isLast
          ? "Final response before image.\n\n![slow final content](/slow-follow-image.svg)"
          : `Message ${ordinal}`;
        return {
          id: ordinal,
          session_id: "test-session-xlarge-5500",
          ordinal,
          role: ordinal % 2 === 0 ? "user" : "assistant",
          content,
          timestamp: now,
          has_thinking: false,
          thinking_text: "",
          has_tool_use: false,
          content_length: content.length,
          model: "",
          token_usage: null,
          context_tokens: 0,
          output_tokens: 0,
          has_context_tokens: false,
          has_output_tokens: false,
          tool_calls: [],
          is_system: false,
        };
      });

      await route.fulfill({
        json: {
          messages: [...messages].reverse(),
          count: messages.length,
        },
      });
    });

    const sp = new SessionsPage(page);
    await sp.goto();
    await sp.selectFirstSession();

    await page.getByLabel("Follow latest messages").click();
    await page.locator(".message-list-scroll img").waitFor({
      state: "visible",
      timeout: 3_000,
    });

    await expect
      .poll(() => sp.scroller.evaluate((el) => el.scrollHeight - el.clientHeight - el.scrollTop), {
        timeout: 3_000,
      })
      .toBeLessThanOrEqual(8);
  });

  test("follow latest stays enabled through non-user scroll drift", async ({ page }) => {
    const sp = new SessionsPage(page);
    await sp.goto();
    await sp.selectFirstSession();

    const follow = page.getByLabel("Follow latest messages");
    await follow.click();
    await expect(follow).toHaveAttribute("aria-pressed", "true");

    await page.waitForTimeout(1100);
    await sp.scroller.evaluate((el) => {
      el.scrollTop = 0;
      el.dispatchEvent(new Event("scroll"));
    });

    await expect(follow).toHaveAttribute("aria-pressed", "true");
  });

  test("follow latest button toggles off", async ({ page }) => {
    const sp = new SessionsPage(page);
    await sp.goto();
    await sp.selectFirstSession();

    const follow = page.getByLabel("Follow latest messages");
    await expect(follow).toHaveAttribute("aria-pressed", "false");
    await follow.click();
    await expect(follow).toHaveAttribute("aria-pressed", "true");

    await follow.click();
    await expect(follow).toHaveAttribute("aria-pressed", "false");
  });

  test("follow latest toggle-off cancels queued scroll work", async ({ page }) => {
    // Older pages would keep the reader's place by scrolling down, hiding a drift to the bottom.
    await page.route("**/messages?from=*", () => {});
    const sp = new SessionsPage(page);
    await sp.goto();
    await sp.selectFirstSession();

    const follow = page.getByLabel("Follow latest messages");
    await sp.scroller.evaluate((el) => {
      el.scrollTop = 0;
      el.dispatchEvent(new Event("scroll"));
    });
    await expect
      .poll(() => sp.scroller.evaluate((el) => el.scrollTop), {
        timeout: 2_000,
      })
      .toBeLessThanOrEqual(8);

    await page.evaluate(() => {
      const win = window as FollowRafWindow;
      const originalRequest = window.requestAnimationFrame.bind(window);
      const originalCancel = window.cancelAnimationFrame.bind(window);
      let nextId = 1;
      const callbacks = new Map<number, FrameRequestCallback>();

      win.__followRaf = {
        pending: () => callbacks.size,
        flush: () => {
          const pending = [...callbacks.values()];
          callbacks.clear();
          for (const cb of pending) {
            cb(performance.now());
          }
        },
        restore: () => {
          window.requestAnimationFrame = originalRequest;
          window.cancelAnimationFrame = originalCancel;
        },
      };
      window.requestAnimationFrame = (cb: FrameRequestCallback) => {
        const id = nextId;
        nextId += 1;
        callbacks.set(id, cb);
        return id;
      };
      window.cancelAnimationFrame = (id: number) => {
        callbacks.delete(id);
      };
    });

    await follow.click();
    await expect
      .poll(() => page.evaluate(() => (window as FollowRafWindow).__followRaf!.pending()), {
        timeout: 2_000,
      })
      .toBeGreaterThan(0);

    await follow.click();
    await expect(follow).toHaveAttribute("aria-pressed", "false");

    await page.evaluate(() => {
      const raf = (window as FollowRafWindow).__followRaf!;
      raf.flush();
      raf.restore();
    });

    await expect
      .poll(() => sp.scroller.evaluate((el) => el.scrollTop), {
        timeout: 2_000,
      })
      .toBeLessThanOrEqual(8);
  });
});
