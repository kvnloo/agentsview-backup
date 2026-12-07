import { describe, expect, it } from "vite-plus/test";
import type { RawwatchUploadStatus } from "../api/generated/index.js";
import { rawSyncStatusLine } from "./rawSyncStatus.js";

function baseStatus(overrides: Partial<RawwatchUploadStatus> = {}): RawwatchUploadStatus {
  return {
    enabled: true,
    state: "running",
    pending_generations: 0,
    pending_objects: 0,
    pending_object_bytes: 0,
    outbox: { used_bytes: 0, reserved_bytes: 0, limit_bytes: 1024 * 1024 * 1024 },
    permanent_failures: 0,
    stalled: false,
    ...overrides,
  };
}

describe("rawSyncStatusLine", () => {
  it("returns null when null or disabled", () => {
    expect(rawSyncStatusLine(null)).toBeNull();
    expect(rawSyncStatusLine(baseStatus({ enabled: false, state: "disabled" }))).toBeNull();
  });

  it("summarizes up-to-date state without warning", () => {
    const line = rawSyncStatusLine(baseStatus());
    expect(line).not.toBeNull();
    expect(line!.summary).toBe("Raw sync: up to date");
    expect(line!.warn).toBe(false);
    expect(line!.detail).toContain("Last capture: Never");
    expect(line!.detail).toContain("Last accepted upload: Never");
    expect(line!.detail).toContain("Outbox: 0 bytes / 1 GB (0 pending)");
  });

  it("marks stalled and includes stall hours and last error", () => {
    const line = rawSyncStatusLine(
      baseStatus({
        state: "stalled",
        stalled: true,
        stalled_hours: 9,
        pending_generations: 3,
        permanent_failures: 1,
        last_error: "HTTP 401 (unauthorized)",
        outbox: {
          used_bytes: 2 * 1024 * 1024,
          reserved_bytes: 0,
          limit_bytes: 1024 * 1024 * 1024,
        },
      }),
    );
    expect(line!.summary).toBe("Raw sync: stalled (9h)");
    expect(line!.warn).toBe(true);
    expect(line!.detail).toContain("No successful upload in 9 hours");
    expect(line!.detail).toContain("Outbox: 2 MB / 1 GB (3 pending, 1 rejected)");
    expect(line!.detail).toContain("Last error: HTTP 401 (unauthorized)");
  });

  it("surfaces config errors as warnings without empty capture rows or server prose", () => {
    const line = rawSyncStatusLine(
      baseStatus({
        state: "config_error",
        message: "server prose should not leak",
        last_error: "raw-sync server URL must use HTTPS",
      }),
    );
    expect(line!.summary).toBe("Raw sync: config error");
    expect(line!.warn).toBe(true);
    expect(line!.detail).toContain("Last error: raw-sync server URL must use HTTPS");
    expect(line!.detail).not.toContain("server prose should not leak");
    expect(line!.detail).not.toContain("Last capture:");
  });

  it("renders localized off details for --no-sync and archive-only", () => {
    const noSync = rawSyncStatusLine(baseStatus({ state: "off_no_sync" }));
    expect(noSync!.summary).toBe("Raw sync: off");
    expect(noSync!.warn).toBe(false);
    expect(noSync!.detail).toContain("--no-sync");

    const archiveOnly = rawSyncStatusLine(baseStatus({ state: "off_archive_only" }));
    expect(archiveOnly!.summary).toBe("Raw sync: off");
    expect(archiveOnly!.detail).toContain("archive-only");
  });

  it("prioritizes permanent rejection warning even when pending_generations includes rejected items", () => {
    const line = rawSyncStatusLine(
      baseStatus({
        state: "running",
        pending_generations: 1,
        permanent_failures: 1,
      }),
    );
    expect(line!.summary).toBe("Raw sync: 1 rejected");
    expect(line!.warn).toBe(true);
  });

  it("warns when a running snapshot carries an unresolved capture error", () => {
    const line = rawSyncStatusLine(
      baseStatus({
        state: "running",
        pending_generations: 0,
        last_error: "permission denied",
      }),
    );
    expect(line!.summary).toBe("Raw sync: error");
    expect(line!.warn).toBe(true);
    expect(line!.detail).toContain("Last error: permission denied");
  });
});
