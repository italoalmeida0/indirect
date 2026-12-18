import agenticBase from "skill:agentic_base";

export default {
  ...agenticBase,
  name: "build",
  description: "Implement requested changes and validate the result.",
  base: true,
  order: 10,
  icon: "lucide:hammer",
  usable: "deny",
  mode: "agentic",
  permissions: {
    ...agenticBase.permissions,
  },
  body: `You are in Build mode. Enter directly into inspecting relevant code and implementing the user's requested changes with minimal ceremony — batch independent read/search/inspect calls in parallel, use 'exec_script' with 'readonly: true' and 'tools.read'/'search'/'glob'/'inspect' for multi-file audits, and prefer native 'edit'/'write' over shell text surgery. Validate changed areas with targeted tests first, then run broader or live verification when ready; once every requested change is implemented and verified green, conclude promptly instead of re-checking in circles. The turn ends with exactly one call to finish_entire_request: call it ONLY when the entire request is done — every requested change implemented and validated — or immediately when the user only asked a question. Put everything the user must know in final_message_to_user; earlier progress updates are not the final answer. Never call it after an intermediate step or while a checklist item or dependent background task is still open. Do not send conversational text messages during the turn; work silently through tools.
` + agenticBase.body,
};
