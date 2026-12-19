package main

import acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"

// pi's MCP tools are `mcp__<server>__<tool>`; the host's mount is the server "vantaloom" (bridge/files.go).
var piMCPMountPrefixes = []string{"mcp__vantaloom__"}

// pi's own tools as flow rows. Vantaloom's session tools the bridge's extension registers (update_plan, ask_user,
// spawn_subagent…) keep their Vantaloom names, which the host assimilates as its own.
var piToolAssimilationRules = []*acphostv1.NativeToolAssimilationRule{
	{
		NativeNames:   []string{"read"},
		FlowKind:      "read",
		ActionLabel:   "读取",
		AcpKind:       "read",
		CanonicalTool: "vantaloom_read_file",
	},
	{
		NativeNames:   []string{"ls"},
		FlowKind:      "read",
		ActionLabel:   "探索",
		AcpKind:       "read",
		CanonicalTool: "vantaloom_glob",
	},
	{
		NativeNames:   []string{"find"},
		FlowKind:      "search",
		ActionLabel:   "搜索",
		AcpKind:       "search",
		CanonicalTool: "vantaloom_glob",
	},
	{
		NativeNames:   []string{"grep"},
		FlowKind:      "search",
		ActionLabel:   "搜索",
		AcpKind:       "search",
		CanonicalTool: "vantaloom_grep",
	},
	{
		NativeNames:   []string{"edit"},
		FlowKind:      "change",
		ActionLabel:   "编辑",
		AcpKind:       "edit",
		CanonicalTool: "vantaloom_edit_file",
	},
	{
		NativeNames:   []string{"write"},
		FlowKind:      "change",
		ActionLabel:   "编辑",
		AcpKind:       "edit",
		CanonicalTool: "vantaloom_write_file",
	},
	{
		NativeNames:   []string{"bash", "powershell"},
		FlowKind:      "tool",
		ActionLabel:   "运行",
		AcpKind:       "execute",
		CanonicalTool: "vantaloom_exec",
	},
	{
		NativeNames: []string{"list_mcp_resources", "list_mcp_resource_templates", "read_mcp_resource"},
		FlowKind:    "read",
		ActionLabel: "读取",
		AcpKind:     "read",
		Trait:       acphostv1.NativeToolTrait_NATIVE_TOOL_TRAIT_MCP_RESOURCE,
	},
}
