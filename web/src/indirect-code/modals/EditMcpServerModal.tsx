import { createEffect, Show } from "solid-js";
import { Alert, Spinner } from "../../ds/components/controls";
import { Dialog } from "../../ds/components/dialog";
import { useHost, usePluginsCtx } from "../ctx";
import { McpServerEditorForm } from "../components/plugins/McpServerEditorForm";

export function EditMcpServerModal() {
  const p = usePluginsCtx();
  const h = useHost();

  const editing = () => p.editingMcpServer();
  const hostOnline = () => h.activeHost?.()?.status === "online" && h.wsOpen();

  createEffect(() => {
    const srv = editing();
    if (!srv) return;
    void p.fetchMcpServerDetail(srv.id, true);
  });

  const detail = () => {
    const srv = editing();
    return srv ? p.mcpDetails()[srv.id] ?? null : null;
  };
  const loading = () => {
    const srv = editing();
    return srv ? Boolean(p.mcpDetailLoading()[srv.id]) : false;
  };
  const error = () => {
    const srv = editing();
    return srv ? p.mcpDetailErrors()[srv.id] ?? "" : "";
  };

  return (
    <Dialog
      open={editing() !== null}
      onClose={p.closeEditMcpModal}
      title={editing() ? `Edit MCP server: ${editing()!.name}` : "Edit MCP server"}
      description="Update command, endpoint, headers, or tool defaults for this standalone server."
      width="max-w-2xl"
    >
      <Show
        when={!loading() || detail()}
        fallback={
          <div class="flex items-center justify-center gap-2 py-10 text-xs text-fg-muted">
            <Spinner class="w-4 h-4 text-accent" />
            <span>Loading server configuration…</span>
          </div>
        }
      >
        <Show when={error()}>
          <Alert tone="danger" class="mb-3">
            {error()}
          </Alert>
        </Show>
        <Show when={editing()}>
          <McpServerEditorForm
            mode="edit"
            initial={detail()}
            hostOnline={hostOnline}
            onSaved={() => p.closeEditMcpModal()}
            onCancel={p.closeEditMcpModal}
          />
        </Show>
      </Show>
    </Dialog>
  );
}
