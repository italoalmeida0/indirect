import { batch, createEffect, createSignal, Show } from "solid-js";
import { Icon as Iconify } from "../../components/icon";
import { Alert, Spinner } from "../../ds/components/controls";
import { Button } from "../../ds/components/button";
import { Dialog } from "../../ds/components/dialog";
import { useHost, usePluginsCtx, useUI } from "../ctx";
import type { SkillDetail } from "../types";
import type { SkillEditTarget } from "../hooks/usePlugins";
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
    onValidate: () => {},
  });
  let activeSeq = 0;

  const target = () => p.editingSkill();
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
      batch(() => {
        setFetchState("idle");
        setFetchError("");
        setLoadedDetail(null);
      });
      return;
    }
    void loadTargetDetail(t);
  });

  const dialogTitle = () => {
    const t = target();
    if (!t) return "Skill";
    if (t.mode === "create") return "Create skill";
    if (t.mode === "duplicate") return `Customize copy of ${t.name || t.stem || "skill"}`;
    if (t.mode === "fix") return `Fix skill: ${t.stem || t.name || "broken file"}`;
    return `Edit skill: ${t.name || t.stem || ""}`;
  };

  const dialogDescription = () => {
    const t = target();
    if (!t) return "";
    if (t.mode === "create") return "Author a custom JavaScript skill module stored in your host skills folder.";
    if (t.mode === "duplicate") return "Creates an independent custom skill copy you can freely edit, toggle, or delete.";
    if (t.mode === "fix") return "Fix the JavaScript syntax or schema error, validate in QuickJS, and save.";
    return "Update this custom skill and validate it in QuickJS before saving.";
  };

  return (
    <Dialog
      open={target() !== null}
      onClose={p.closeEditSkillModal}
      title={dialogTitle()}
      description={dialogDescription()}
      width="max-w-3xl"
      footer={
        fetchState() === "ready" ? (
          <div class="flex items-center justify-end gap-2">
            <Button
              variant="secondary"
              size="sm"
              disabled={actionState().submitting}
              onClick={p.closeEditSkillModal}
            >
              Cancel
            </Button>
            <Button
              variant="secondary"
              size="sm"
              loading={actionState().validating}
              disabled={actionState().validateDisabled}
              onClick={() => actionState().onValidate()}
            >
              <Iconify icon="lucide:check-circle" size={13} />
              <span>Validate</span>
            </Button>
            <Button
              type="submit"
              form={EDIT_SKILL_FORM_ID}
              variant="primary"
              size="sm"
              loading={actionState().submitting}
              disabled={actionState().saveDisabled}
            >
              <Iconify icon="lucide:save" size={13} />
              <span>
                {target()?.mode === "create" || target()?.mode === "duplicate"
                  ? "Create skill"
                  : "Save skill"}
              </span>
            </Button>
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
          when={fetchState() === "ready" && target()}
          fallback={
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
                ui.setPluginsRoute((prev) => ({
                  ...prev,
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
