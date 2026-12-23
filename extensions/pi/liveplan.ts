import { spawnSync } from "node:child_process";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";

type JsonObject = Record<string, any>;

interface Decision {
	block?: boolean;
	continue?: boolean;
	advice?: string;
}

const DEFAULT_BIN = "/workspace/bin/cc-ecloop";

function binPath(): string {
	return process.env.CC_BIN?.trim() || DEFAULT_BIN;
}

function runCC(args: string[], cwd: string, input?: string, timeout = 120000): Decision | undefined {
	try {
		const result = spawnSync(binPath(), args, {
			cwd,
			input,
			encoding: "utf8",
			timeout,
			maxBuffer: 16 * 1024 * 1024,
			env: process.env,
		});
		if (result.error || result.status !== 0) return undefined;
		return JSON.parse(result.stdout ?? "") as Decision;
	} catch {
		return undefined;
	}
}

function contentToText(content: unknown): string {
	if (typeof content === "string") return content;
	if (!Array.isArray(content)) return "";
	const parts: string[] = [];
	for (const item of content) {
		if (typeof item === "string") parts.push(item);
		else if (item && typeof item === "object") {
			const o = item as JsonObject;
			if (typeof o.text === "string") parts.push(o.text);
			else if (typeof o.thinking === "string") parts.push(o.thinking);
		}
	}
	return parts.join("\n");
}

function guidance(content: string) {
	return {
		type: "custom_message" as const,
		customType: "liveplan-guidance",
		content,
		display: true,
	};
}

export default function (pi: ExtensionAPI) {
	let thought = "";
	let started = false;

	pi.on("before_agent_start", async (event, ctx) => {
		if (started || event.messageType !== "user" || typeof event.prompt !== "string" || !event.prompt.trim()) {
			return undefined;
		}
		started = true;
		const dir = fs.mkdtempSync(path.join(os.tmpdir(), "cc-liveplan-"));
		try {
			const issueFile = path.join(dir, "issue.txt");
			fs.writeFileSync(issueFile, event.prompt, "utf8");
			runCC(["liveplan", "init", "--repo", ctx.cwd, "--issue-file", issueFile], ctx.cwd, undefined, 20000);
		} catch {
		} finally {
			fs.rmSync(dir, { recursive: true, force: true });
		}
		return undefined;
	});

	pi.on("message_end", async (event, _ctx) => {
		const msg = event.message as JsonObject;
		if (msg?.role === "assistant") {
			const text = contentToText(msg.content);
			if (text.trim()) thought = text;
		}
	});

	pi.on("tool_call", async (event, ctx) => {
		const ev = { tool: event.toolName, input: event.input as JsonObject, thought };
		const d = runCC(["liveplan", "step", "--repo", ctx.cwd], ctx.cwd, JSON.stringify(ev));
		if (!d?.block) return undefined;
		return { block: true, reason: d.advice || "[Plan Refiner Guidance]\n\nThis action was blocked by the LivePlan monitor." };
	});

	pi.on("tool_result", async (event, ctx) => {
		const ev = {
			tool: event.toolName,
			input: event.input as JsonObject,
			output: contentToText(event.content),
			is_error: Boolean(event.isError),
			thought,
		};
		runCC(["liveplan", "observe", "--repo", ctx.cwd], ctx.cwd, JSON.stringify(ev), 20000);
		return undefined;
	});

	pi.on("turn_end", async (event, ctx) => {
		const msg = event.message as JsonObject;
		const ev = { tool: "", thought: contentToText(msg?.content) || thought };
		const d = runCC(["liveplan", "turn", "--repo", ctx.cwd], ctx.cwd, JSON.stringify(ev));
		thought = "";
		if (!d?.advice) return undefined;
		return {
			entries: [...event.entries, guidance(d.advice)],
			continue: Boolean(d.continue) || event.toolResults.length === 0,
		};
	});

	pi.on("agent_before_settle", async (event, ctx) => {
		const d = runCC(["liveplan", "settle", "--repo", ctx.cwd], ctx.cwd);
		if (!d?.continue || !d.advice) return undefined;
		return {
			entries: [...event.entries, guidance(d.advice)],
			continue: true,
		};
	});
}
