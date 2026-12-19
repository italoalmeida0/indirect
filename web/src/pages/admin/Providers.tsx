import { CatalogToolbar, CatalogState, CatalogPagination, createCatalog } from "../../catalog";
import { createSignal, For, Show, createMemo } from "solid-js";

import { api, type AuthStyle, type ProviderDto, type ProviderKeyDto, type SyncOutcome, type SyncPreview } from "../../api";
import { PageTitle } from "../../chrome";
import { usalItems } from "../../motion";
import { attachSortable } from "../../sortable";
import { Badge, Btn, Card, CheckTile, EmptyState, Icon, IconBtn, Icons, Modal, ModalField, ModalNotice, ModalSection, SecretField, Segmented, Select, StepperField, SwitchCard, TokenTagField, toast, fmtDate } from "../../ui";
import { syncSummary } from "./Models";

/** Badge view of a provider key's failover state. No-skip policy: keys are
 *  never removed from rotation automatically — `fails` is only an
 *  admin-visible health signal (reset by any success). Only an explicit
 *  `disabled` keeps a key out. */
function keyStatus(k: ProviderKeyDto): { tone: "green" | "zinc" | "amber" | "red"; label: string } {
  if (k.status === "disabled") return { tone: "zinc", label: "Disabled" };
  if (k.failCount > 0) return { tone: "amber", label: `Active · ${k.failCount} recent fail${k.failCount === 1 ? "" : "s"}` };
  return { tone: "green", label: "Active" };
}

const AUTH_STYLE_OPTIONS = [
  { value: "bearer", label: "Bearer" },
  { value: "x-api-key", label: "x-api-key" },
] as Array<{ value: AuthStyle; label: string }>;

type Cap = "openai" | "anthropic" | "responses";

interface SmokeResult {
  reachable: boolean;
  status?: number;
  latencyMs?: number;
  models?: string[];
  error?: string;
}

interface ProbeResult {
  reachable: boolean;
  status?: number;
  latencyMs?: number;
  model?: string;
  reply?: string;
  upstreamError?: string;
  error?: string;
}

export default function AdminProvidersPage() {
  const view = createCatalog<ProviderDto>({ path: "/api/admin/providers", result: "providers", label: "Providers", cards: true, sort: [
    { value: "priority:asc", label: "Fallback priority" }, { value: "name:asc", label: "Name A–Z" }, { value: "createdAt:desc", label: "Newest first" },
  ] });
  const providers = view.rows;
  const refetch = view.refresh;

  const [editing, setEditing] = createSignal<ProviderDto | "new" | null>(null);
  const [confirmDelete, setConfirmDelete] = createSignal<ProviderDto | null>(null);
  const [busy, setBusy] = createSignal(false);

  // ---- import-mode dialog (shown after creating a dual-capability provider) ----
  const [importFor, setImportFor] = createSignal<{ id: string; name: string; preview: SyncPreview } | null>(null);

  const [importBusy, setImportBusy] = createSignal(false);

  // ---- editor form ----
  const [name, setName] = createSignal("");
  const [openaiUrl, setOpenaiUrl] = createSignal("");
  const [openaiAuth, setOpenaiAuth] = createSignal<AuthStyle>("bearer");
  const [anthropicUrl, setAnthropicUrl] = createSignal("");
  const [anthropicAuth, setAnthropicAuth] = createSignal<AuthStyle>("x-api-key");
  const [responsesUrl, setResponsesUrl] = createSignal("");
  const [responsesAuth, setResponsesAuth] = createSignal<AuthStyle>("bearer");
  const protocolDescriptors = [
    { name: "OpenAI /v1", url: openaiUrl, auth: openaiAuth },
    { name: "Anthropic /v1", url: anthropicUrl, auth: anthropicAuth },
    { name: "Responses /v1", url: responsesUrl, auth: responsesAuth },
  ] as const;
  const [stripParams, setStripParams] = createSignal("");
  const [apiKey, setApiKey] = createSignal("");
  const [priority, setPriority] = createSignal("100");
  const [enabled, setEnabled] = createSignal(true);

  // ---- test modal ----
  const [testFor, setTestFor] = createSignal<ProviderDto | null>(null);
  const [smoke, setSmoke] = createSignal<Partial<Record<Cap, SmokeResult>> | null>(null);
  const [smokeBusy, setSmokeBusy] = createSignal(false);
  const [probeCap, setProbeCap] = createSignal<Cap>("openai");
  const [modelSel, setModelSel] = createSignal(""); // dropdown value
  const [modelFree, setModelFree] = createSignal(""); // manual override
  const [probe, setProbe] = createSignal<ProbeResult | null>(null);
  const [probeBusy, setProbeBusy] = createSignal(false);
  let testRequest = 0;
  let probeRequest = 0;

  const openEditor = (p: ProviderDto | "new") => {
    if (p === "new") {
      setName(""); setOpenaiUrl(""); setOpenaiAuth("bearer"); setAnthropicUrl(""); setAnthropicAuth("x-api-key"); setResponsesUrl(""); setResponsesAuth("bearer"); setStripParams("");
      setApiKey(""); setPriority("100"); setEnabled(true);
    } else {
      setName(p.name);
      setOpenaiUrl(p.openaiBaseUrl ?? "");
      setOpenaiAuth(p.openaiAuthStyle ?? "bearer");
      setAnthropicUrl(p.anthropicBaseUrl ?? "");
      setAnthropicAuth(p.anthropicAuthStyle ?? "x-api-key");
      setResponsesUrl(p.responsesBaseUrl ?? "");
      setResponsesAuth(p.responsesAuthStyle ?? "bearer");
      setStripParams((p.stripParams ?? []).join(", "));
      setApiKey("");
      setPriority(String(p.priority));
      setEnabled(p.enabled);
    }
    setEditing(p);
  };

  const save = async () => {
    setBusy(true);
    try {
      const rawPriority = priority().trim();
      const parsedPriority = rawPriority === "" ? 100 : Number(rawPriority);
      const body: Record<string, unknown> = {
        name: name().trim(),
        openaiBaseUrl: openaiUrl().trim() || null,
        openaiAuthStyle: openaiAuth(),
        anthropicBaseUrl: anthropicUrl().trim() || null,
        anthropicAuthStyle: anthropicAuth(),
        responsesBaseUrl: responsesUrl().trim() || null,
        responsesAuthStyle: responsesAuth(),
        stripParams: stripParams().split(",").map((s) => s.trim()).filter((s) => s.length > 0),
        priority: Number.isFinite(parsedPriority) ? parsedPriority : 100,
        enabled: enabled(),
      };
      if (apiKey().trim()) body.apiKey = apiKey().trim();

      if (editing() === "new") {
        const j = await api<{
          provider: ProviderDto;
          sync?: Partial<Record<string, SyncOutcome>>;
          preview?: SyncPreview;
        }>("POST", "/api/admin/providers", body);
        if (j.preview) {
          // Dual-capability: nothing imported yet — confirm below.
          setImportFor({ id: j.provider.id, name: j.provider.name, preview: j.preview });
          toast("Provider created — confirm the model import");
        } else {
          const summary = syncSummary(j.sync);
          toast(summary ? `Provider created — models: ${summary}` : "Provider created");
        }
      } else {
        await api("PATCH", `/api/admin/providers/${(editing() as ProviderDto).id}`, body);
        toast("Provider updated");
      }
      setEditing(null);
      refetch();
    } catch (e) {
      toast(e instanceof Error ? e.message : "save failed", "err");
    } finally {
      setBusy(false);
    }
  };

  const openTest = async (p: ProviderDto) => {
    const requestId = ++testRequest;
    probeRequest++;
    setTestFor(p);
    setSmoke(null);
    setProbe(null);
    setModelSel("");
    setModelFree("");
    setProbeCap(p.openaiBaseUrl ? "openai" : p.responsesBaseUrl ? "responses" : "anthropic");
    setProbe(null);
    setProbeBusy(false);
    setSmokeBusy(true);
    try {
      const j = await api<{ results: Partial<Record<Cap, SmokeResult>> }>(
        "POST",
        `/api/admin/providers/${p.id}/test`,
      );
      if (requestId === testRequest && testFor()?.id === p.id) {
        setSmoke(j.results);
      }
    } catch (e) {
      if (requestId === testRequest && testFor()?.id === p.id) {
        toast(e instanceof Error ? e.message : "test failed", "err");
      }
    } finally {
      if (requestId === testRequest) setSmokeBusy(false);
    }
  };

  const closeTest = () => {
    testRequest++;
    probeRequest++;
    setTestFor(null);
    setSmoke(null);
    setProbe(null);
    setSmokeBusy(false);
    setProbeBusy(false);
  };

  const listedModels = createMemo(() => smoke()?.[probeCap()]?.models ?? []);
  /** Manual text wins; otherwise the dropdown; otherwise the first listed model. */
  const effectiveModel = createMemo(
    () => modelFree().trim() || (listedModels().includes(modelSel()) ? modelSel() : (listedModels()[0] ?? "")),
  );

  const changeProbeCap = (value: string) => {
    probeRequest++;
    setProbeCap(value as Cap);
    setModelSel("");
    setModelFree("");
    setProbe(null);
  };

  const runProbe = async () => {
    const p = testFor();
    const cap = probeCap();
    const model = effectiveModel();
    if (!p || !model) return;
    const requestId = ++probeRequest;
    setProbeBusy(true);
    setProbe(null);
    try {
      const j = await api<{ results: Partial<Record<Cap, ProbeResult>> }>(
        "POST",
        `/api/admin/providers/${p.id}/test`,
        { cap, model },
      );
      if (requestId === probeRequest && testFor()?.id === p.id && probeCap() === cap) {
        setProbe(j.results[cap] ?? { reachable: false, error: "no result" });
      }
    } catch (e) {
      if (requestId === probeRequest && testFor()?.id === p.id) {
        setProbe({ reachable: false, error: e instanceof Error ? e.message : "probe failed" });
      }
    } finally {
      if (requestId === probeRequest) setProbeBusy(false);
    }
  };

  const [syncBusy, setSyncBusy] = createSignal<string | null>(null);
  const [deleteModels, setDeleteModels] = createSignal(false);

  // ---- upstream key management ----
  const [keyFor, setKeyFor] = createSignal<{ id: string; name: string } | null>(null);
  const [newKeyLabel, setNewKeyLabel] = createSignal("");
  const [newKeySecret, setNewKeySecret] = createSignal("");
  const [keyBusy, setKeyBusy] = createSignal(false);
  const [confirmDeleteKey, setConfirmDeleteKey] = createSignal<{ provider: ProviderDto; key: ProviderKeyDto } | null>(null);

  const addKey = async () => {
    const t = keyFor();
    if (!t || !newKeySecret().trim()) return;
    setKeyBusy(true);
    try {
      await api("POST", `/api/admin/providers/${t.id}/keys`, {
        label: newKeyLabel().trim(),
        apiKey: newKeySecret().trim(),
      });
      toast("Key added to the fallback chain");
      setKeyFor(null);
      setNewKeyLabel("");
      setNewKeySecret("");
      refetch();
    } catch (e) {
      toast(e instanceof Error ? e.message : "could not add key", "err");
    } finally {
      setKeyBusy(false);
    }
  };

  const patchKey = async (provider: ProviderDto, k: ProviderKeyDto, body: Record<string, unknown>, okMsg: string) => {
    try {
      await api("PATCH", `/api/admin/providers/${provider.id}/keys/${k.id}`, body);
      toast(okMsg);
      refetch();
    } catch (e) {
      toast(e instanceof Error ? e.message : "update failed", "err");
      refetch();
    }
  };

  const deleteKey = async () => {
    const t = confirmDeleteKey();
    if (!t) return;
    setKeyBusy(true);
    try {
      await api("DELETE", `/api/admin/providers/${t.provider.id}/keys/${t.key.id}`);
      toast("Key removed from the chain");
      setConfirmDeleteKey(null);
      refetch();
    } catch (e) {
      toast(e instanceof Error ? e.message : "delete failed", "err");
    } finally {
      setKeyBusy(false);
    }
  };

  /** Drag-and-drop callbacks (SortableJS): the reordered ids ARE the new priority. */
  const reorderKeys = (providerId: string) => async (ids: string[]) => {
    try {
      await api("POST", `/api/admin/providers/${providerId}/keys/reorder`, { ids });
    } catch (e) {
      toast(e instanceof Error ? e.message : "reorder failed", "err");
    } finally {
      refetch();
    }
  };

  const runImport = async () => {
    const t = importFor();
    if (!t) return;
    setImportBusy(true);
    try {
      const j = await api<{ sync: Partial<Record<string, SyncOutcome>> }>(
        "POST",
        `/api/admin/providers/${t.id}/sync-models`,
      );
      const summary = syncSummary(j.sync);
      toast(summary || "Model sync done");
      setImportFor(null);
      refetch();
    } catch (e) {
      toast(e instanceof Error ? e.message : "import failed", "err");
    } finally {
      setImportBusy(false);
    }
  };

  const syncModels = async (p: ProviderDto) => {
    setSyncBusy(p.id);
    try {
      const j = await api<{ sync: Partial<Record<string, SyncOutcome>> }>(
        "POST",
        `/api/admin/providers/${p.id}/sync-models`,
      );
      const summary = syncSummary(j.sync);
      toast(summary || "Model sync done");
      refetch();
    } catch (e) {
      toast(e instanceof Error ? e.message : "sync failed", "err");
    } finally {
      setSyncBusy(null);
    }
  };

  const remove = async () => {
    const p = confirmDelete();
    if (!p) return;
    setBusy(true);
    try {
      const j = await api<{ modelsOrphaned: number; modelsDeleted: number }>(
        "DELETE",
        `/api/admin/providers/${p.id}${deleteModels() ? "?deleteModels=true" : ""}`,
      );
      toast(
        j.modelsDeleted > 0
          ? `Provider + ${j.modelsDeleted} model${j.modelsDeleted === 1 ? "" : "s"} deleted`
          : j.modelsOrphaned > 0
            ? `Provider deleted — ${j.modelsOrphaned} model${j.modelsOrphaned === 1 ? "" : "s"} kept (now orphaned)`
            : "Provider deleted",
      );
      setConfirmDelete(null);
      setDeleteModels(false);
      refetch();
    } catch (e) {
      toast(e instanceof Error ? e.message : "delete failed", "err");
    } finally {
      setBusy(false);
    }
  };

  return (
    <div class="catalog-page" aria-busy={view.loading()}>
      <PageTitle
        title="Providers"
        subtitle="Manage upstream endpoints, fallback priorities and provider keys"
        right={<Btn onClick={() => openEditor("new")}><Icon name={Icons.plus} /> New provider</Btn>}
      />

      <CatalogToolbar view={view} />
      <CatalogState view={view}>      <Show when={(providers() ?? []).length > 0} fallback={
        <Card><EmptyState icon={Icons.server} title="No matching providers"
          hint="Adjust your filters or add a new upstream endpoint." /></Card>
      }>
        <div
          class="grid gap-4 min-w-0"
          {...usalItems("fade-u", 80)}
        >
          <For each={providers()}>
            {(p) => (
              <div data-id={p.id} class="min-w-0">
                <Card interactive class="min-w-0 p-4 sm:p-5">
                  <div class="flex flex-wrap items-start justify-between gap-3">
                    <div class="flex items-start gap-2 min-w-0">

                      <div class="min-w-0">
                        <div class="flex items-center gap-2 flex-wrap">
                          <span class="font-medium text-fg">{p.name}</span>
                          <Badge tone={p.enabled ? "green" : "zinc"}>{p.enabled ? "Enabled" : "Disabled"}</Badge>
                          {p.openaiBaseUrl && <Badge tone="indigo">OpenAI</Badge>}
                          {p.anthropicBaseUrl && <Badge tone="amber">Anthropic</Badge>}
                          {p.responsesBaseUrl && <Badge tone="indigo">Responses</Badge>}
                          <span class="text-xs text-fg-muted">priority {p.priority} · {p.modelCount} model{p.modelCount === 1 ? "" : "s"} · added {fmtDate(p.createdAt)}</span>
                        </div>
                        <div class="mt-2 hidden min-w-0 space-y-1 text-xs text-fg-secondary sm:block">
                          <Show when={p.openaiBaseUrl}>
                            <div class="min-w-0 break-all">
                              OpenAI: <code class="text-fg break-all">{p.openaiBaseUrl}</code>
                              <span class="text-fg-muted"> · key via {p.openaiAuthStyle === "x-api-key" ? "x-api-key" : "Bearer"}</span>
                            </div>
                          </Show>
                          <Show when={p.anthropicBaseUrl}>
                            <div class="min-w-0 break-all">
                              Anthropic: <code class="text-fg break-all">{p.anthropicBaseUrl}</code>
                              <span class="text-fg-muted"> · key via {p.anthropicAuthStyle === "x-api-key" ? "x-api-key" : "Bearer"}</span>
                            </div>
                          </Show>
                          <Show when={p.responsesBaseUrl}>
                            <div class="min-w-0 break-all">
                              Responses: <code class="text-fg break-all">{p.responsesBaseUrl}</code>
                              <span class="text-fg-muted"> · key via {p.responsesAuthStyle === "x-api-key" ? "x-api-key" : "Bearer"}</span>
                            </div>
                          </Show>
                        </div>
                      </div>
                    </div>
                    <div class="flex items-center gap-1 shrink-0">
                      <IconBtn icon={Icons.bolt} title="Test connection" onClick={() => openTest(p)} />
                      <IconBtn
                        icon={Icons.refresh}
                        title="Sync models from upstream /models"
                        disabled={syncBusy() === p.id}
                        onClick={() => syncModels(p)}
                      />
                      <IconBtn icon={Icons.edit} title="Edit" onClick={() => openEditor(p)} />
                      <IconBtn icon={Icons.trash} title="Delete provider" danger onClick={() => { setDeleteModels(false); setConfirmDelete(p); }} />
                    </div>
                  </div>

                  {/* upstream keys (fallback order) */}
                  <div class="mt-4 border-t border-line pt-3">
                    <div class="flex items-center justify-between mb-2">
                      <span class="text-xs font-medium text-fg-muted">
                        Upstream keys · fallback order
                      </span>
                      <button
                        type="button"
                        class="flex items-center gap-1 text-xs font-medium text-fg-secondary hover:text-fg transition-colors cursor-pointer"
                        onClick={() => { setNewKeyLabel(""); setNewKeySecret(""); setKeyFor({ id: p.id, name: p.name }); }}
                      >
                        <Icon name={Icons.plus} size={12} /> Add key
                      </button>
                    </div>
                    <div
                      class="space-y-1.5"
                      ref={(el) => attachSortable(el, { onReorder: reorderKeys(p.id) })}
                    >
                      <For each={p.keys}>
                        {(k) => {
                          const st = () => keyStatus(k);
                          return (
                            <div data-id={k.id} class="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1.5 rounded-xl border border-line bg-elev/40 px-2 py-1.5">
                              <span data-handle class="text-fg-muted hover:text-fg transition-colors shrink-0">
                                <Icon name={Icons.grip} size={14} />
                              </span>
                              <Badge tone={st().tone}>{st().label}</Badge>
                              <span class="min-w-0 flex-1 basis-20 text-xs text-fg font-medium truncate">{k.label || "key"}</span>
                              <span class="min-w-0 shrink-0 text-xs text-fg-muted truncate">
                                {st().tone === "green" ? "configured ✓" : st().label}
                              </span>
                              <div class="ml-auto flex items-center gap-0.5 shrink-0">
                                <Show when={k.status === "disabled" || k.failCount > 0}>
                                  <IconBtn
                                    icon={Icons.refresh}
                                    title="Clear failure counter"
                                    onClick={() => patchKey(p, k, { status: "active" }, "Failure counter cleared")}
                                  />
                                </Show>
                                <Show when={k.status === "active"}>
                                  <IconBtn
                                    icon={Icons.ban}
                                    title="Disable this key (kept for later re-enable)"
                                    onClick={() => patchKey(p, k, { status: "disabled" }, "Key disabled")}
                                  />
                                </Show>
                                <Show when={k.status === "disabled"}>
                                  <IconBtn
                                    icon={Icons.check}
                                    title="Enable this key"
                                    onClick={() => patchKey(p, k, { status: "active" }, "Key enabled")}
                                  />
                                </Show>
                                <IconBtn
                                  icon={Icons.trash}
                                  title={p.keys.length <= 1 ? "A provider needs at least one upstream key" : "Remove key"}
                                  danger
                                  disabled={p.keys.length <= 1}
                                  onClick={() => setConfirmDeleteKey({ provider: p, key: k })}
                                />
                              </div>
                            </div>
                          );
                        }}
                      </For>
                    </div>
                  </div>
                </Card>
              </div>
            )}
          </For>
        </div>
      </Show><CatalogPagination view={view} /></CatalogState>

      {/* editor modal */}
      <Modal
        open={!!editing()}
        onClose={() => setEditing(null)}
        title={editing() === "new" ? "New provider" : `Edit ${name()}`}
        width="max-w-xl"
        footer={
          <>
            <Btn
              variant="outline"
              size="sm"
              onClick={() => setEditing(null)}
            >
              Cancel
            </Btn>
            <Btn
              size="sm"
              onClick={save}
              disabled={
                busy() ||
                !name().trim() ||
                (!openaiUrl().trim() && !anthropicUrl().trim() && !responsesUrl().trim())
              }
            >
              {busy() ? "Saving…" : "Save provider"}
            </Btn>
          </>
        }
      >
        <div class="space-y-5">
          {/* Exclusive Vendor Blueprint Deck & Live Protocol Capability Matrix */}
          <div class="rounded-xl border border-line bg-surface-subtle p-3.5 space-y-3" aria-hidden="true">
            <div class="flex items-center justify-between gap-2 flex-wrap">
              <span class="text-xs font-medium text-fg">Upstream Vendor Blueprints</span>
              <span class="text-[11px] font-mono text-accent">
                {[openaiUrl().trim(), anthropicUrl().trim(), responsesUrl().trim()].filter(Boolean).length} of 3 protocols wired
              </span>
            </div>
            <div class="grid grid-cols-2 sm:grid-cols-4 gap-1.5">
              <For
                each={[
                  {
                    label: "OpenAI",
                    sub: "Chat + Responses",
                    oUrl: "https://api.openai.com/v1",
                    oAuth: "bearer" as AuthStyle,
                    aUrl: "",
                    aAuth: "x-api-key" as AuthStyle,
                    rUrl: "https://api.openai.com/v1",
                    rAuth: "bearer" as AuthStyle,
                  },
                  {
                    label: "Anthropic",
                    sub: "Messages /v1",
                    oUrl: "",
                    oAuth: "bearer" as AuthStyle,
                    aUrl: "https://api.anthropic.com/v1",
                    aAuth: "x-api-key" as AuthStyle,
                    rUrl: "",
                    rAuth: "bearer" as AuthStyle,
                  },
                  {
                    label: "OpenRouter",
                    sub: "Unified Router",
                    oUrl: "https://openrouter.ai/api/v1",
                    oAuth: "bearer" as AuthStyle,
                    aUrl: "https://openrouter.ai/api/v1",
                    aAuth: "bearer" as AuthStyle,
                    rUrl: "",
                    rAuth: "bearer" as AuthStyle,
                  },
                  {
                    label: "Local / vLLM",
                    sub: "OpenAI compat",
                    oUrl: "http://127.0.0.1:8000/v1",
                    oAuth: "bearer" as AuthStyle,
                    aUrl: "",
                    aAuth: "x-api-key" as AuthStyle,
                    rUrl: "",
                    rAuth: "bearer" as AuthStyle,
                  },
                ]}
              >
                {(bp) => (
                  <button
                    type="button"
                    tabIndex={-1}
                    onClick={() => {
                      if (!name().trim()) setName(bp.label);
                      setOpenaiUrl(bp.oUrl);
                      setOpenaiAuth(bp.oAuth);
                      setAnthropicUrl(bp.aUrl);
                      setAnthropicAuth(bp.aAuth);
                      setResponsesUrl(bp.rUrl);
                      setResponsesAuth(bp.rAuth);
                    }}
                    class="rounded-lg border border-line bg-surface hover:border-accent/45 p-2 text-left transition-all cursor-pointer"
                  >
                    <div class="text-xs font-medium text-fg">{bp.label}</div>
                    <div class="text-[10px] font-mono text-fg-muted mt-0.5">{bp.sub}</div>
                  </button>
                )}
              </For>
            </div>

            {/* 3-Protocol Live Status Strip */}
            <div class="grid grid-cols-3 gap-1.5 pt-1 text-[11px] font-mono">
              <For each={protocolDescriptors}>
                {(proto) => {
                  const configured = () => Boolean(proto.url().trim());
                  return (
                    <div
                      class={`rounded-lg border px-2.5 py-1.5 ${
                        configured()
                          ? "border-accent/40 bg-accent-subtle text-accent-strong"
                          : "border-line bg-surface/50 text-fg-muted"
                      }`}
                    >
                      <div class="flex items-center justify-between gap-1">
                        <span class="truncate font-medium">{proto.name}</span>
                        <span>{configured() ? "●" : "○"}</span>
                      </div>
                      <div class="text-[10px] truncate opacity-80 mt-0.5">
                        {configured() ? `${proto.auth()}` : "unconfigured"}
                      </div>
                    </div>
                  );
                }}
              </For>
            </div>
          </div>

          <ModalSection title="General">
            <div class="space-y-3.5">
              <ModalField label="Provider name">
                <input
                  type="text"
                  value={name()}
                  onInput={(e) => setName(e.currentTarget.value)}
                  placeholder="e.g. OpenAI Direct"
                  class="ui-field"
                />
              </ModalField>

              <SwitchCard
                checked={enabled()}
                onChange={setEnabled}
                title="Active in routing"
                description="When disabled, this provider and its models are skipped during failover."
              />

              <StepperField
                label="Priority"
                ariaLabel="Priority"
                min={0}
                max={10000}
                step={5}
                unit="tier"
                value={priority()}
                onInput={setPriority}
                hint="Lower number = preferred in failover cascades."
                presets={[
                  { label: "0 · Primary", value: "0" },
                  { label: "10 · Secondary", value: "10" },
                  { label: "50 · Backup", value: "50" },
                  { label: "100 · Last", value: "100" },
                ]}
              />
            </div>
          </ModalSection>

          <ModalSection title="Protocol Endpoints">
            <div class="space-y-3.5 rounded-xl border border-line bg-surface-subtle p-3.5">
              <div class="space-y-2">
                <ModalField label="OpenAI-compatible base URL">
                  <input
                    type="text"
                    value={openaiUrl()}
                    onInput={(e) => setOpenaiUrl(e.currentTarget.value)}
                    placeholder="https://api.openai.com/v1"
                    class="ui-field font-mono"
                  />
                </ModalField>
                <div class="flex items-center justify-between gap-3 pt-0.5">
                  <span class="text-xs text-fg-secondary">Auth style</span>
                  <Segmented value={openaiAuth()} onChange={setOpenaiAuth} options={AUTH_STYLE_OPTIONS} />
                </div>
              </div>

              <div class="space-y-2 pt-3 border-t border-line">
                <ModalField label="Anthropic-compatible base URL">
                  <input
                    type="text"
                    value={anthropicUrl()}
                    onInput={(e) => setAnthropicUrl(e.currentTarget.value)}
                    placeholder="https://api.anthropic.com/v1"
                    class="ui-field font-mono"
                  />
                </ModalField>
                <div class="flex items-center justify-between gap-3 pt-0.5">
                  <span class="text-xs text-fg-secondary">Auth style</span>
                  <Segmented value={anthropicAuth()} onChange={setAnthropicAuth} options={AUTH_STYLE_OPTIONS} />
                </div>
              </div>

              <div class="space-y-2 pt-3 border-t border-line">
                <ModalField label="Responses API base URL">
                  <input
                    type="text"
                    value={responsesUrl()}
                    onInput={(e) => setResponsesUrl(e.currentTarget.value)}
                    placeholder="https://provider.example.com/v1"
                    class="ui-field font-mono"
                  />
                </ModalField>
                <div class="flex items-center justify-between gap-3 pt-0.5">
                  <span class="text-xs text-fg-secondary">Auth style</span>
                  <Segmented value={responsesAuth()} onChange={setResponsesAuth} options={AUTH_STYLE_OPTIONS} />
                </div>
              </div>
            </div>
          </ModalSection>

          <ModalSection title="Credentials & Filters">
            <div class="space-y-3.5">
              <Show when={editing() === "new"}>
                <SecretField
                  label="Upstream API key"
                  ariaLabel="Upstream API key"
                  value={apiKey()}
                  onInput={setApiKey}
                  placeholder="sk-…"
                  hint="Encrypted with AES-256-GCM. Additional keys can be added after saving."
                />
              </Show>

              <TokenTagField
                label="Blocked parameters"
                ariaLabel="Blocked parameters"
                value={stripParams()}
                onInput={setStripParams}
                placeholder="e.g. temperature, max_tokens"
                hint="Comma-separated query/body keys stripped before forwarding upstream."
                suggestions={[
                  "temperature",
                  "top_p",
                  "max_tokens",
                  "frequency_penalty",
                  "presence_penalty",
                  "reasoning_effort",
                  "parallel_tool_calls",
                ]}
              />
            </div>
          </ModalSection>
        </div>
      </Modal>

      {/* test modal */}
      <Modal
        open={!!testFor()}
        onClose={closeTest}
        title={`Test ${testFor()?.name ?? ""}`}
        subtitle="Verify upstream network reachability, latency, and live chat probe response."
        width="max-w-xl"
        footer={
          <Btn
            variant="outline"
            size="sm"
            onClick={closeTest}
          >
            Close
          </Btn>
        }
      >
        <div class="space-y-6">
          <ModalSection
            title="Endpoint Smoke Test"
            subtitle="Automatic ping to check health and query available models."
          >
            <Show when={!smokeBusy()} fallback={<div class="text-xs text-fg-secondary py-2">Probing endpoints…</div>}>
              <Show when={smoke()} fallback={<div class="text-xs text-fg-secondary py-2">No response data</div>}>
                {(s) => (
                  <div class="flex flex-wrap gap-2 pt-1">
                    <For each={Object.entries(s()) as Array<[Cap, SmokeResult]>}>
                      {([cap, r]) => (
                        <Badge tone={r.reachable && (r.status ?? 500) < 400 ? "green" : "red"}>
                          {cap}: {r.reachable
                            ? `HTTP ${r.status} · ${r.latencyMs}ms · ${r.models?.length ?? 0} models`
                            : `unreachable${r.error ? ` (${r.error})` : ""}`}
                        </Badge>
                      )}
                    </For>
                  </div>
                )}
              </Show>
            </Show>
          </ModalSection>

          <ModalSection
            title="Interactive Chat Probe"
            subtitle="Sends a live turn upstream to test credentials and streaming responses."
          >
            <div class="rounded-xl border border-line bg-surface-subtle p-4 space-y-3.5">
              <Show when={(["openai", "anthropic", "responses"] as const).filter((c) => testFor()?.[`${c}BaseUrl` as const]).length > 1}>
                <Segmented
                  value={probeCap()}
                  onChange={changeProbeCap}
                  options={(["openai", "anthropic", "responses"] as const)
                    .filter((c) => testFor()?.[`${c}BaseUrl` as const])
                    .map((c) => ({ value: c, label: c === "openai" ? "OpenAI" : c === "anthropic" ? "Anthropic" : "Responses" }))}
                />
              </Show>
              <Show when={listedModels().length > 0}>
                <Select
                  label="Model from /models"
                  value={effectiveModel()}
                  onChange={setModelSel}
                  options={listedModels().map((m) => ({ value: m, label: m }))}
                />
              </Show>
              <ModalField
                label={listedModels().length > 0 ? "…or specify a model ID" : "Model ID"}
                hint={
                  listedModels().length > 0
                    ? "Typing here overrides the dropdown selection above"
                    : "Model list was empty, enter the ID manually"
                }
              >
                <input
                  type="text"
                  value={modelFree()}
                  onInput={(e) => setModelFree(e.currentTarget.value)}
                  placeholder="e.g. gpt-4o-mini / claude-3-5-sonnet"
                  class="ui-field font-mono"
                />
              </ModalField>

              <div class="flex justify-end pt-1">
                <Btn
                  size="sm"
                  onClick={runProbe}
                  disabled={probeBusy() || !effectiveModel()}
                >
                  {probeBusy() ? "Sending…" : "Send Hello Probe"}
                </Btn>
              </div>

              <Show when={probe()}>
                {(r) => (
                  <div
                    class={`rounded-xl border px-3.5 py-3 text-xs anim-fade-in ${
                      r().reachable && (r().status ?? 500) < 400
                        ? "border-success/35 bg-success-subtle"
                        : "border-danger/35 bg-danger-subtle"
                    }`}
                  >
                    <Show
                      when={r().reachable && (r().status ?? 500) < 400}
                      fallback={
                        <div class="text-danger">
                          {r().reachable
                            ? `HTTP ${r().status}: ${r().upstreamError ?? "upstream rejected the request"}`
                            : `Unreachable: ${r().error ?? "unknown error"}`}
                        </div>
                      }
                    >
                      <div class="text-success font-medium">
                        OK · {r().latencyMs}ms · model {r().model}
                      </div>
                      <Show when={r().reply}>
                        <div class="text-fg mt-1.5 font-mono text-xs leading-relaxed bg-surface-subtle p-2.5 rounded-lg border border-line/40">
                          “{r().reply}”
                        </div>
                      </Show>
                    </Show>
                  </div>
                )}
              </Show>
            </div>
          </ModalSection>
        </div>
      </Modal>

      {/* import-mode dialog (dual-capability provider just created) */}
      <Modal
        open={!!importFor()}
        onClose={() => setImportFor(null)}
        title={`Import models · ${importFor()?.name ?? ""}`}
        subtitle="Upstream model preview detected from endpoint. Models will be registered into the gateway registry."
        width="max-w-lg"
        footer={
          <>
            <Btn
              variant="outline"
              size="sm"
              onClick={() => setImportFor(null)}
            >
              Skip for now
            </Btn>
            <Btn
              size="sm"
              onClick={runImport}
              disabled={importBusy()}
            >
              {importBusy() ? "Importing…" : "Import models"}
            </Btn>
          </>
        }
      >
        <div class="space-y-4">
          <p class="text-xs text-fg-secondary leading-relaxed">
            The upstream endpoints returned the following model counts. Duplicates between protocols will be unified:
          </p>
          <div class="flex flex-wrap gap-2">
            <For each={(["openai", "anthropic"] as const).filter((c) => !!importFor()?.preview[c])}>
              {(c) => {
                const r = () => importFor()!.preview[c]!;
                return (
                  <Badge tone={r().error ? "red" : "zinc"}>
                    {c}: {r().error ? `failed (${r().error})` : `${r().count} models`}
                  </Badge>
                );
              }}
            </For>
            <Show when={importFor()?.preview.common != null}>
              <Badge tone="indigo">{importFor()!.preview.common} listed by both</Badge>
            </Show>
          </div>
        </div>
      </Modal>

      {/* add-key modal */}
      <Modal
        open={!!keyFor()}
        onClose={() => setKeyFor(null)}
        title={`Add upstream key · ${keyFor()?.name ?? ""}`}
        subtitle="Add a fallback key to this provider's credential pool. Keys rotate automatically upon rate limits."
        width="max-w-lg"
        footer={
          <>
            <Btn
              variant="outline"
              size="sm"
              onClick={() => setKeyFor(null)}
            >
              Cancel
            </Btn>
            <Btn
              size="sm"
              onClick={addKey}
              disabled={keyBusy() || !newKeySecret().trim()}
            >
              {keyBusy() ? "Adding…" : "Add key"}
            </Btn>
          </>
        }
      >
        <div class="space-y-4">
          {/* Exclusive Key Rotation Pool Slot Visualizer */}
          <div class="rounded-xl border border-line bg-surface-subtle p-3 space-y-2" aria-hidden="true">
            <div class="flex items-center justify-between text-[11px] text-fg-muted">
              <span class="tracking-wider font-medium">Failover Credential Pool</span>
              <span class="font-mono text-accent">Auto-rotates on HTTP 429 / 402</span>
            </div>
            <div class="flex items-center gap-1.5 text-xs font-mono overflow-x-auto py-0.5">
              <span class="px-2 py-1 rounded border border-line bg-surface text-fg-secondary shrink-0">
                Existing Pool
              </span>
              <span class="text-fg-muted shrink-0">──▸</span>
              <span class="px-2.5 py-1 rounded border border-accent/45 bg-accent-subtle text-accent-strong font-medium shrink-0">
                + {newKeyLabel().trim() || "new-fallback-key"}
              </span>
            </div>
          </div>

          <ModalField label="Key label (optional)">
            <input
              type="text"
              value={newKeyLabel()}
              onInput={(e) => setNewKeyLabel(e.currentTarget.value)}
              placeholder="e.g. backup billing account, tier-2 pool"
              class="ui-field"
            />
          </ModalField>

          <SecretField
            label="Upstream API key"
            ariaLabel="Upstream API key"
            value={newKeySecret()}
            onInput={setNewKeySecret}
            placeholder="sk-…"
            hint="Appended to the end of the fallback chain. Drag up on the provider card to prioritize."
          />
        </div>
      </Modal>

      {/* delete-key confirm */}
      <Modal
        open={!!confirmDeleteKey()}
        onClose={() => setConfirmDeleteKey(null)}
        title="Remove upstream key"
        subtitle="Remove this credential from the provider's fallback pool."
        width="max-w-lg"
        footer={
          <>
            <Btn
              variant="outline"
              size="sm"
              onClick={() => setConfirmDeleteKey(null)}
            >
              Cancel
            </Btn>
            <Btn
              variant="danger"
              size="sm"
              onClick={deleteKey}
              disabled={keyBusy()}
            >
              Remove key
            </Btn>
          </>
        }
      >
        <div class="space-y-4">
          <ModalNotice tone="warn" title="Confirm key removal">
            Remove <strong class="text-fg">{confirmDeleteKey()?.key.label || "this key"}</strong> from{" "}
            <strong class="text-fg">{confirmDeleteKey()?.provider.name}</strong>'s fallback chain?
          </ModalNotice>
          <div class="rounded-xl border border-line bg-surface-subtle p-3.5 space-y-2 text-xs text-fg-secondary">
            <div class="font-medium text-fg">Key removal impact:</div>
            <ul class="list-disc list-inside space-y-1 text-fg-secondary pl-1">
              <li>This credential is deleted from SQLite and cannot be used in failover cascades.</li>
              <li>Requests currently in flight will finish normally.</li>
              <li>Other keys in this provider pool remain active.</li>
            </ul>
          </div>
        </div>
      </Modal>

      {/* delete confirm */}
      <Modal
        open={!!confirmDelete()}
        onClose={() => setConfirmDelete(null)}
        title="Delete provider"
        subtitle="Remove this provider and take down its upstream endpoints."
        width="max-w-lg"
        footer={
          <>
            <Btn
              variant="outline"
              size="sm"
              onClick={() => setConfirmDelete(null)}
            >
              Cancel
            </Btn>
            <Btn
              variant="danger"
              size="sm"
              onClick={remove}
              disabled={busy()}
            >
              Delete provider
            </Btn>
          </>
        }
      >
        <div class="space-y-4">
          <ModalNotice tone="danger" title="Confirm provider deletion">
            Delete <strong class="text-fg">{confirmDelete()?.name}</strong>? Upstream proxy requests for its capabilities
            will fail until another enabled provider covers them.
          </ModalNotice>
          <Show when={(confirmDelete()?.modelCount ?? 0) > 0}>
            <CheckTile
              checked={deleteModels()}
              onChange={setDeleteModels}
              tone="danger"
              title={`Also delete its ${confirmDelete()?.modelCount} registered model${(confirmDelete()?.modelCount ?? 0) === 1 ? "" : "s"}`}
              description='If unchecked, models are kept and become orphaned (badge "no provider") so you can re-link them in the Models tab.'
            />
          </Show>
        </div>
      </Modal>
    </div>
  );
}
