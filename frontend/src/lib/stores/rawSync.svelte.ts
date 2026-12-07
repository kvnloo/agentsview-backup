import { DaemonService, type RawwatchUploadStatus } from "../api/generated/index";
import { ApiError, getServerUrl } from "../api/runtime.js";

class RawSyncStatusStore {
  status: RawwatchUploadStatus | null = $state(null);
  private server: string | null = null;
  private unsupported = false;

  async load() {
    const server = getServerUrl();
    if (server !== this.server) {
      this.server = server;
      this.unsupported = false;
      this.status = null;
    }
    if (this.unsupported) return;
    try {
      const next = await DaemonService.getApiV1DaemonRawSync();
      if (getServerUrl() !== server) return;
      this.status = next;
    } catch (error) {
      if (getServerUrl() !== server) return;
      if (error instanceof ApiError && error.status === 404) {
        this.unsupported = true;
        this.status = null;
        return;
      }
      console.warn("Failed to load raw-sync status:", error);
    }
  }
}

export const rawSyncStatus = new RawSyncStatusStore();
