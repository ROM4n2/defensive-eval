// Managed by dfs-cli: Pi stop adapter
import type { ExtensionAPI, ExtensionContext } from "@earendil-works/pi-coding-agent";

type Verdict = {
  status: "pass" | "blocked" | "unavailable";
  reason?: string;
  retry?: boolean;
};

const unavailable = (reason: string): Verdict => ({ status: "unavailable", reason });

async function checkStop(pi: ExtensionAPI, ctx: ExtensionContext): Promise<Verdict> {
  try {
    // Reuse the structured Stop verdict, including the repository retry policy.
    // Only this transport is shared; Pi's continuation is handled below.
    const result = await pi.exec("dfs-cli", ["check", "--mode", "stop", "--claude-hook"], {
      cwd: ctx.cwd,
      timeout: 10_000,
      maxBuffer: 16_384,
    });
    if (result.code !== 0 || result.killed || result.truncated || result.stderr.trim()) {
      return unavailable("DFS check did not complete; verify dfs-cli is runnable on Pi's PATH.");
    }
    if (!result.stdout.trim()) return { status: "pass" };
    const reply = JSON.parse(result.stdout);
    if (reply?.decision === "block" && typeof reply.reason === "string") {
      return { status: "blocked", reason: reply.reason, retry: true };
    }
    if (reply?.continue === false && typeof reply.stopReason === "string") {
      return { status: "blocked", reason: reply.stopReason };
    }
  } catch {
    // A missing command, timeout, or invalid reply is not a successful check.
  }
  return unavailable("DFS check did not return a valid verdict; run dfs-cli check --mode stop manually.");
}

const MAX_RETRIES = 3;

export default function dfsStop(pi: ExtensionAPI): void {
  let retries = 0;
  let verdict = unavailable("Pi settled without completing the DFS check.");
  pi.on("agent_before_settle", async (event, ctx) => {
    if (event.outcome !== "completed") {
      verdict = unavailable("Pi did not complete the model run; DFS was not verified.");
      return;
    }
    verdict = await checkStop(pi, ctx);
    if (verdict.status !== "blocked" || !verdict.retry || !verdict.reason || retries >= MAX_RETRIES) return;
    retries += 1;
    return {
      entries: [...event.entries, {
        type: "custom_message",
        customType: "dfs-stop",
        content: verdict.reason,
        display: true,
      }],
      continue: true,
    };
  });
  pi.on("agent_settled", (event, ctx) => {
    const final = event.aborted ? unavailable("Pi was aborted.") : verdict;
    const { status, reason } = final;
    // Do not pollute JSON/RPC stdout or misrepresent Pi's own exit code.
    if (ctx.mode !== "tui") process.stderr.write("[DFS-PI] " + JSON.stringify({ status, reason }) + "\n");
    if (ctx.hasUI && status !== "pass") ctx.ui.notify(reason ?? "DFS did not verify this run.", "warning");
    retries = 0;
    verdict = unavailable("Pi settled without completing the DFS check.");
  });
}
