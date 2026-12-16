import { batch, createEffect, createSignal, Show } from "solid-js";
import { Icon as Iconify } from "../../components/icon";
import { Alert, Spinner } from "../../ds/components/controls";
import { Button } from "../../ds/components/button";
import { Dialog } from "../../ds/components/dialog";
import { useHost, usePluginsCtx } from "../ctx";
import type { McpServerDetail, McpServerSummary } from "../types";
import { McpServerEditorForm } from "../components/plugins/McpServerEditorForm";

const EDIT_MCP_FORM_ID = "edit-mcp-server-form";

export function EditMcpServerModal() {
  const p = usePluginsCtx();
  const h = useHost();

  const [fetchState, setFetchState] = createSignal<"idle" | "loading" | "ready" | "error">("idle");
  const [fetchError, setFetchError] = createSignal("");
  const [loadedDetail, setLoadedDetail] = createSignal<McpServerDetail | null>(null);
  const [loadSeq, setLoadSeq] = createSignal(0);
  const [formActionState, setFormActionState] = createSignal({
    submitting: false,
    saveDisabled: false,
  });
  let activeSeq = 0;

  const editing = () => p.editingMcpServer();
  const hostOnline = () => h.activeHost?.()?.status === "online" && h.wsOpen();

  const loadFreshDetail = async (srv: McpServerSummary) => {
    const seq = ++activeSeq;
    batch(() => {
      setFetchState("loading");
      setFetchError("");
      setLoadedDetail(null);
      setFormActionState({ submitting: false, saveDisabled: false });
    });
    const result = await p.fetchMcpServerDetail(srv.id, true);
    if (seq !== activeSeq) return;
    if (result) {
      batch(() => {
        setLoadedDetail(result);
        setLoadSeq((v) => v + 1);
        setFetchState("ready");
        setFetchError("");
      });
    } else {
      batch(() => {
        setLoadedDetail(null);
        setFetchState("error");
        setFetchError(
          p.mcpDetailErrors()[srv.id] ||
            (hostOnline()
              ? "Could not load server configuration from the host."
              : "Host is offline. Reconnect and retry to edit this server."),
        );
      });
    }
  };

  createEffect(() => {
    const srv = editing();
    if (!srv) {
      activeSeq++;
      batch(() => {
        setFetchState("idle");
        setFetchError("");
        setLoadedDetail(null);
        setFormActionState({ submitting: false, saveDisabled: false });
      });
      return;
    }
    void loadFreshDetail(srv);
  });

  const errorText = () => {
    const srv = editing();
    return fetchError() || (srv ? p.mcpDetailErrors()[srv.id] ?? "" : "");
  };

  return (
    <Dialog
      open={editing() !== null}
      onClose={() => { if (!formActionState().submitting) p.closeEditMcpModal(); }}
      title={editing() ? `Edit MCP server: ${editing()!.name}` : "Edit MCP server"}
      description="Update command, endpoint, headers, or tool defaults for this standalone server."
      width="max-w-2xl"
      footer={
        fetchState() === "ready" && loadedDetail() ? (
          <div class="flex flex-wrap items-center justify-end gap-2">
            <Button
              variant="ghost"
              size="sm"
              disabled={formActionState().submitting}
              onClick={p.closeEditMcpModal}
            >
              Cancel
            </Button>
            <Button
              type="submit"
              form={EDIT_MCP_FORM_ID}
              variant="primary"
              size="sm"
              loading={formActionState().submitting}
              disabled={formActionState().saveDisabled}
            >
              Save server
            </Button>
          </div>
        ) : undefined
      }
    >
      <Show
        when={fetchState() !== "loading"}
        fallback={
          <div class="flex items-center justify-center gap-2 py-10 text-xs text-fg-muted">
            <Spinner class="w-4 h-4 text-accent" />
            <span>Loading server configuration…</span>
          </div>
        }
      >
        <Show
          when={fetchState() === "ready" && loadedDetail()}
          fallback={
            <div class="space-y-3 py-2">
              <Alert tone="danger" title="Could not load server configuration">
                <span class="text-xs">
                  {errorText() || "Server configuration could not be retrieved from the host."}
                </span>
              </Alert>
              <div class="flex items-center justify-end gap-2">
                <Button variant="secondary" size="sm" onClick={p.closeEditMcpModal}>
                  Close
                </Button>
                <Button
                  variant="primary"
                  size="sm"
                  disabled={!hostOnline() || !editing()}
                  onClick={() => {
                    const srv = editing();
                    if (srv) void loadFreshDetail(srv);
                  }}
                >
                  <Iconify icon="lucide:refresh-cw" size={13} />
                  <span>Retry</span>
                </Button>
              </div>
            </div>
          }
        >
          {(freshDetail) => (
            <McpServerEditorForm
              mode="edit"
              initial={freshDetail()}
              detailVersion={loadSeq()}
              hostOnline={hostOnline}
              formId={EDIT_MCP_FORM_ID}
              hideActions
              onActionStateChange={setFormActionState}
              onSaved={() => p.closeEditMcpModal()}
              onCancel={p.closeEditMcpModal}
            />
          )}
        </Show>
      </Show>
    </Dialog>
  );
}
