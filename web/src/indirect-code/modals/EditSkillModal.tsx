import { batch, createEffect, createSignal, Show } from "solid-js";
import { Icon as Iconify } from "../../components/icon";
import { Alert, Spinner } from "../../ds/components/controls";
import { Button } from "../../ds/components/button";
import { Dialog } from "../../ds/components/dialog";
import { useHost, usePluginsCtx, useUI } from "../ctx";
import type { SkillDetail } from "../types";
import type { SkillEditTarget } from "../hooks/usePlugins";
import { formatSkillLabel } from "../utils/modeSkills";
import { MetaDot } from "../components/plugins/Inventory";
import { SkillEditorForm, type SkillEditorActionState } from "../components/plugins/SkillEditorForm";

const EDIT_SKILL_FORM_ID = "edit-skill-modal-form";

export function EditSkillModal() {
  const p = usePluginsCtx();
  const h = useHost();
  const ui = useUI();

  const [fetchState, setFetchState] = createSignal<"idle" | "loading" | "ready" | "error">("idle");
  const [fetchError, setFetchError] = createSignal("");
  const [loadedDetail, setLoadedDetail] = createSignal<SkillDetail | null>(null);
  const [loadSeq, setLoadSeq] = createSignal(0);
  const [actionState, setActionState] = createSignal<SkillEditorActionState>({
    submitting: false,
    validating: false,
    saveDisabled: true,
    validateDisabled: true,
    validationStatus: "idle",
    validationSummary: "",
    validationWarnings: [],
    onValidate: () => {},
  });
  const [lastTarget, setLastTarget] = createSignal<SkillEditTarget | null>(null);
  let activeSeq = 0;

  const target = () => p.editingSkill();
  const displayTarget = () => target() ?? lastTarget();
  const hostOnline = () => h.activeHost?.()?.status === "online" && h.wsOpen();

  const loadTargetDetail = async (t: SkillEditTarget) => {
    const seq = ++activeSeq;
    if (t.mode === "create") {
      batch(() => {
        setLoadedDetail(null);
        setFetchError("");
        setFetchState("ready");
        setLoadSeq((v) => v + 1);
      });
      return;
    }
    batch(() => {
      setFetchState("loading");
      setFetchError("");
      setLoadedDetail(null);
    });
    const result = await p.fetchSkillDetail({ name: t.name, stem: t.stem }, true);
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
          hostOnline()
            ? "Could not load skill source from the host."
            : "Host is offline. Reconnect and retry to edit this skill.",
        );
      });
    }
  };

  createEffect(() => {
    const t = target();
    if (!t) {
      activeSeq++;
      return;
    }
    setLastTarget(t);
    void loadTargetDetail(t);
  });

  const dialogTitle = () => {
    const t = displayTarget();
    if (!t) return "Skill";
    if (t.mode === "create") return "New skill";
    const meta = loadedDetail() ?? (t.name ? p.skills()[t.name] : undefined);
    const label = formatSkillLabel(t.name || t.stem || "skill", meta, true);
    if (t.mode === "duplicate") return `Duplicate ${label}`;
    if (t.mode === "fix") return `Fix ${t.stem || t.name || "skill"}`;
    return `Edit ${label}`;
  };

  const dialogDescription = () => {
    const t = displayTarget();
    if (!t) return "";
    if (t.mode === "create") return "Create a custom base mode or add-on skill in JavaScript.";
    if (t.mode === "duplicate") return "Creates an independent custom skill you can edit, toggle, or delete.";
    if (t.mode === "fix") return "Fix the module and validate before saving.";
    return "Changes apply on the next turn this skill is used.";
  };

  return (
    <Dialog
      open={target() !== null}
      onClose={() => { if (!actionState().submitting) p.closeEditSkillModal(); }}
      title={dialogTitle()}
      description={dialogDescription()}
      width="max-w-3xl"
      footer={
        fetchState() === "ready" ? (
          <div class="flex w-full flex-wrap items-center justify-between gap-2">
            <div class="flex min-w-0 items-center gap-2">
              <Show when={actionState().validationStatus === "valid"}>
                <span
                  role="status"
                  class="inline-flex min-w-0 items-center gap-1.5 text-xs text-success tabular-nums"
                  data-rc-tip={
                    actionState().validationWarnings.length > 0
                      ? actionState().validationWarnings.join("\n")
                      : undefined
                  }
                >
                  <Iconify icon="lucide:circle-check" size={13} class="shrink-0" />
                  <span class="font-medium">Valid</span>
                  <Show when={actionState().validationSummary}>
                    <MetaDot />
                    <span class="truncate text-2xs text-fg-muted">
                      {actionState().validationSummary}
                    </span>
                  </Show>
                  <Show when={actionState().validationWarnings.length > 0}>
                    <MetaDot />
                    <span class="shrink-0 text-2xs text-warning">
                      {actionState().validationWarnings.length}{" "}
                      {actionState().validationWarnings.length === 1 ? "warning" : "warnings"}
                    </span>
                  </Show>
                </span>
              </Show>
              <Show when={actionState().validationStatus === "invalid"}>
                <span class="inline-flex items-center gap-1.5 text-xs text-danger">
                  <Iconify icon="lucide:circle-alert" size={13} class="shrink-0" />
                  <span>Validation failed</span>
                </span>
              </Show>
            </div>
            <div class="flex flex-wrap items-center justify-end gap-2 ml-auto">
              <Button
                variant="ghost"
                size="sm"
                disabled={actionState().submitting}
                onClick={p.closeEditSkillModal}
              >
                Cancel
              </Button>
              <Button
                variant={actionState().validationStatus === "valid" ? "ghost" : "secondary"}
                size="sm"
                loading={actionState().validating}
                disabled={actionState().validateDisabled}
                onClick={() => actionState().onValidate()}
              >
                Validate
              </Button>
              <Button
                type="submit"
                form={EDIT_SKILL_FORM_ID}
                variant="primary"
                size="sm"
                loading={actionState().submitting}
                disabled={actionState().saveDisabled}
              >
                {displayTarget()?.mode === "create" || displayTarget()?.mode === "duplicate"
                  ? "Create skill"
                  : "Save skill"}
              </Button>
            </div>
          </div>
        ) : undefined
      }
    >
      <Show
        when={fetchState() !== "loading"}
        fallback={
          <div class="flex items-center justify-center gap-2 py-12 text-xs text-fg-muted">
            <Spinner class="w-4 h-4 text-accent" />
            <span>Loading skill source…</span>
          </div>
        }
      >
        <Show
          when={fetchState() === "ready" && displayTarget()}
          fallback={
            <Show when={fetchState() === "error"}>
              <div class="space-y-3 py-2">
                <Alert tone="danger" title="Could not load skill">
                  <span class="text-xs">
                    {fetchError() || "Skill source could not be retrieved from the host."}
                  </span>
                </Alert>
                <div class="flex items-center justify-end gap-2">
                  <Button variant="secondary" size="sm" onClick={p.closeEditSkillModal}>
                    Close
                  </Button>
                  <Button
                    variant="primary"
                    size="sm"
                    disabled={!hostOnline() || !target()}
                    onClick={() => {
                      const t = target();
                      if (t) void loadTargetDetail(t);
                    }}
                  >
                    <Iconify icon="lucide:refresh-cw" size={13} />
                    <span>Retry</span>
                  </Button>
                </div>
              </div>
            </Show>
          }
        >
          {(t) => (
            <SkillEditorForm
              mode={t().mode}
              initial={loadedDetail()}
              initialStem={t().stem}
              detailVersion={loadSeq()}
              hostOnline={hostOnline}
              formId={EDIT_SKILL_FORM_ID}
              hideActions
              onActionStateChange={setActionState}
              onSaved={(savedName, savedStem) => {
                p.closeEditSkillModal();
                ui.setPluginsRoute(() => ({
                  tab: "skills",
                  skillName: savedName,
                  skillStem: savedStem,
                }));
              }}
              onCancel={p.closeEditSkillModal}
            />
          )}
        </Show>
      </Show>
    </Dialog>
  );
}
