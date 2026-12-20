import { createEffect, createMemo, createSignal, createUniqueId, For, on, onCleanup, Show, untrack } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { Alert, Switch } from "../../../ds/components/controls";
import { Button } from "../../../ds/components/button";
import { Menu, MenuItem, MenuLabel, MenuSeparator } from "../../../ds/components/menu";
import { Collapse } from "../../../ds/components/overlay";
import { SegmentedControl } from "../../../ds/components/segmented";
import { CopyButton } from "../../../ds/components/tabs";
import { press } from "../../../ds/motion/press";
import { usePluginsCtx } from "../../ctx";
import type { SkillDetail, SkillValidationResult } from "../../types";
import { CodeBlock } from "../CodeBlock";
import { highlightCode } from "../../utils/lang";
import { SkillIconPicker } from "./SkillIconPicker";
import { MetaDot, revealFormResult } from "./Inventory";
import {
  createEmptyGuidedForm,
  generateSkillSource,
  parseGuidedSkillSource,
  slugifySkillStem,
  validateSkillStem,
  type GuidedSkillForm,
} from "../../utils/skillCodegen";
import { formatSkillLabel } from "../../utils/modeSkills";

export interface SkillEditorActionState {
  submitting: boolean;
  validating: boolean;
  saveDisabled: boolean;
  validateDisabled: boolean;
  validationStatus: "idle" | "valid" | "invalid";
  validationSummary: string;
  validationWarnings: string[];
  onValidate: () => void;
}

export interface SkillEditorFormProps {
  mode: "create" | "edit" | "duplicate" | "fix";
  initial?: SkillDetail | null;
  initialStem?: string;
  detailVersion?: number;
  hostOnline: () => boolean;
  formId?: string;
  hideActions?: boolean;
  onActionStateChange?: (state: SkillEditorActionState) => void;
  onSaved?: (name: string, stem: string) => void;
  onCancel?: () => void;
}

const EDITOR_MODE_OPTIONS = [
  { value: "guided" as const, label: "Guided" },
  { value: "code" as const, label: "Code (.js)" },
];

const SKILL_TYPE_OPTIONS = [
  { value: "addon" as const, label: "Add-on" },
  { value: "base" as const, label: "Base skill" },
];

const BASE_MODE_OPTIONS = [
  { value: "agentic" as const, label: "Agentic" },
  { value: "talk" as const, label: "Talk" },
];

const ADDON_MODE_OPTIONS = [
  { value: "" as const, label: "Any" },
  { value: "agentic" as const, label: "Agentic" },
  { value: "talk" as const, label: "Talk" },
];

const USABLE_OPTIONS = [
  { value: "ask" as const, label: "Ask" },
  { value: "yolo" as const, label: "Always" },
  { value: "deny" as const, label: "Manual only" },
];

const APPROVAL_MODE_OPTIONS = [
  { value: "" as const, label: "Inherit" },
  { value: "ask" as const, label: "Ask" },
  { value: "yolo" as const, label: "Auto" },
];

function replaceExportedName(source: string, nextName: string): string {
  const replacedDouble = source.replace(
    /(\bname\s*:\s*)"(?:\\.|[^"\\])*"/,
    `$1${JSON.stringify(nextName)}`,
  );
  if (replacedDouble !== source) return replacedDouble;
  return source.replace(
    /(\bname\s*:\s*)'(?:\\.|[^'\\])*'/,
    `$1${JSON.stringify(nextName)}`,
  );
}

export function SkillEditorForm(props: SkillEditorFormProps) {
  const fieldPrefix = createUniqueId();
  const p = usePluginsCtx();

  const [editorMode, setEditorMode] = createSignal<"guided" | "code">("guided");
  const [form, setForm] = createSignal<GuidedSkillForm>(createEmptyGuidedForm());
  const [code, setCode] = createSignal("");
  const [codeDirtyFromGuided, setCodeDirtyFromGuided] = createSignal(false);
  const [complexCodeNotice, setComplexCodeNotice] = createSignal("");
  const [stemManuallyEdited, setStemManuallyEdited] = createSignal(false);
  const [previewOpen, setPreviewOpen] = createSignal(false);
  const [templateMenuOpen, setTemplateMenuOpen] = createSignal(false);
  const [highlightedState, setHighlightedState] = createSignal<{ src: string; html: string } | null>(null);
  const [validating, setValidating] = createSignal(false);
  const [submitting, setSubmitting] = createSignal(false);
  const [validation, setValidation] = createSignal<SkillValidationResult | null>(null);
  const [saveErrors, setSaveErrors] = createSignal<string[]>([]);
  let templateTriggerEl: HTMLButtonElement | undefined;
  let codeTextareaEl: HTMLTextAreaElement | undefined;
  let highlightReady = false;
  let disposed = false;
  onCleanup(() => { disposed = true; });

  const highlightedHtml = createMemo(() => {
    const st = highlightedState();
    return st && st.src === code() ? st.html : null;
  });

  const originalStem = () => props.initial?.stem || props.initialStem || "";

  // Built-in stems + built-in template stems are reserved by the daemon.
  const reservedStems = createMemo(() => {
    const out = new Set<string>();
    for (const sk of Object.values(p.skills())) {
      if (sk.source === "builtin") {
        if (sk.stem) out.add(sk.stem);
        if (sk.name) out.add(sk.name);
      }
    }
    for (const tpl of p.skillTemplates()) {
      if (tpl.source === "builtin") {
        if (tpl.stem) out.add(tpl.stem);
        if (tpl.name) out.add(tpl.name);
      }
    }
    return out;
  });

  const existingStems = createMemo(() => {
    const out = new Set<string>(reservedStems());
    for (const tpl of p.skillTemplates()) {
      if (tpl.source === "global" && tpl.stem) out.add(tpl.stem);
    }
    for (const sk of Object.values(p.skills())) {
      if (sk.source === "global") {
        if (sk.stem) out.add(sk.stem);
        if (sk.name) out.add(sk.name);
      }
    }
    for (const err of p.skillFileErrors()) {
      if (err.stem) out.add(err.stem);
    }
    return out;
  });

  const knownBaseStems = createMemo(() => {
    const out = new Set<string>();
    for (const sk of Object.values(p.skills())) {
      if (sk.base && sk.source !== "plugin") {
        if (sk.stem) out.add(sk.stem);
        if (sk.name) out.add(sk.name);
      }
    }
    return out;
  });

  const templateOptions = createMemo(() => {
    const opts: Array<{ stem: string; label: string; isBase: boolean; mode?: string; group: string }> = [];
    const seen = new Set<string>();
    if (props.mode === "edit" || props.mode === "fix") seen.add(originalStem());
    for (const tpl of p.skillTemplates()) {
      if ((tpl.source as string) === "plugin") continue;
      if (!tpl.stem || seen.has(tpl.stem)) continue;
      seen.add(tpl.stem);
      opts.push({
        stem: tpl.stem,
        label: `${tpl.stem} (${tpl.source === "builtin" ? "built-in template" : "custom template"})`,
        isBase: false,
        mode: tpl.mode,
        group: "Templates",
      });
    }
    for (const sk of Object.values(p.skills())) {
      if (sk.source === "plugin") continue;
      const stem = sk.stem || sk.name;
      if (!stem || seen.has(stem)) continue;
      seen.add(stem);
      opts.push({
        stem,
        label: `${stem} (${sk.base ? "base" : "add-on"} · ${sk.source === "builtin" ? "built-in" : "custom"})`,
        isBase: Boolean(sk.base),
        mode: sk.mode,
        group: "Existing skills",
      });
    }
    return opts;
  });

  const suggestDuplicateStem = (baseStem: string): string => {
    const taken = existingStems();
    const cleaned = slugifySkillStem(baseStem.replace(/:/g, "_")) || "custom_skill";
    const first = slugifySkillStem(`${cleaned}_custom`);
    if (first && !taken.has(first)) return first;
    for (let i = 2; i < 100; i++) {
      const candidate = slugifySkillStem(`${cleaned}_${i}`);
      if (candidate && !taken.has(candidate)) return candidate;
    }
    return slugifySkillStem(`${cleaned}_copy`);
  };

  // Hydrate initial state strictly when mode / initial payload / stem / version
  // changes (never on background p.skills() mirror ticks that would wipe unsaved edits).
  createEffect(
    on(
      () => [props.mode, props.initial, props.initialStem, props.detailVersion] as const,
      ([mode, init, rawInitStem]) => {
        const initStem = rawInitStem || "";

        setValidation(null);
        setSaveErrors([]);
        setComplexCodeNotice("");
        setCodeDirtyFromGuided(false);
        highlightReady = false;
        setHighlightedState(null);

        if (mode === "create") {
          const empty = createEmptyGuidedForm();
          setForm(empty);
          setCode(generateSkillSource(empty));
          setEditorMode("guided");
          setStemManuallyEdited(false);
          return;
        }

        if (mode === "fix") {
          const stem = init?.stem || initStem;
          const src = init?.sourceCode || "";
          const empty = { ...createEmptyGuidedForm(), stem, name: stem };
          setForm(empty);
          setCode(src);
          setCodeDirtyFromGuided(true);
          setEditorMode("code");
          setStemManuallyEdited(true);
          setComplexCodeNotice(
            init?.loadError
              ? `Load error: ${init.loadError}`
              : "Fix the JavaScript module below and validate before saving.",
          );
          return;
        }

        if (mode === "duplicate" && init) {
          const nextStem = untrack(() => suggestDuplicateStem(init.stem || init.name));
          const rawSrc = init.sourceCode
            ? replaceExportedName(init.sourceCode, nextStem)
            : "";
          const parsed = rawSrc
            ? parseGuidedSkillSource(rawSrc, nextStem, untrack(knownBaseStems))
            : null;
          if (parsed) {
            const nextForm: GuidedSkillForm = {
              ...parsed,
              stem: nextStem,
              name: nextStem,
              displayName: parsed.displayName ? `${parsed.displayName} (Copy)` : "",
            };
            setForm(nextForm);
            setCode(generateSkillSource(nextForm));
            setEditorMode("guided");
          } else {
            setForm({
              ...createEmptyGuidedForm(),
              stem: nextStem,
              name: nextStem,
              base: init.base,
              icon: init.icon || "",
            });
            setCode(
              rawSrc ||
                generateSkillSource({ ...createEmptyGuidedForm(), stem: nextStem, name: nextStem }),
            );
            setCodeDirtyFromGuided(true);
            setEditorMode("code");
            setComplexCodeNotice("Duplicated in Code mode to preserve custom JavaScript logic.");
          }
          setStemManuallyEdited(true);
          return;
        }

        if (mode === "edit" && init) {
          const parsed = parseGuidedSkillSource(
            init.sourceCode,
            init.stem,
            untrack(knownBaseStems),
          );
          if (parsed) {
            setForm(parsed);
            setCode(init.sourceCode);
            setEditorMode("guided");
          } else {
            setForm({
              ...createEmptyGuidedForm(),
              stem: init.stem,
              name: init.name,
              displayName: init.displayName || "",
              description: init.description || "",
              base: init.base,
              mode: init.mode === "agentic" ? "agentic" : init.mode === "talk" ? "talk" : "",
              icon: init.icon || "",
              body: init.body || "",
            });
            setCode(init.sourceCode);
            setCodeDirtyFromGuided(true);
            setEditorMode("code");
            setComplexCodeNotice(
              "Opened in Code mode to preserve custom JavaScript logic and permissions.",
            );
          }
          setStemManuallyEdited(true);
        }
      },
    ),
  );

  const activeStem = () => form().stem.trim();
  const effectiveSource = createMemo(() =>
    editorMode() === "guided" && !codeDirtyFromGuided()
      ? generateSkillSource(form())
      : code(),
  );

  const stemError = createMemo(() => {
    const s = activeStem();
    if (!s) return "";
    return validateSkillStem(s, reservedStems()) ?? "";
  });

  const duplicateStemConflict = createMemo(() => {
    const s = activeStem();
    if (!s || stemError()) return "";
    if ((props.mode === "edit" || props.mode === "fix") && s === originalStem()) return "";
    if (existingStems().has(s)) {
      return `A skill with stem "${s}" already exists. Choose a different stem.`;
    }
    return "";
  });

  const updateForm = (patch: Partial<GuidedSkillForm>) => {
    setForm((prev) => ({ ...prev, ...patch }));
    if (editorMode() === "guided" && !codeDirtyFromGuided()) {
      setCode(effectiveSource());
    }
    setValidation(null);
    setSaveErrors([]);
  };

  const handleModeSwitch = (nextMode: "guided" | "code") => {
    if (nextMode === editorMode()) return;
    if (nextMode === "code") {
      if (!codeDirtyFromGuided()) {
        setCode(effectiveSource());
      }
      setEditorMode("code");
      return;
    }
    // Switching Code -> Guided: try conservative parse so custom JS is never silently lost.
    const parsed = parseGuidedSkillSource(code(), activeStem(), knownBaseStems());
    if (parsed) {
      setForm(parsed);
      setCodeDirtyFromGuided(false);
      setComplexCodeNotice("");
      setEditorMode("guided");
    } else {
      setComplexCodeNotice(
        "This JavaScript file uses custom expressions or permissions that cannot round-trip to Guided fields. Continue editing in Code mode, or regenerate from Guided below.",
      );
    }
  };

  const changeMode = (mode: GuidedSkillForm["mode"]) => {
    const current = form();
    // Only follow the stock base template. Preserve explicit custom imports.
    const from = current.mode === "talk" ? "talk_base" : "agentic_base";
    const to = mode === "talk" ? "talk_base" : "agentic_base";
    if (current.base && current.templateStem === from && p.skillTemplates().some((t) => t.stem === to)) {
      updateForm({ mode, templateStem: to });
    } else {
      updateForm({ mode });
    }
  };

  const handleSelectBaseType = (isBase: boolean) => {
    const cur = form();
    const tpls = p.skillTemplates();
    const defaultTpl =
      isBase && !cur.templateStem && !cur.body.trim()
        ? (cur.mode === "talk"
            ? tpls.find((t) => t.stem === "talk_base")?.stem
            : tpls.find((t) => t.stem === "agentic_base")?.stem) ?? ""
        : cur.templateStem;
    const tplOpt = templateOptions().find((t) => t.stem === defaultTpl);
    updateForm({
      base: isBase,
      mode: isBase ? (cur.mode === "talk" ? "talk" : "agentic") : cur.mode,
      usable: isBase ? "deny" : cur.usable === "deny" ? "ask" : cur.usable,
      templateStem: defaultTpl,
      templateIsBase: Boolean(tplOpt?.isBase),
      appendBaseBody: Boolean(defaultTpl) && (cur.appendBaseBody || !cur.body.trim()),
    });
  };

  const handleSelectTemplate = (tplStem: string) => {
    const tplOpt = templateOptions().find((t) => t.stem === tplStem);
    const cur = form();
    updateForm({
      templateStem: tplStem,
      templateIsBase: Boolean(tplOpt?.isBase),
      appendBaseBody: Boolean(tplStem),
      ...(tplStem && cur.base && tplOpt?.mode
        ? { mode: tplOpt.mode === "talk" ? "talk" : "agentic" }
        : {}),
    });
  };

  const canValidate = () =>
    props.hostOnline() &&
    activeStem().length > 0 &&
    !stemError() &&
    effectiveSource().trim().length > 0 &&
    !validating() &&
    !submitting();

  const canSave = () =>
    canValidate() &&
    !duplicateStemConflict();

  const runValidate = async () => {
    if (!canValidate()) return;
    setValidating(true);
    setSaveErrors([]);
    try {
      const stem = activeStem();
      const source = effectiveSource();
      const res = await p.validateSkill({
        stem,
        source,
        ...(props.mode === "edit" || props.mode === "fix"
          ? { previousStem: originalStem() }
          : {}),
      });
      if (!disposed && stem === activeStem() && source === effectiveSource()) setValidation(res);
    } finally {
      setValidating(false);
    }
  };

  const runSave = async (e?: Event) => {
    e?.preventDefault();
    if (!canSave()) return;
    setSubmitting(true);
    setSaveErrors([]);
    try {
      const stem = activeStem();
      const source = effectiveSource();
      const res = await p.upsertSkill({
        stem,
        source,
        createOnly: props.mode === "create" || props.mode === "duplicate",
        ...(props.mode === "edit" || props.mode === "fix"
          ? { previousStem: originalStem() }
          : {}),
      });
      if (disposed) return;
      if (!res.ok) {
        const errs = res.errors && res.errors.length > 0
          ? res.errors
          : [res.error || "Could not save skill."];
        setSaveErrors(errs);
        return;
      }
      props.onSaved?.(res.name || stem, res.stem || stem);
    } finally {
      setSubmitting(false);
    }
  };

  createEffect(() => {
    if (editorMode() !== "code") {
      highlightReady = false;
      return;
    }
    const src = code();
    let cancelled = false;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const run = () => {
      void highlightCode(src, "javascript")
        .then((html) => {
          if (!cancelled) setHighlightedState({ src, html });
        })
        .catch(() => {
          if (!cancelled) setHighlightedState(null);
        });
    };
    if (!highlightReady) {
      highlightReady = true;
      run();
    } else {
      timer = setTimeout(run, 90);
    }
    onCleanup(() => {
      cancelled = true;
      if (timer !== undefined) clearTimeout(timer);
    });
  });

  const validationSummary = createMemo(() => {
    const res = validation();
    if (!res || !res.ok || !res.skill) return "";
    const sk = res.skill;
    const permCount = sk.permissions ? Object.keys(sk.permissions).length : 0;
    return [
      sk.base ? "Base" : "Add-on",
      sk.mode && (sk.mode === "talk" ? "Conversation" : "Agentic"),
      permCount > 0 ? `${permCount} ${permCount === 1 ? "permission" : "permissions"}` : "",
    ]
      .filter(Boolean)
      .join(" · ");
  });

  const templateGroupTemplates = createMemo(() =>
    templateOptions().filter((o) => o.group === "Templates"),
  );
  const templateGroupSkills = createMemo(() =>
    templateOptions().filter((o) => o.group === "Existing skills"),
  );
  const selectedTemplateLabel = createMemo(() => {
    const cur = form().templateStem;
    if (!cur) return "Start from scratch";
    return templateOptions().find((o) => o.stem === cur)?.label ?? cur;
  });

  createEffect(() => {
    const res = validation();
    const status: SkillEditorActionState["validationStatus"] = !res
      ? "idle"
      : res.ok && res.skill
        ? "valid"
        : "invalid";
    props.onActionStateChange?.({
      submitting: submitting(),
      validating: validating(),
      saveDisabled: !canSave(),
      validateDisabled: !canValidate(),
      validationStatus: status,
      validationSummary: validationSummary(),
      validationWarnings: res?.warnings ?? [],
      onValidate: () => void runValidate(),
    });
  });

  const lineCount = createMemo(() => effectiveSource().split("\n").length);

  return (
    <form
      id={props.formId}
      onSubmit={(e) => void runSave(e)}
      class={`rc-inventory-form ${props.hideActions ? "rc-skill-editor-pinned flex min-h-0 flex-1 flex-col" : "space-y-5"}`}
    >
      {/* Top authoring-mode toggle + filename stem — pinned outside scroll body in modal */}
      <div
        class={
          props.hideActions
            ? "rc-skill-editor-subheader shrink-0 flex items-center justify-between gap-3 flex-wrap border-b border-border bg-surface-subtle/70 px-4 sm:px-6 py-2.5"
            : "flex items-center justify-between gap-3 flex-wrap"
        }
      >
        <SegmentedControl
          size="sm"
          label="Skill editor mode"
          value={editorMode()}
          onChange={handleModeSwitch}
          options={EDITOR_MODE_OPTIONS}
        />
        <span class="font-mono text-2xs text-fg-muted [overflow-wrap:anywhere]">
          skills/{activeStem() || "<stem>"}.js
        </span>
      </div>

      <div
        class={
          props.hideActions
            ? "min-h-0 flex-1 overflow-y-auto overscroll-contain px-4 sm:px-6 py-5 pb-6 space-y-5"
            : "space-y-5"
        }
      >

      <Show when={complexCodeNotice()}>
        <Alert
          tone="info"
          action={
            editorMode() === "code" && props.mode !== "fix" ? (
              <Button
                variant="secondary"
                size="xs"
                onClick={() => {
                  setCodeDirtyFromGuided(false);
                  setCode(generateSkillSource(form()));
                  setValidation(null);
                  setSaveErrors([]);
                  setComplexCodeNotice("");
                  setEditorMode("guided");
                }}
              >
                Use Guided template
              </Button>
            ) : undefined
          }
        >
          <span class="text-xs">{complexCodeNotice()}</span>
        </Alert>
      </Show>

      {/* Identifier input (full-width in Code mode, 2-col with Display label in Guided mode) */}
      <div class={`grid grid-cols-1 gap-4 ${editorMode() === "guided" ? "sm:grid-cols-2" : ""}`}>
        <div class="space-y-1">
          <label for={`${fieldPrefix}-stem`} class="block text-xs font-medium text-fg">
            Identifier
          </label>
          <div class="rc-input-group flex h-8 box-border items-stretch rounded-control border border-border-strong bg-surface focus-within:border-accent overflow-hidden">
            <input id={`${fieldPrefix}-stem`}
              type="text"
              aria-label="Skill identifier"
              aria-invalid={Boolean(stemError() || duplicateStemConflict())}
              aria-describedby={stemError() || duplicateStemConflict() ? `${fieldPrefix}-stem-error` : undefined}
              disabled={!props.hostOnline() || submitting()}
              value={form().stem}
              onInput={(e) => {
                setStemManuallyEdited(true);
                const nextStem = e.currentTarget.value;
                updateForm({
                  stem: nextStem,
                  name: nextStem.trim(),
                });
              }}
              placeholder="code_reviewer"
              class="h-full min-w-0 flex-1 bg-transparent px-2.5 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:outline-none disabled:opacity-50"
            />
            <span class="inline-flex h-full shrink-0 items-center border-l border-border-subtle bg-surface-subtle px-2 font-mono text-2xs text-fg-muted">
              .js
            </span>
          </div>
          <Show when={stemError() || duplicateStemConflict()}>
            <p id={`${fieldPrefix}-stem-error`} role="status" class="text-2xs text-danger">{stemError() || duplicateStemConflict()}</p>
          </Show>
        </div>

        <Show when={editorMode() === "guided"}>
          <div class="space-y-1">
            <label for={`${fieldPrefix}-display`} class="block text-xs font-medium text-fg">Display label</label>
            <input id={`${fieldPrefix}-display`}
              type="text"
              aria-label="Skill display label"
              disabled={!props.hostOnline() || submitting()}
              value={form().displayName}
              onInput={(e) => {
                const label = e.currentTarget.value;
                const patch: Partial<GuidedSkillForm> = { displayName: label };
                if (!stemManuallyEdited() && (props.mode === "create")) {
                  const slug = slugifySkillStem(label);
                  patch.stem = slug;
                  patch.name = slug;
                }
                updateForm(patch);
              }}
              placeholder="Code Reviewer"
              class="h-8 box-border w-full rounded-control border border-border-strong bg-surface px-2.5 text-xs text-fg placeholder:text-fg-muted focus:border-accent focus:outline-none disabled:opacity-50"
            />
          </div>
        </Show>
      </div>

      {/* Guided authoring fields */}
      <Show when={editorMode() === "guided"}>
        <div class="space-y-5">
          <div class="space-y-1">
            <label for={`${fieldPrefix}-description`} class="block text-xs font-medium text-fg">Description</label>
            <input id={`${fieldPrefix}-description`}
              type="text"
              aria-label="Skill description"
              disabled={!props.hostOnline() || submitting()}
              value={form().description}
              onInput={(e) => updateForm({ description: e.currentTarget.value })}
              placeholder="Short summary shown in the composer and Skills manager."
              class="h-8 w-full rounded-control border border-border-strong bg-surface px-2.5 text-xs text-fg placeholder:text-fg-muted focus:border-accent focus:outline-none disabled:opacity-50"
            />
          </div>

          {/* Skill type & Mode */}
          <div class="grid grid-cols-1 sm:grid-cols-2 gap-4">
            <div class="space-y-1.5 min-w-0">
              <span class="block text-xs font-medium text-fg">Skill type</span>
              <SegmentedControl
                size="sm"
                label="Skill type"
                class="rc-segmented-fill"
                value={form().base ? "base" : "addon"}
                onChange={(v) => handleSelectBaseType(v === "base")}
                options={SKILL_TYPE_OPTIONS}
              />
              <p class="text-2xs text-fg-muted">
                {form().base
                  ? "Primary preset — only one active per conversation."
                  : "Optional add-on toggled alongside any base skill."}
              </p>
            </div>

            <div class="space-y-1.5 min-w-0">
              <span class="block text-xs font-medium text-fg">Mode</span>
              <Show
                when={form().base}
                fallback={
                  <SegmentedControl
                    size="sm"
                    label="Skill mode"
                    class="rc-segmented-fill"
                    value={form().mode}
                    onChange={changeMode}
                    options={ADDON_MODE_OPTIONS}
                  />
                }
              >
                <SegmentedControl
                  size="sm"
                  label="Skill mode"
                  class="rc-segmented-fill"
                  value={form().mode === "talk" ? "talk" : "agentic"}
                  onChange={changeMode}
                  options={BASE_MODE_OPTIONS}
                />
              </Show>
              <p class="text-2xs text-fg-muted">
                {form().base
                  ? form().mode === "talk"
                    ? "Starts in Home without workspace files or tools."
                    : "Runs inside a project folder with workspace tools."
                  : "Limit automatic activation to one mode, or allow in any."}
              </p>
            </div>
          </div>

          {/* Visual Icon Picker */}
          <div class="space-y-1">
            <span class="block text-xs font-medium text-fg">Icon</span>
            <SkillIconPicker
              value={form().icon}
              onChange={(next) => updateForm({ icon: next })}
              isBase={form().base}
              disabled={!props.hostOnline() || submitting()}
            />
          </div>

          {/* Template / Base import — matched h-8 DS dropdown aligned with SegmentedControl */}
          <div class="grid grid-cols-1 sm:grid-cols-2 gap-4 items-start">
            <div class="space-y-1.5 min-w-0">
              <span id={`${fieldPrefix}-template-label`} class="block text-xs font-medium text-fg">
                Extend template / skill
              </span>
              <button
                type="button"
                ref={(el) => { templateTriggerEl = el; press(el); }}
                aria-labelledby={`${fieldPrefix}-template-label`}
                aria-haspopup="menu"
                aria-expanded={templateMenuOpen()}
                disabled={!props.hostOnline() || submitting()}
                onClick={() => setTemplateMenuOpen((v) => !v)}
                class="flex h-8 box-border w-full items-center justify-between gap-2 rounded-control border border-border-strong bg-surface px-2.5 text-left text-xs text-fg hover:bg-surface-subtle transition-colors cursor-pointer disabled:opacity-50"
              >
                <span class="min-w-0 flex-1 truncate">{selectedTemplateLabel()}</span>
                <Iconify
                  icon="iconoven:chevron-down"
                  size={13}
                  class={`shrink-0 text-fg-muted transition-transform duration-150 ${templateMenuOpen() ? "rotate-180" : ""}`}
                />
              </button>
              <Menu
                open={templateMenuOpen()}
                onClose={() => setTemplateMenuOpen(false)}
                anchor={() => templateTriggerEl}
                placement="bottom-start"
                matchWidth
                label="Extend base template or skill"
              >
                <MenuItem
                  index={0}
                  checked={form().templateStem === ""}
                  onSelect={() => handleSelectTemplate("")}
                >
                  Start from scratch (no import)
                </MenuItem>
                <Show when={templateGroupTemplates().length > 0}>
                  <MenuSeparator />
                  <MenuLabel>Templates</MenuLabel>
                  <For each={templateGroupTemplates()}>
                    {(opt, idx) => (
                      <MenuItem
                        index={idx() + 1}
                        checked={form().templateStem === opt.stem}
                        onSelect={() => handleSelectTemplate(opt.stem)}
                      >
                        {opt.label}
                      </MenuItem>
                    )}
                  </For>
                </Show>
                <Show when={templateGroupSkills().length > 0}>
                  <MenuSeparator />
                  <MenuLabel>Existing skills</MenuLabel>
                  <For each={templateGroupSkills()}>
                    {(opt, idx) => (
                      <MenuItem
                        index={idx() + 1}
                        checked={form().templateStem === opt.stem}
                        onSelect={() => handleSelectTemplate(opt.stem)}
                      >
                        {opt.label}
                      </MenuItem>
                    )}
                  </For>
                </Show>
              </Menu>
              <p class="text-2xs text-fg-muted">
                {form().templateStem && form().templateIsBase && !form().base
                  ? "Imports template with base: false so it stays an add-on."
                  : form().templateStem
                    ? "Inherits permissions and defaults from this template."
                    : "Starts standalone without importing another skill."}
              </p>
            </div>

            {/* Policy controls */}
            <Show
              when={form().base}
              fallback={
                <div class="space-y-1.5 min-w-0">
                  <span class="block text-xs font-medium text-fg">AI activation policy</span>
                  <SegmentedControl
                    size="sm"
                    label="AI activation policy"
                    class="rc-segmented-fill"
                    value={form().usable}
                    onChange={(v) => updateForm({ usable: v })}
                    options={USABLE_OPTIONS}
                  />
                  <p class="text-2xs text-fg-muted">
                    {form().usable === "yolo"
                      ? "AI activates this skill automatically when relevant."
                      : form().usable === "deny"
                        ? "Only active when you explicitly enable it."
                        : "AI asks for confirmation before loading this skill."}
                  </p>
                </div>
              }
            >
              <div class="space-y-1.5 min-w-0">
                <span class="block text-xs font-medium text-fg">Approval mode</span>
                <SegmentedControl
                  size="sm"
                  label="Base skill approval mode"
                  class="rc-segmented-fill"
                  value={form().approvalMode}
                  onChange={(v) => updateForm({ approvalMode: v })}
                  options={APPROVAL_MODE_OPTIONS}
                />
                <p class="text-2xs text-fg-muted">
                  {form().approvalMode === "ask"
                    ? "Prompts for confirmation before running tools."
                    : form().approvalMode === "yolo"
                      ? "Automatically approves workspace-safe tool calls."
                      : "Uses your default session permission mode."}
                </p>
              </div>
            </Show>
          </div>

          {/* Preset options as clean aligned toggle rows */}
          <div class="rounded-xl border border-border-subtle bg-surface-subtle/40 divide-y divide-border-subtle overflow-hidden">
            <div class="flex items-center justify-between gap-3 px-3.5 py-2.5">
              <div class="min-w-0">
                <span class="block text-xs font-medium text-fg">Read-only</span>
                <span class="block text-2xs text-fg-muted">
                  Deny write and edit tools while this skill is active.
                </span>
              </div>
              <Switch
                checked={form().readOnlyPreset}
                disabled={!props.hostOnline() || submitting()}
                ariaLabel="Read-only preset (deny write and edit)"
                onChange={(checked) => updateForm({ readOnlyPreset: checked })}
              />
            </div>
            <Show when={form().base}>
              <div class="flex items-center justify-between gap-3 px-3.5 py-2.5">
                <div class="min-w-0">
                  <span class="block text-xs font-medium text-fg">Silent notifications</span>
                  <span class="block text-2xs text-fg-muted">
                    Skip turn-end notifications in conversations using this mode.
                  </span>
                </div>
                <Switch
                  checked={form().silentNotify}
                  disabled={!props.hostOnline() || submitting()}
                  ariaLabel="Silent turn-end notifications"
                  onChange={(checked) => updateForm({ silentNotify: checked })}
                />
              </div>
            </Show>
            <Show when={Boolean(form().templateStem)}>
              <div class="flex items-center justify-between gap-3 px-3.5 py-2.5">
                <div class="min-w-0">
                  <span class="block text-xs font-medium text-fg">Append base instructions</span>
                  <span class="block text-2xs text-fg-muted">
                    Include the imported template&apos;s prompt instructions after yours.
                  </span>
                </div>
                <Switch
                  checked={form().appendBaseBody}
                  disabled={!props.hostOnline() || submitting()}
                  ariaLabel="Append base instructions"
                  onChange={(checked) => updateForm({ appendBaseBody: checked })}
                />
              </div>
            </Show>
          </div>

          {/* Prompt body */}
          <div class="space-y-1">
            <label for={`${fieldPrefix}-prompt`} class="block text-xs font-medium text-fg">Instructions (prompt body)</label>
            <textarea id={`${fieldPrefix}-prompt`}
              aria-label="Skill prompt instructions"
              rows={7}
              disabled={!props.hostOnline() || submitting()}
              value={form().body}
              onInput={(e) => updateForm({ body: e.currentTarget.value })}
              placeholder="Write instructions injected inside <skill>...</skill> when this skill is active."
              class="w-full rounded-control border border-border-strong bg-surface p-2.5 pb-4 font-mono text-xs leading-relaxed text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none disabled:opacity-50 resize-y min-h-[8rem]"
            />
          </div>

          {/* Collapsible generated JS preview */}
          <div class="rounded-xl border border-border-subtle bg-surface-subtle/30 overflow-hidden">
            <button
              type="button"
              onClick={() => setPreviewOpen((v) => !v)}
              aria-expanded={previewOpen()}
              class="flex w-full items-center justify-between gap-2 px-3 py-2 text-left text-xs font-medium text-fg-secondary hover:text-fg hover:bg-surface-subtle/70 transition-colors cursor-pointer"
            >
              <span class="inline-flex items-center gap-1.5">
                <Iconify icon="iconoven:file-code" size={13} class="text-fg-muted" />
                <span>Generated JavaScript preview</span>
                <span class="font-mono text-2xs text-fg-muted tabular-nums">({lineCount()} lines)</span>
              </span>
              <Iconify
                icon="iconoven:chevron-right"
                size={13}
                class={`text-fg-muted transition-transform ${previewOpen() ? "rotate-90" : ""}`}
              />
            </button>
            <Collapse open={previewOpen()}>
              <div class="border-t border-border-subtle bg-surface-subtle overflow-hidden">
                <div class="flex justify-end px-3 pt-2">
                  <CopyButton value={effectiveSource} size="xs" label="Copy generated source" />
                </div>
                <CodeBlock text={effectiveSource()} language="javascript" wrap={false} maxH="max-h-60" />
              </div>
            </Collapse>
          </div>
        </div>
      </Show>

      {/* Raw Code (.js) editor */}
      <Show when={editorMode() === "code"}>
        <div class="space-y-2">
          <div class="flex items-center justify-between gap-2">
            <label for={`${fieldPrefix}-source`} class="text-xs font-medium text-fg">ES module source (.js)</label>
            <div class="flex items-center gap-2">
              <div class="flex items-center gap-1.5">
                <span class="font-mono text-2xs text-fg-muted tabular-nums">{lineCount()} lines</span>
                <CopyButton value={effectiveSource} size="xs" label="Copy skill source" />
              </div>
              <Show when={props.initial?.sourceCode}>
                <span class="h-3.5 w-px bg-border" aria-hidden="true" />
                <Button
                  variant="secondary"
                  size="xs"
                  onClick={() => {
                    const baseSrc = props.initial!.sourceCode;
                    const resetSrc =
                      props.mode === "duplicate" && activeStem()
                        ? replaceExportedName(baseSrc, activeStem())
                        : baseSrc;
                    setCode(resetSrc);
                    setCodeDirtyFromGuided(true);
                    setValidation(null);
                    setSaveErrors([]);
                  }}
                >
                  Reset
                </Button>
              </Show>
            </div>
          </div>
          <div
            class="rc-code-editor"
            data-highlighted={highlightedHtml() !== null ? "true" : undefined}
            onMouseDown={(e) => {
              if (e.target === e.currentTarget && codeTextareaEl && !codeTextareaEl.disabled) {
                e.preventDefault();
                codeTextareaEl.focus();
              }
            }}
          >
            <div class="rc-code-editor-scroll">
              <div class="rc-code-editor-stage">
                <pre aria-hidden="true" class="rc-code-editor-pre">
                  <Show
                    when={highlightedHtml()}
                    fallback={<code class="tok">{`${code()}\n`}</code>}
                  >
                    {(html) => (
                      /* eslint-disable-next-line solid/no-innerhtml */
                      <code class="tok" innerHTML={`${html()}\n`} />
                    )}
                  </Show>
                </pre>
                <textarea
                  ref={(el) => { codeTextareaEl = el; }}
                  id={`${fieldPrefix}-source`}
                  aria-label="Skill JavaScript source"
                  spellcheck={false}
                  disabled={!props.hostOnline() || submitting()}
                  value={code()}
                  onInput={(e) => {
                    setCode(e.currentTarget.value);
                    setCodeDirtyFromGuided(true);
                    setValidation(null);
                    setSaveErrors([]);
                  }}
                  onKeyDown={(e) => {
                    if (e.key !== "Tab" || e.shiftKey || e.ctrlKey || e.altKey || e.metaKey) return;
                    e.preventDefault();
                    const el = e.currentTarget;
                    el.setRangeText("  ", el.selectionStart, el.selectionEnd, "end");
                    setCode(el.value);
                    setCodeDirtyFromGuided(true);
                    setValidation(null);
                    setSaveErrors([]);
                  }}
                  class="rc-code-editor-ta text-fg disabled:opacity-50"
                />
              </div>
            </div>
          </div>
          <p class="text-2xs text-fg-muted">
            Shift+Tab leaves the editor. Import skills with{" "}
            <code class="font-mono">import base from &quot;skill:agentic_base&quot;</code>. Export a plain object as default.
          </p>
        </div>
      </Show>

      {/* Validation status: errors stay inline; valid status folds cleanly into modal footer rail */}
      <Show when={validation()}>
        {(res) => (
          <Show
            when={res().ok && res().skill}
            fallback={
              <div
                ref={revealFormResult}
                role="alert"
                class="rounded-lg border border-danger/35 bg-surface-subtle/60 px-3 py-2 text-xs space-y-1 [overflow-wrap:anywhere]"
              >
                <div class="flex items-center gap-1.5 text-danger">
                  <Iconify icon="iconoven:alert-circle" size={14} class="shrink-0" />
                  <span class="font-medium">Validation failed</span>
                  <Show when={res().errors.length === 1}>
                    <MetaDot />
                    <span class="min-w-0 flex-1 truncate font-mono text-2xs text-fg-secondary" data-rc-tip={res().errors[0]}>
                      {res().errors[0]}
                    </span>
                  </Show>
                </div>
                <Show when={res().errors.length !== 1}>
                  <ul class="pl-5.5 space-y-0.5 font-mono text-2xs text-fg-secondary">
                    <For each={res().errors.length > 0 ? res().errors : ["Skill module failed validation."]}>
                      {(err) => <li>{err}</li>}
                    </For>
                  </ul>
                </Show>
              </div>
            }
          >
            {(sk) => (
              <Show
                when={!props.hideActions}
                fallback={
                  <Show when={res().warnings.length > 0}>
                    <div
                      ref={revealFormResult}
                      role="status"
                      class="rounded-lg border border-warning/35 bg-surface-subtle/60 px-3 py-2 text-2xs text-warning [overflow-wrap:anywhere]"
                    >
                      {res().warnings.join(" · ")}
                    </div>
                  </Show>
                }
              >
                <div
                  ref={revealFormResult}
                  role="status"
                  class="rounded-lg border border-success/35 bg-surface-subtle/60 px-3 py-2 text-xs space-y-1 [overflow-wrap:anywhere]"
                >
                  <div class="flex items-center justify-between gap-2 min-w-0">
                    <div class="flex items-center gap-2 min-w-0">
                      <Iconify icon="iconoven:check-circle" size={14} class="shrink-0 text-success" />
                      <span class="font-medium text-fg truncate">
                        {formatSkillLabel(sk().name, sk(), sk().base)}
                      </span>
                      <span class="text-2xs text-fg-muted truncate">
                        {validationSummary()}
                      </span>
                    </div>
                    <span class="text-2xs text-success shrink-0">Valid</span>
                  </div>
                  <Show when={res().warnings.length > 0}>
                    <p class="pl-5.5 text-2xs text-warning truncate" data-rc-tip={res().warnings.join("\n")}>
                      {res().warnings.join(" · ")}
                    </p>
                  </Show>
                </div>
              </Show>
            )}
          </Show>
        )}
      </Show>

      {/* Save errors */}
      <Show when={saveErrors().length > 0}>
        <div
          ref={revealFormResult}
          role="alert"
          class="rounded-lg border border-danger/35 bg-surface-subtle/60 px-3 py-2 text-xs space-y-1 [overflow-wrap:anywhere]"
        >
          <div class="flex items-center gap-2 text-danger">
            <Iconify icon="iconoven:alert-circle" size={14} class="shrink-0" />
            <span class="font-medium">Could not save skill</span>
          </div>
          <ul class="pl-5.5 space-y-0.5 font-mono text-2xs text-fg-secondary">
            <For each={saveErrors()}>{(err) => <li>{err}</li>}</For>
          </ul>
        </div>
      </Show>

      {/* Inline footer actions (fallback when rendered standalone) */}
      <Show when={!props.hideActions}>
        <div class="rc-inventory-footer flex flex-wrap items-center justify-end gap-2">
          <Show when={props.onCancel}>
            <Button
              variant="ghost"
              size="sm"
              disabled={submitting()}
              onClick={props.onCancel}
            >
              Cancel
            </Button>
          </Show>
          <Button
            variant="secondary"
            size="sm"
            loading={validating()}
            disabled={!canValidate()}
            onClick={() => void runValidate()}
          >
            <Iconify icon="iconoven:check-circle" size={13} />
            <span>Validate</span>
          </Button>
          <Button
            type="submit"
            variant="primary"
            size="sm"
            loading={submitting()}
            disabled={!canSave()}
          >
            <Iconify icon="iconoven:save" size={13} />
            <span>{props.mode === "create" || props.mode === "duplicate" ? "Create skill" : "Save skill"}</span>
          </Button>
        </div>
      </Show>
      </div>
    </form>
  );
}
