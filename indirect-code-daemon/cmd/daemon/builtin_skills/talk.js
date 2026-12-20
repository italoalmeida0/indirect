import talkBase from "skill:talk_base";

export default {
  ...talkBase,
  name: "talk",
  description: "Conversational agent with web research, no workspace access",
  base: true,
  order: 40,
  icon: "iconoven:messages",
  usable: "deny",
  mode: "talk",
};
