// Vantaloom's bridge extension for pi. The acp-pi plugin writes it into the throwaway pi config folder of every pi it
// starts and loads it with `-e`. It decides nothing itself: each hook asks the Go bridge over pi's extension-dialog
// channel (`ctx.ui.input` with a "vantaloom/<method>" title and a JSON request as the placeholder; in RPC mode that is
// an `extension_ui_request` the bridge answers with JSON) and does what the answer says.
//
//   tool_call            → "permission": pi's own tools that change things (and MCP tools Vantaloom does not run) ask first
//   before_agent_start   → "turn": a /plan turn narrows the tools to read-only ones; the next turn restores them
//   turn_end             → "inbox" (step): what the user sent meanwhile goes into the context before the next request
//   agent_before_settle  → "inbox" (end): something arrived as pi was about to stop → it carries on in the same turn
//   message_end          → an answer that broke off or is empty becomes a failure pi repeats by itself
//   registered tools     → "tool": Vantaloom's session tools (plan, questions, sub-agents) run in the bridge
//   /vantaloom-reflect   → "reflection" / "reflected": a danger reflection (L75), started by the bridge over RPC
//                          `prompt` (an extension command runs at once, even mid-run, and adds nothing to the session)
import { readFileSync } from "node:fs";
// Static on purpose: pi loads extensions through jiti, which maps this package name to pi's own bundled module. A dynamic
// import() bypasses that mapping and is resolved natively from this file's folder, where no such package exists — with
// the downloaded pi.exe it always failed ("Cannot find package", 12-17 on the real machine).
import { convertToLlm } from "@earendil-works/pi-coding-agent";

const spec = JSON.parse(readFileSync(process.env.VTL_PI_BRIDGE_SPEC, "utf8"));
const gated = new Set(spec.gatedTools ?? []);
const readOnlyBuiltins = new Set(spec.readOnlyBuiltins ?? []);
const sessionTools = new Map((spec.tools ?? []).map((t) => [t.name, t]));
const hostMcpPrefix = spec.hostMcpPrefix ?? "mcp__vantaloom__";
const readOnlyHostMcpTools = new Set([
	"vantaloom_remote_read",
	"vantaloom_remote_search",
	"vantaloom_read_file",
	"vantaloom_glob",
	"vantaloom_grep",
	"vantaloom_whoami",
	"vantaloom_session_list",
	"vantaloom_session_events",
	"vantaloom_process_output",
	"vantaloom_terminal_list",
	"vantaloom_terminal_read",
	"vantaloom_browser_inspect",
	"vantaloom_browser_screenshot",
	"vantaloom_browser_pages",
	"vantaloom_web_search",
	"vantaloom_web_read",
]);
const localFsTools = new Set(["read", "write", "edit", "grep", "find", "ls"]);

function extractMachineUriFromInput(input) {
	if (!input || typeof input !== "object") return "";
	for (const key of ["path", "file_path", "filePath", "cwd", "dir", "directory"]) {
		const val = input[key];
		if (typeof val === "string" && /^\s*machine:\/\//i.test(val)) {
			return val.trim();
		}
	}
	return "";
}

async function ask(ctx, method, request) {
	const raw = await ctx.ui.input("vantaloom/" + method, JSON.stringify(request ?? {}));
	if (typeof raw !== "string" || raw === "") throw new Error(`Vantaloom did not answer "${method}"`);
	const answer = JSON.parse(raw);
	if (answer.error) throw new Error(answer.error);
	return answer;
}

function annotationsOf(pi, name) {
	return pi.getAllTools().find((t) => t.name === name)?.annotations ?? {};
}

// A tool asks first when it is one of pi's own tools that change things, or an MCP tool pi runs itself (not one of
// Vantaloom's, which Vantaloom approves on its side) that does not say it only reads.
function needsPermission(pi, name) {
	if (gated.has(name)) return true;
	if (name.startsWith("mcp__") && !name.startsWith(hostMcpPrefix)) return annotationsOf(pi, name).readOnlyHint !== true;
	return false;
}

function isReadOnly(pi, name) {
	if (readOnlyBuiltins.has(name)) return true;
	const own = sessionTools.get(name);
	if (own) return own.readOnly === true;
	if (name.startsWith(hostMcpPrefix) && readOnlyHostMcpTools.has(name.slice(hostMcpPrefix.length))) {
		return true;
	}
	return annotationsOf(pi, name).readOnlyHint === true;
}

// Danger reflection (L75), pi natively: the same model is asked once on exactly the transcript pi last sent it (its
// leading system message with the tool declarations, then the history — the cached prefix), with one user message
// appended. Nothing is written to the session and no tool runs; the reply, any tool call the model made and the usage
// go back to the bridge.
async function reflectOnce(pi, ctx, lastRequest, request, controller) {
	if (!Array.isArray(lastRequest) || lastRequest.length === 0) return { unsupported: "pi has sent no model request in this session yet" };
	if (!ctx.model) return { unsupported: "pi has no model selected" };
	const messages = [...convertToLlm(lastRequest), { role: "user", content: [{ type: "text", text: request.question }], timestamp: Date.now() }];
	const level = pi.getThinkingLevel();
	const maxBytes = request.maxOutputBytes > 0 ? request.maxOutputBytes : 16384;
	let timedOut = false;
	let capped = false;
	const timer = setTimeout(() => {
		timedOut = true;
		controller.abort();
	}, Math.max(1000, request.timeoutMs || 90000));
	const encoder = new TextEncoder();
	let streamed = "";
	let bytes = 0;
	try {
		const stream = ctx.modelRegistry.streamSimple(ctx.model, { messages }, {
			reasoning: level && level !== "off" ? level : undefined,
			sessionId: ctx.sessionManager.getSessionId(),
			signal: controller.signal,
		});
		for await (const event of stream) {
			if (event.type !== "text_delta") continue;
			streamed += event.delta;
			bytes += encoder.encode(event.delta).length;
			if (bytes >= maxBytes) {
				capped = true;
				controller.abort();
				break;
			}
		}
		const message = await stream.result().catch(() => null);
		const content = Array.isArray(message?.content) ? message.content : [];
		const text = content.filter((c) => c.type === "text").map((c) => c.text).join("");
		const answer = {
			text: capped || !text ? streamed : text,
			toolCalls: content.filter((c) => c.type === "toolCall").map((c) => ({ name: c.name, arguments: JSON.stringify(c.arguments ?? {}) })),
		};
		const u = message?.usage;
		if (u) answer.usage = { input: u.input, output: u.output, cacheRead: u.cacheRead, cacheWrite: u.cacheWrite, totalTokens: u.totalTokens };
		if (message?.stopReason === "error") answer.error = message.errorMessage || "the model request failed";
		else if (message?.stopReason === "aborted" && !capped) answer.error = timedOut ? "timed out" : "stopped";
		return answer;
	} finally {
		clearTimeout(timer);
	}
}

async function takeInbox(ctx, moment, event) {
	const answer = await ask(ctx, "inbox", { moment });
	if (!answer.text) return undefined;
	return {
		entries: [...event.entries, { type: "custom_message", customType: "vantaloom-inbox", content: answer.text, display: true }],
		continue: true,
	};
}

export default function (pi) {
	for (const tool of spec.tools ?? []) {
		pi.registerTool({
			name: tool.name,
			label: tool.label,
			description: tool.description,
			parameters: tool.parameters,
			async execute(toolCallId, params, _signal, _onUpdate, ctx) {
				const answer = await ask(ctx, "tool", { name: tool.name, toolCallId, params });
				return {
					content: [{ type: "text", text: answer.output ?? "" }],
					details: undefined,
					isError: answer.isError === true,
					terminate: answer.endsTurn === true,
				};
			},
		});
	}

	pi.on("tool_call", async (event, ctx) => {
		const toolLower = String(event.toolName ?? "").toLowerCase();
		if (localFsTools.has(toolLower)) {
			const badUri = extractMachineUriFromInput(event.input);
			if (badUri) {
				return {
					block: true,
					reason: `Remote URI "${badUri}" cannot be accessed with local filesystem tool "${event.toolName}". Parse machine://<machine>/<path> and call ${hostMcpPrefix}vantaloom_remote_read, ${hostMcpPrefix}vantaloom_remote_search, ${hostMcpPrefix}vantaloom_remote_write, ${hostMcpPrefix}vantaloom_remote_edit, or ${hostMcpPrefix}vantaloom_transfer_file with { "machine": "<id>", "path": "<remotePath>" } instead.`,
				};
			}
		}
		if (!needsPermission(pi, event.toolName)) return undefined;
		const answer = await ask(ctx, "permission", { toolCallId: event.toolCallId, toolName: event.toolName, input: event.input });
		if (answer.allow === true) return undefined;
		return { block: true, reason: answer.reason || "The user denied this tool call." };
	});

	let toolsBeforePlan = null;
	pi.on("before_agent_start", async (event, ctx) => {
		if (event.messageType !== "user") return undefined;
		const answer = await ask(ctx, "turn", {});
		if (answer.plan === true) {
			if (toolsBeforePlan === null) toolsBeforePlan = pi.getActiveTools();
			pi.setActiveTools(toolsBeforePlan.filter((name) => isReadOnly(pi, name)));
		} else if (toolsBeforePlan !== null) {
			pi.setActiveTools(toolsBeforePlan);
			toolsBeforePlan = null;
		}
		return undefined;
	});

	// The transcript of pi's latest model request, kept by reference (pi builds a fresh copy for every request).
	// When a turn finishes without pending tool calls, lastSettled appends its assistant message for L82 post-turn reflection.
	let lastRequest = null;
	let lastSettled = null;
	pi.on("turn_end", async (event, ctx) => {
		if (event.outcome === "completed" && event.toolResults.length === 0 && Array.isArray(lastRequest)) {
			lastSettled = event.message ? [...lastRequest, event.message] : lastRequest;
		}
		if (event.outcome !== "completed" || event.toolResults.length === 0) return undefined;
		return takeInbox(ctx, "step", event);
	});

	pi.on("agent_before_settle", async (event, ctx) => {
		if (event.outcome !== "completed") return undefined;
		return takeInbox(ctx, "end", event);
	});

	pi.on("context_with_system", (event) => {
		lastRequest = event.messages;
		lastSettled = null;
		return undefined;
	});

	// pi repeats a request when it knows the words of the failure. It does not know the gateway's for a connection that
	// broke in the middle of an answer, and it takes an empty answer for the end of the task. The second empty answer in
	// a row stands.
	const knownToPass = "stream disconnected before completion: ";
	let emptyBefore = false;
	pi.on("message_end", (event) => {
		const message = event.message;
		if (message?.role !== "assistant") return undefined;
		if (message.stopReason === "error" && /stream_interrupted|disconnected mid-output/i.test(message.errorMessage ?? "")) {
			return { message: { ...message, errorMessage: knownToPass + message.errorMessage } };
		}
		if (message.stopReason !== "stop") return undefined;
		const empty = !(message.content ?? []).some((part) => part.type === "toolCall" || (part.type === "text" && part.text?.trim()));
		const again = empty && !emptyBefore;
		emptyBefore = again;
		return again ? { message: { ...message, stopReason: "error", errorMessage: knownToPass + "模型没有返回内容" } } : undefined;
	});

	const reflections = new Map(); // reflection id -> AbortController
	pi.registerCommand("vantaloom-reflect", {
		description: "Vantaloom danger reflection (internal)",
		handler: async (args, ctx) => {
			const id = String(args ?? "").trim();
			const request = await ask(ctx, "reflection", { id });
			const controller = new AbortController();
			reflections.set(id, controller);
			let answer;
			try {
				answer = await reflectOnce(pi, ctx, lastSettled ?? lastRequest, request, controller);
			} catch (err) {
				answer = { error: String(err?.message ?? err) };
			} finally {
				reflections.delete(id);
			}
			await ask(ctx, "reflected", { id, ...answer });
		},
	});
	pi.registerCommand("vantaloom-reflect-stop", {
		description: "Vantaloom danger reflection stop (internal)",
		handler: async (args) => {
			reflections.get(String(args ?? "").trim())?.abort();
		},
	});
}
