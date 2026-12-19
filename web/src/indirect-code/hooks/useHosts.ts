import { createEffect, createMemo, createSignal } from "solid-js";
import { api, type RemoteHostDto } from "../../api";

function areRemoteHostsEqual(a: RemoteHostDto, b: RemoteHostDto): boolean {
  if (a === b) return true;
  return (
    a.id === b.id &&
    a.userId === b.userId &&
    a.name === b.name &&
    a.hostname === b.hostname &&
    a.os === b.os &&
    a.arch === b.arch &&
    a.apiKeyId === b.apiKeyId &&
    a.status === b.status &&
    a.lastSeenAt === b.lastSeenAt &&
    a.createdAt === b.createdAt
  );
}

/** Hosts + indirect pairing (extracted verbatim from RemoteCodePage). */
export function createHosts(opts: {
  toast: (message: string, kind?: "ok" | "err") => void;
  showConfirm: (o: { title?: string; message?: string; confirmText?: string; cancelText?: string; danger?: boolean }) => Promise<boolean>;
  /** After successful removal: the page releases the host mirror. */
  onHostRemoved?: (id: string) => void;
  reconnect?: (hostId: string) => void;
}) {
  const [hosts, setHosts] = createSignal<RemoteHostDto[]>([]);
  const [activeHostId, setActiveHostId] = createSignal<string>((() => {
    try {
      return localStorage.getItem("llmgw-rc-active-host") || "";
    } catch {
      return "";
    }
  })());
  const [hostMenuOpen, setHostMenuOpen] = createSignal(false);
  // Which host-card instance opened the menu (each HostCard owns a local
  // id). The card renders twice at once — sidebar bottom + full-screen
  // update overlay — sharing one `let hostBtn` meant the last-rendered
  // card stole the anchor and the open menu jumped to the hidden card
  // ("lá em cima" after update/host switch). Each card now anchors its
  // own menu and only shows it when IT is the opener.
  const [hostMenuAnchor, setHostMenuAnchor] = createSignal<string | null>(null);

  createEffect(() => {
    const hid = activeHostId();
    if (hid) {
      try {
        localStorage.setItem("llmgw-rc-active-host", hid);
      } catch {}
    }
  });

  const activeHost = createMemo(() => {
    const list = hosts();
    if (!Array.isArray(list) || list.length === 0) return null;
    return list.find((h) => h.id === activeHostId()) ?? list[0] ?? null;
  });

  async function loadHosts() {
    try {
      const res = await api<{ success: boolean; hosts: RemoteHostDto[] }>(
        "GET",
        "/api/indirect-code/hosts",
      );
      const list = Array.isArray(res?.hosts) ? res.hosts : [];
      setHosts((prev) => {
        if (prev.length === 0 && list.length === 0) return prev;
        const byId = new Map(prev.map((h) => [h.id, h]));
        let allSame = prev.length === list.length;
        const merged = list.map((h, idx) => {
          const old = byId.get(h.id);
          if (old && areRemoteHostsEqual(old, h)) {
            if (prev[idx] !== old) allSame = false;
            return old;
          }
          allSame = false;
          return h;
        });
        return allSame ? prev : merged;
      });
      if (list.length > 0) {
        const savedHostId = (() => {
          try { return localStorage.getItem("llmgw-rc-active-host") || ""; } catch { return ""; }
        })();
        const currentId = activeHostId();
        const targetHost = (savedHostId && list.find((h) => h.id === savedHostId))
          || (currentId && list.find((h) => h.id === currentId))
          || list.find((h) => h.status === "online")
          || list[0];
        setActiveHostId(targetHost.id);
      } else {
        setActiveHostId("");
      }
    } catch (e: any) {
      console.warn("Failed to load remote hosts:", e);
    }
  }

  async function removeHost() {
    const host = activeHost();
    if (!host) return;
    setHostMenuOpen(false);
    const confirmed = await opts.showConfirm({
      title: `Remove ${host.name || host.hostname || "host"}?`,
      message: "This disconnects the host and revokes its access. Conversations and project files remain on that machine. If the host is offline right now, it will disconnect automatically the next time it tries to reconnect. You can pair it again anytime.",
      confirmText: "Remove host", danger: true,
    });
    if (!confirmed) return;
    try {
      await api("DELETE", `/api/indirect-code/hosts/${encodeURIComponent(host.id)}`);
      await loadHosts();
      opts.onHostRemoved?.(host.id);
    } catch (error: any) { opts.toast(error?.message || "Could not remove host", "err"); }
  }

  function noteHostStatus(hostId: string | undefined, status: string | undefined) {
    if (hostId && status) {
      setHosts((prev) => {
        let changed = false;
        const next = prev.map((h) => {
          if (h.id !== hostId || h.status === status) return h;
          changed = true;
          return { ...h, status: status as RemoteHostDto["status"] };
        });
        return changed ? next : prev;
      });
    }
  }
  function markActiveHostOffline() {
    const activeId = activeHostId();
    if (!activeId) return;
    setHosts((prev) => {
      let changed = false;
      const next = prev.map((h) => {
        if (h.id !== activeId || h.status === "offline") return h;
        changed = true;
        return { ...h, status: "offline" as const };
      });
      return changed ? next : prev;
    });
  }

  function reconnect() {
    void loadHosts();
    const hid = activeHostId();
    if (hid && opts.reconnect) {
      opts.reconnect(hid);
    }
  }

  return {
    hosts, activeHostId, setActiveHostId, activeHost,
    hostMenuOpen, setHostMenuOpen, hostMenuAnchor, setHostMenuAnchor,
    loadHosts, removeHost, noteHostStatus, markActiveHostOffline, reconnect,
  };
}

export type Hosts = ReturnType<typeof createHosts>;
