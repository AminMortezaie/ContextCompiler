import { spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";

type JsonObject = Record<string, any>;

interface ToolEvent {
	tool: string;
	input?: JsonObject;
	output?: string;
	is_error?: boolean;
}

type Contract = JsonObject & { issue_hash?: string };

interface GateDecision {
	hold?: boolean;
	reason?: string;
	missing?: Array<{ id?: string; target?: string; description?: string }>;
}

interface SettleDecision {
	continue?: boolean;
	reason?: string;
}

const DEFAULT_BIN = "/workspace/bin/cc-ecloop";

function binPath(): string {
	return process.env.CC_BIN?.trim() || DEFAULT_BIN;
}

function runCC(args: string[], cwd: string, input?: string, timeout = 20000): { ok: boolean; stdout: string } {
	try {
		const result = spawnSync(binPath(), args, {
			cwd,
			input,
			encoding: "utf8",
			timeout,
			maxBuffer: 16 * 1024 * 1024,
			env: process.env,
		});
		if (result.error || result.status !== 0) {
			return { ok: false, stdout: result.stdout ?? "" };
		}
		return { ok: true, stdout: result.stdout ?? "" };
	} catch {
		return { ok: false, stdout: "" };
	}
}

function parseJSON<T>(text: string): T | undefined {
	try {
		return JSON.parse(text) as T;
	} catch {
		return undefined;
	}
}

function issueHash(issue: string): string {
	return createHash("sha256").update(issue).digest("hex").slice(0, 16);
}

function loadContract(repo: string): Contract | undefined {
	const r = runCC(["ecloop", "contract", "--repo", repo], repo);
	if (!r.ok) return undefined;
	return parseJSON<Contract>(r.stdout);
}

function compileContract(repo: string, issue: string): Contract | undefined {
	let dir: string | undefined;
	try {
		dir = fs.mkdtempSync(path.join(os.tmpdir(), "cc-ecloop-"));
		const issueFile = path.join(dir, "issue.txt");
		fs.writeFileSync(issueFile, issue, "utf8");
		const r = runCC(["ecloop", "compile", "--repo", repo, "--issue-file", issueFile], repo, undefined, 180000);
		if (!r.ok) return undefined;
		return loadContract(repo);
	} catch {
		return undefined;
	} finally {
		if (dir) {
			try {
				fs.rmSync(dir, { recursive: true, force: true });
			} catch {}
		}
	}
}

function contractText(contract: Contract): string {
	return `ECLoop evidence contract (JSON):\n${JSON.stringify(contract, null, 2)}`;
}

function contentToText(content: unknown): string {
	if (typeof content === "string") return content;
	if (!Array.isArray(content)) return "";
	const parts: string[] = [];
	for (const item of content) {
		if (typeof item === "string") {
			parts.push(item);
		} else if (item && typeof item === "object" && (item as JsonObject).type === "text") {
			const text = (item as JsonObject).text;
			if (typeof text === "string") parts.push(text);
		}
	}
	return parts.join("\n");
}

function missingReason(decision: GateDecision): string {
	const base = decision.reason || "ecloop hold: required evidence is missing before changing source";
	const missing = (decision.missing ?? [])
		.map((c) => c.description || c.target || c.id || "")
		.filter((s) => s.length > 0);
	if (missing.length === 0) return base;
	if (missing.every((s) => base.includes(s))) return base;
	return `${base}\nMissing evidence: ${missing.join("; ")}`;
}

export default function (pi: ExtensionAPI) {
	let currentTask: string | undefined;
	let injectedFor: string | undefined;
	let compiledFor: string | undefined;
	let continuedFor: string | undefined;

	function beginTask(issue: string): string {
		const key = issueHash(issue);
		if (key !== currentTask) {
			currentTask = key;
			injectedFor = undefined;
			compiledFor = undefined;
			continuedFor = undefined;
		}
		return key;
	}

	pi.on("before_agent_start", async (event, ctx) => {
		if (event.messageType !== "user" || typeof event.prompt !== "string" || !event.prompt.trim()) {
			return undefined;
		}
		const issue = event.prompt;
		const key = beginTask(issue);
		if (injectedFor === key) return undefined;

		let contract = loadContract(ctx.cwd);
		if (!contract || contract.issue_hash !== key) {
			if (compiledFor !== key) {
				compiledFor = key;
				contract = compileContract(ctx.cwd, issue);
			}
		}
		if (!contract) return undefined;

		injectedFor = key;
		return {
			message: {
				customType: "ecloop-contract",
				content: contractText(contract),
				display: true,
			},
		};
	});

	pi.on("tool_call", async (event, ctx) => {
		const ev: ToolEvent = {
			tool: event.toolName,
			input: event.input as JsonObject,
		};
		const r = runCC(["ecloop", "gate", "--repo", ctx.cwd], ctx.cwd, JSON.stringify(ev));
		if (!r.ok) return undefined;
		const decision = parseJSON<GateDecision>(r.stdout);
		if (!decision || !decision.hold) return undefined;
		return { block: true, reason: missingReason(decision) };
	});

	pi.on("tool_result", async (event, ctx) => {
		const ev: ToolEvent = {
			tool: event.toolName,
			input: event.input as JsonObject,
			output: contentToText(event.content),
			is_error: Boolean(event.isError),
		};
		runCC(["ecloop", "observe", "--repo", ctx.cwd], ctx.cwd, JSON.stringify(ev));
		return undefined;
	});

	pi.on("agent_before_settle", async (event, ctx) => {
		const taskKey = currentTask ?? "";
		if (continuedFor === taskKey) return undefined;
		const r = runCC(["ecloop", "settle", "--repo", ctx.cwd], ctx.cwd);
		if (!r.ok) return undefined;
		const decision = parseJSON<SettleDecision>(r.stdout);
		if (!decision || !decision.continue) return undefined;
		continuedFor = taskKey;
		const reason = decision.reason || "ECLoop continuation: required evidence is unmet or the patch is empty.";
		return {
			entries: [
				...event.entries,
				{
					type: "custom_message" as const,
					customType: "ecloop-continuation",
					content: reason,
					display: true,
				},
			],
			continue: true,
		};
	});
}
