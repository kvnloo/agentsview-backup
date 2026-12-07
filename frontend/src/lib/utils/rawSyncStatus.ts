import type { RawwatchUploadStatus } from "../api/generated/index.js";
import { getLocale, m } from "../i18n/index.js";
import { formatCount, formatTimestamp } from "./format.js";

export interface RawSyncStatusLine {
  summary: string;
  detail: string;
  warn: boolean;
}

function formatBytes(value: number): string {
  const thresholds = [1 << 30, 1 << 20, 1 << 10, 1] as const;
  const units = ["gigabyte", "megabyte", "kilobyte", "byte"] as const;
  for (let i = 0; i < thresholds.length; i++) {
    const threshold = thresholds[i];
    if (threshold !== undefined && value >= threshold) {
      return new Intl.NumberFormat(getLocale(), {
        style: "unit",
        unit: units[i]!,
        unitDisplay: threshold === 1 ? "long" : "short",
        maximumFractionDigits: 1,
      }).format(value / threshold);
    }
  }
  return new Intl.NumberFormat(getLocale(), {
    style: "unit",
    unit: "byte",
    unitDisplay: "long",
    maximumFractionDigits: 0,
  }).format(0);
}

function summaryFor(status: RawwatchUploadStatus): { text: string; warn: boolean } {
  switch (status.state) {
    case "stalled":
      return {
        text: m.status_bar_raw_sync_stalled({
          hours: formatCount(status.stalled_hours ?? 0),
        }),
        warn: true,
      };
    case "config_error":
      return { text: m.status_bar_raw_sync_config_error(), warn: true };
    case "error":
      return { text: m.status_bar_raw_sync_error(), warn: true };
    case "retrying":
      return {
        text: m.status_bar_raw_sync_retrying({
          pending: formatCount(status.pending_generations),
        }),
        warn: true,
      };
    case "off_no_sync":
    case "off_archive_only":
      return { text: m.status_bar_raw_sync_off(), warn: false };
    case "starting":
      return { text: m.status_bar_raw_sync_starting(), warn: false };
    case "running": {
      const retryablePending = Math.max(status.pending_generations - status.permanent_failures, 0);
      if (status.permanent_failures > 0) {
        return {
          text: m.status_bar_raw_sync_rejected({
            count: formatCount(status.permanent_failures),
          }),
          warn: true,
        };
      }
      if (retryablePending > 0) {
        return {
          text: m.status_bar_raw_sync_uploading({
            pending: formatCount(retryablePending),
          }),
          warn: false,
        };
      }
      if (status.last_error) {
        return { text: m.status_bar_raw_sync_error(), warn: true };
      }
      return { text: m.status_bar_raw_sync_up_to_date(), warn: false };
    }
    default:
      return { text: m.status_bar_raw_sync_error(), warn: true };
  }
}

/**
 * Summarizes daemon-managed raw capture status for the status bar, or returns
 * null when daemon raw sync upload is disabled.
 */
export function rawSyncStatusLine(status: RawwatchUploadStatus | null): RawSyncStatusLine | null {
  if (!status || !status.enabled) return null;
  const { text, warn } = summaryFor(status);
  const lines: string[] = [text];
  if (status.stalled) {
    lines.push(
      m.status_bar_raw_sync_stalled_detail({
        hours: formatCount(status.stalled_hours ?? 0),
      }),
    );
  }
  if (status.state === "off_no_sync") {
    lines.push(m.status_bar_raw_sync_off_no_sync());
  } else if (status.state === "off_archive_only") {
    lines.push(m.status_bar_raw_sync_off_archive_only());
  }
  const active =
    status.state !== "off_no_sync" &&
    status.state !== "off_archive_only" &&
    status.state !== "config_error";
  if (active) {
    const never = m.status_bar_raw_sync_never();
    lines.push(
      m.status_bar_raw_sync_last_capture({
        time: status.last_capture_at ? formatTimestamp(status.last_capture_at) : never,
      }),
    );
    lines.push(
      m.status_bar_raw_sync_last_accepted({
        time: status.last_accepted_at ? formatTimestamp(status.last_accepted_at) : never,
      }),
    );
    if (
      status.outbox.limit_bytes > 0 ||
      status.pending_generations > 0 ||
      status.permanent_failures > 0
    ) {
      const used = formatBytes(status.outbox.used_bytes);
      const limit = formatBytes(status.outbox.limit_bytes);
      const pending = formatCount(status.pending_generations);
      lines.push(
        status.permanent_failures > 0
          ? m.status_bar_raw_sync_outbox_with_rejected({
              used,
              limit,
              pending,
              rejected: formatCount(status.permanent_failures),
            })
          : m.status_bar_raw_sync_outbox({ used, limit, pending }),
      );
    }
  }
  if (status.last_error) {
    lines.push(m.status_bar_raw_sync_last_error({ error: status.last_error }));
  }
  return {
    summary: text,
    detail: lines.join("\n"),
    warn: warn || status.stalled,
  };
}
