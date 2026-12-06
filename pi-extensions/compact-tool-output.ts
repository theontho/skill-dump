// Compact tool rows, in the style of Claude Code:
//   running:   ● $ make test
//                ⎿ last two lines of live output
//   finished:  ● $ make test · ✓ 240 lines · 3.1s
// Click a row (fullscreen mode) or press Ctrl+O (all rows) to expand into the
// full built-in rendering. Rendering only: tool execution and prompts are
// untouched. Delete this file to restore Pi's defaults.
// @ts-nocheck

import { truncateToWidth } from "@earendil-works/pi-tui";

// Tools left on their own renderer (subagent has its own live progress view).
const KEEP = new Set(["subagent"]);
const LIVE_LINES = 2;

class Lines {
	constructor(lines = []) {
		this.lines = lines;
	}
	setLines(lines) {
		this.lines = lines;
	}
	invalidate() {}
	render(width) {
		const w = Math.max(1, width);
		return this.lines.map((line) => truncateToWidth(line, w, "…"));
	}
}

const ours = new WeakSet();
function reuse(last, lines) {
	if (last && ours.has(last)) {
		last.setLines(lines);
		return last;
	}
	const component = new Lines(lines);
	ours.add(component);
	return component;
}

const flat = (s) => String(s ?? "").replace(/\s+/g, " ").trim();

function textOf(result) {
	return (result?.content ?? [])
		.filter((part) => part?.type === "text")
		.map((part) => part.text ?? "")
		.join("\n");
}

function nonEmpty(output) {
	return output.split("\n").filter((l) => l.trim());
}

function title(toolName, args, theme) {
	const a = args ?? {};
	const name = (s) => theme.fg("toolTitle", theme.bold(s));
	const arg = (s) => theme.fg("accent", s);
	switch (toolName) {
		case "bash":
		case "powershell":
			return name("$ ") + arg(flat(a.command));
		case "read": {
			const range = a.offset || a.limit ? theme.fg("dim", `:${a.offset ?? 1}${a.limit ? `+${a.limit}` : ""}`) : "";
			return name("read ") + arg(a.path ?? "") + range;
		}
		case "edit":
		case "write":
			return name(`${toolName} `) + arg(a.path ?? "");
		case "grep":
			return name("grep ") + arg(JSON.stringify(a.pattern ?? "")) + theme.fg("dim", a.path ? ` ${a.path}` : "");
		case "find":
			return name("find ") + arg(a.pattern ?? "") + theme.fg("dim", a.path ? ` ${a.path}` : "");
		case "ls":
			return name("ls ") + arg(a.path ?? ".");
		default: {
			const parts = Object.entries(a)
				.filter(([, v]) => v !== undefined && v !== null && v !== "")
				.map(([k, v]) => `${k}=${flat(typeof v === "string" ? v : JSON.stringify(v)).slice(0, 60)}`);
			return name(`${toolName} `) + theme.fg("dim", parts.join(" "));
		}
	}
}

function summary(toolName, args, result, context, theme) {
	const output = textOf(result);
	const lines = nonEmpty(output);
	const exit = /exited with code (\d+)/.exec(output);
	const failed = Boolean(context?.isError) || (exit && exit[1] !== "0");
	const secs = context?.durationMs != null ? ` · ${(context.durationMs / 1000).toFixed(1)}s` : "";
	const plural = (n, w) => `${n} ${w}${n === 1 ? "" : "s"}`;

	let size;
	if ((result?.content ?? []).some((p) => p?.type === "image")) size = "image";
	else if (toolName === "edit" && result?.details?.diff) {
		let add = 0;
		let del = 0;
		for (const l of result.details.diff.split("\n")) {
			if (l.startsWith("+") && !l.startsWith("+++")) add++;
			else if (l.startsWith("-") && !l.startsWith("---")) del++;
		}
		size = `${theme.fg("success", `+${add}`)} ${theme.fg("error", `-${del}`)}`;
	} else if (toolName === "write") size = plural(String(args?.content ?? "").split("\n").length, "line");
	else size = lines.length === 0 ? "no output" : plural(lines.length, "line");

	if (failed) {
		const status = exit ? `exit ${exit[1]}` : "error";
		const why = lines.find((l) => !/exited with code/.test(l)) ?? "";
		return {
			failed,
			text:
				theme.fg("error", ` · ✗ ${status}`) +
				theme.fg("dim", ` · ${size}${secs}`) +
				(why ? theme.fg("muted", ` · ${flat(why)}`) : ""),
		};
	}
	return { failed, text: theme.fg("dim", " · ") + theme.fg("success", "✓ ") + theme.fg("dim", `${size}${secs}`) };
}

export default function (pi) {
	pi.registerToolRenderer((toolName, next) => {
		const base = next();
		if (KEEP.has(toolName)) return base;

		return {
			...(base ?? {}),
			renderShell: "self",

			renderCall(args, theme, context) {
				const state = context.state;
				state.title = title(toolName, args, theme);
				const bullet = context.executionStarted ? theme.fg("warning", "●") : theme.fg("dim", "○");
				const component = reuse(context.lastComponent, [`${bullet} ${state.title}`]);
				state.callComponent = component;
				return component;
			},

			renderResult(result, options, theme, context) {
				const state = context.state;
				const head = state.callComponent;
				const output = textOf(result);

				if (options.isPartial) {
					if (head) head.setLines([`${theme.fg("warning", "●")} ${state.title}`]);
					const live = nonEmpty(output).slice(-LIVE_LINES);
					return reuse(
						context.lastComponent,
						live.map((l, i) => theme.fg("dim", `  ${i === 0 ? "⎿" : " "} ${l}`)),
					);
				}

				const s = summary(toolName, context.args, result, context, theme);
				const bullet = s.failed ? theme.fg("error", "●") : theme.fg("success", "●");
				if (head) head.setLines([`${bullet} ${state.title}${s.text}`]);

				if (options.expanded) {
					const ctx =
						context.lastComponent && ours.has(context.lastComponent)
							? { ...context, lastComponent: undefined }
							: context;
					if (base?.renderResult) return base.renderResult(result, options, theme, ctx);
					return reuse(undefined, output.split("\n").map((l) => theme.fg("toolOutput", l)));
				}
				return reuse(context.lastComponent, []);
			},
		};
	});
}
