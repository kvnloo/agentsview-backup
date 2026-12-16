import { describe, it, expect } from "vite-plus/test";
import { buildDisplayItems, splitAtSeams } from "./display-items.js";
import { hasVisibleSegments } from "./content-parser.js";
import type { DbMessage as Message } from "../api/generated/index.js";

let nextId = 1;

function msg(overrides: Partial<Message> & { content: string }): Message {
  return {
    has_context_tokens: false,
    has_output_tokens: false,
    id: nextId++,
    session_id: "s1",
    ordinal: 0,
    role: "assistant",
    timestamp: "2025-02-17T21:04:00Z",
    has_thinking: false,
    thinking_text: "",
    has_tool_use: false,
    content_length: overrides.content.length,
    model: "",
    token_usage: null,
    context_tokens: 0,
    output_tokens: 0,
    is_system: false,
    ...overrides,
  };
}

function toolMsg(ordinal: number, tool = "Bash", args = "$ ls") {
  return msg({
    ordinal,
    content: `[${tool}]\n${args}`,
    has_tool_use: true,
  });
}

function textMsg(ordinal: number, content: string, role: "user" | "assistant" = "assistant") {
  return msg({
    has_context_tokens: false,
    has_output_tokens: false,
    ordinal,
    content,
    role,
  });
}

describe("buildDisplayItems", () => {
  it("returns empty array for empty input", () => {
    expect(buildDisplayItems([])).toEqual([]);
  });

  it("wraps all text messages as individual items", () => {
    const msgs = [textMsg(0, "Hello"), textMsg(1, "Hi", "user"), textMsg(2, "How can I help?")];
    const items = buildDisplayItems(msgs);
    expect(items).toHaveLength(3);
    expect(items.every((i) => i.kind === "message")).toBe(true);
  });

  it("groups all tool-only messages into one group", () => {
    const msgs = [toolMsg(0), toolMsg(1, "Read", "file.ts"), toolMsg(2, "Edit", "changes")];
    const items = buildDisplayItems(msgs);
    expect(items).toHaveLength(1);
    expect(items[0]).toMatchObject({
      kind: "tool-group",
      ordinals: [0, 1, 2],
    });
    expect(items[0]).toHaveProperty("messages.length", 3);
  });

  it("handles mixed text and tool messages", () => {
    const msgs = [
      textMsg(0, "Let me check"),
      toolMsg(1),
      toolMsg(2, "Read", "file.ts"),
      textMsg(3, "Here are the results"),
      toolMsg(4, "Edit", "changes"),
    ];
    const items = buildDisplayItems(msgs);
    expect(items).toHaveLength(4);
    expect(items[0]).toMatchObject({ kind: "message" });
    expect(items[1]).toMatchObject({
      kind: "tool-group",
      ordinals: [1, 2],
    });
    expect(items[1]).toHaveProperty("messages.length", 2);
    expect(items[2]).toMatchObject({ kind: "message" });
    expect(items[3]).toMatchObject({
      kind: "tool-group",
      ordinals: [4],
    });
    expect(items[3]).toHaveProperty("messages.length", 1);
  });

  it("keeps messages with text + tools as single messages", () => {
    const m = msg({
      ordinal: 0,
      content: "Let me explain the output.\n\n[Bash]\n$ ls",
      has_tool_use: true,
    });
    const items = buildDisplayItems([m]);
    expect(items).toHaveLength(1);
    expect(items[0]).toMatchObject({ kind: "message" });
  });

  it("user messages are always individual items", () => {
    const msgs = [
      msg({
        has_context_tokens: false,
        has_output_tokens: false,
        ordinal: 0,
        role: "user",
        content: "[Bash]\n$ ls",
        has_tool_use: true,
      }),
    ];
    const items = buildDisplayItems(msgs);
    expect(items).toHaveLength(1);
    expect(items[0]).toMatchObject({ kind: "message" });
  });

  it("uses first message timestamp for tool group", () => {
    const msgs = [
      msg({
        ordinal: 0,
        content: "[Bash]\n$ ls",
        has_tool_use: true,
        timestamp: "2025-02-17T21:04:00Z",
      }),
      msg({
        ordinal: 1,
        content: "[Read]\nfile.ts",
        has_tool_use: true,
        timestamp: "2025-02-17T21:05:00Z",
      }),
    ];
    const items = buildDisplayItems(msgs);
    expect(items[0]).toMatchObject({
      kind: "tool-group",
      timestamp: "2025-02-17T21:04:00Z",
    });
  });
});

describe("buildDisplayItems with skipToolGrouping", () => {
  it("returns empty array for empty input when skipToolGrouping is true", () => {
    expect(buildDisplayItems([], { skipToolGrouping: true })).toEqual([]);
  });

  it("emits tool-only messages as individual MessageItems when skipToolGrouping is true", () => {
    const msgs = [toolMsg(0), toolMsg(1, "Read", "file.ts"), toolMsg(2, "Edit", "changes")];
    const items = buildDisplayItems(msgs, { skipToolGrouping: true });
    expect(items).toHaveLength(3);
    expect(items.every((i) => i.kind === "message")).toBe(true);
    expect(items.map((i) => i.ordinals)).toEqual([[0], [1], [2]]);
  });

  it("does not create tool-groups when skipToolGrouping is true", () => {
    const msgs = [
      textMsg(0, "Let me check"),
      toolMsg(1),
      toolMsg(2, "Read", "file.ts"),
      textMsg(3, "Results"),
    ];
    const items = buildDisplayItems(msgs, { skipToolGrouping: true });
    expect(items).toHaveLength(4);
    expect(items.every((i) => i.kind === "message")).toBe(true);
  });

  it("still groups tool messages when skipToolGrouping is false (default)", () => {
    const msgs = [toolMsg(0), toolMsg(1, "Read", "file.ts")];
    const itemsDefault = buildDisplayItems(msgs);
    const itemsExplicit = buildDisplayItems(msgs, { skipToolGrouping: false });
    expect(itemsDefault).toHaveLength(1);
    expect(itemsDefault[0]!.kind).toBe("tool-group");
    expect(itemsExplicit).toHaveLength(1);
    expect(itemsExplicit[0]!.kind).toBe("tool-group");
  });

  it("handles mixed messages with text+tool content when skipToolGrouping is true", () => {
    const mixedMsg = msg({
      ordinal: 0,
      content: "Let me explain.\n\n[Bash]\n$ ls",
      has_tool_use: true,
    });
    const items = buildDisplayItems([mixedMsg], { skipToolGrouping: true });
    expect(items).toHaveLength(1);
    expect(items[0]!.kind).toBe("message");
  });

  it("each message retains its message reference when skipToolGrouping is true", () => {
    const t1 = toolMsg(0);
    const t2 = toolMsg(1, "Read", "file.ts");
    const items = buildDisplayItems([t1, t2], { skipToolGrouping: true });
    expect(items[0]!.kind).toBe("message");
    expect(items[1]!.kind).toBe("message");
    if (items[0]!.kind === "message" && items[1]!.kind === "message") {
      expect(items[0]!.message).toBe(t1);
      expect(items[1]!.message).toBe(t2);
    }
  });
});

describe("skipToolGrouping preserves thinking in tool-only messages", () => {
  function thinkingToolMsg(ordinal: number) {
    return msg({
      ordinal,
      content: "[Thinking]\nanalyzing...\n[/Thinking]\n[Bash]\n$ ls",
      has_tool_use: true,
      has_thinking: true,
    });
  }

  function visibilityFrom(visible: Set<string>): (type: string) => boolean {
    return (type: string) => visible.has(type);
  }

  it("thinking+tool message is grouped as tool-group by default", () => {
    const items = buildDisplayItems([thinkingToolMsg(0)]);
    expect(items).toHaveLength(1);
    expect(items[0]!.kind).toBe("tool-group");
  });

  it("individual thinking+tool message stays visible when tool hidden but thinking visible", () => {
    const items = buildDisplayItems([thinkingToolMsg(0)], { skipToolGrouping: true });
    const noTool = visibilityFrom(new Set(["user", "assistant", "thinking", "code"]));
    expect(items[0]!.kind).toBe("message");
    if (items[0]!.kind === "message") {
      expect(hasVisibleSegments(items[0]!.message, noTool)).toBe(true);
    }
  });

  it("individual thinking+tool message hidden when both tool and thinking hidden", () => {
    const items = buildDisplayItems([thinkingToolMsg(0)], { skipToolGrouping: true });
    const noToolNoThinking = visibilityFrom(new Set(["user", "assistant", "code"]));
    expect(items[0]!.kind).toBe("message");
    if (items[0]!.kind === "message") {
      expect(hasVisibleSegments(items[0]!.message, noToolNoThinking)).toBe(false);
    }
  });
});

describe("buildDisplayItems empty groups", () => {
  it("collapses each run of empty messages into one empty group", () => {
    const items = buildDisplayItems([
      textMsg(0, "Draw a bird", "user"),
      toolMsg(1),
      textMsg(2, ""),
      textMsg(3, "  \n", "user"),
      textMsg(4, "What should change?"),
      textMsg(5, "", "user"),
    ]);
    expect(items.map((item) => [item.kind, item.ordinals])).toEqual([
      ["message", [0]],
      ["tool-group", [1]],
      ["empty-group", [2, 3]],
      ["message", [4]],
      ["empty-group", [5]],
    ]);
  });

  it("collapses empty messages when tool grouping is off", () => {
    const items = buildDisplayItems([toolMsg(0), textMsg(1, ""), textMsg(2, "", "user")], {
      skipToolGrouping: true,
    });
    expect(items.map((item) => [item.kind, item.ordinals])).toEqual([
      ["message", [0]],
      ["empty-group", [1, 2]],
    ]);
  });

  it("keeps messages with thinking or a system marker out of empty groups", () => {
    const items = buildDisplayItems([
      msg({ ordinal: 0, content: "", has_thinking: true, thinking_text: "Plan the icon" }),
      msg({ ordinal: 1, content: "", has_thinking: true }),
      msg({ ordinal: 2, content: "", is_compact_boundary: true }),
      msg({ ordinal: 3, content: "", is_system: true, source_subtype: "interrupted" }),
    ]);
    expect(items.map((item) => item.kind)).toEqual(["message", "message", "message", "message"]);
  });
});

describe("splitAtSeams", () => {
  const tools = (from: number, to: number) =>
    Array.from({ length: to - from + 1 }, (_, i) =>
      msg({
        ordinal: from + i,
        content: "",
        has_tool_use: true,
        timestamp: `2025-02-17T21:04:${String(from + i).padStart(2, "0")}Z`,
        tool_calls: [{ call_index: 0, category: "", tool_name: "Read" }],
      }),
    );

  it("cuts a group at a seam into pieces with their own members, ordinals, and timestamp", () => {
    const items = buildDisplayItems(tools(10, 15));
    expect(items).toHaveLength(1);

    const pieces = splitAtSeams(items, new Set([13]));

    expect(pieces.map((item) => item.ordinals)).toEqual([
      [10, 11, 12],
      [13, 14, 15],
    ]);
    const [older, newer] = pieces as Array<{ messages: Message[]; timestamp: string }>;
    expect(older!.messages.map((m) => m.ordinal)).toEqual([10, 11, 12]);
    expect(older!.timestamp).toBe("2025-02-17T21:04:10Z");
    expect(newer!.messages.map((m) => m.ordinal)).toEqual([13, 14, 15]);
    expect(newer!.timestamp).toBe("2025-02-17T21:04:13Z");
  });

  it("cuts at two seams into three pieces", () => {
    const pieces = splitAtSeams(buildDisplayItems(tools(10, 15)), new Set([12, 14]));
    expect(pieces.map((item) => item.ordinals)).toEqual([
      [10, 11],
      [12, 13],
      [14, 15],
    ]);
  });

  it("leaves items alone when no seam falls inside them", () => {
    const items = buildDisplayItems([textMsg(1, "hi", "user"), ...tools(10, 12)]);
    // 10 is its group's first member, 99 is in no item.
    expect(splitAtSeams(items, new Set([10, 99]))).toEqual(items);
    expect(splitAtSeams(items, new Set())).toBe(items);
  });

  it("cuts an empty group the same way", () => {
    const empty = (ordinal: number) => msg({ ordinal, content: "" });
    const items = buildDisplayItems([empty(1), empty(2), empty(3)]);
    expect(items.map((item) => item.kind)).toEqual(["empty-group"]);
    const pieces = splitAtSeams(items, new Set([3]));
    expect(pieces.map((item) => [item.kind, item.ordinals])).toEqual([
      ["empty-group", [1, 2]],
      ["empty-group", [3]],
    ]);
  });

  describe("a skill merged into its prompt", () => {
    const skill = msg({
      ordinal: 4,
      role: "user",
      content: "[Skill: demo]\nbody\n[/Skill]",
      is_system: true,
      source_subtype: "skill_invocation",
    });
    const prompt = textMsg(5, "do the thing", "user");

    it("splits back into the skill row and the bare prompt when the prompt is a seam", () => {
      const items = buildDisplayItems([skill, prompt]);
      expect(items).toHaveLength(1);

      const pieces = splitAtSeams(items, new Set([5]));

      expect(pieces).toEqual([
        { kind: "message", message: skill, ordinals: [4] },
        { kind: "message", message: prompt, ordinals: [5] },
      ]);
    });

    it("stays merged when no seam marks the prompt", () => {
      const items = buildDisplayItems([skill, prompt]);
      expect(splitAtSeams(items, new Set([4, 6]))).toEqual(items);
    });
  });
});
