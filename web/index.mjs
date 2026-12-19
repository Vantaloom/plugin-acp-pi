import {
  createAcpAgentPlugin,
  createLobeAgentBrandIcon,
  LobeBrandIcons,
} from "@vantaloom/plugin-sdk";

const PiBrandIcon = createLobeAgentBrandIcon(
  LobeBrandIcons.Pi,
  "PiBrandIcon"
);

export default createAcpAgentPlugin({
  runtimeId: "pi",
  pluginId: "official.acp-pi",
  defaultName: "pi",
  order: 20,
  description:
    "pi ACP 独立适配器插件（official.acp-pi）：停用或卸载时同步撤下专属设置页与品牌图标。",
  brandIcon: PiBrandIcon,
  supportsHostAutoMode: true,
  subagentModels: {
    mode: "list",
    allPools: true,
    supportsInheritSwitch: true,
  },
});
