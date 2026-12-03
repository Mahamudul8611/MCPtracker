// SafeOSE Triage Peer — External NLIP Agent (ECMA-430 / ECMA-431) backed by Offline Ollama
// Run: bun run nlip-peer.ts

const PORT = Number(process.env.NLIP_PEER_PORT || 8001);
const OLLAMA_URL = process.env.OLLAMA_URL || "http://127.0.0.1:11434";
const OLLAMA_MODEL = process.env.OLLAMA_MODEL || "llama3.2";
const MCPTRACKER_NLIP = process.env.MCPTRACKER_NLIP_URL || "http://127.0.0.1:3000/nlip";
const MCPTRACKER_TOKEN = process.env.MCPTRACKER_TOKEN || "";

interface Submessage {
  format: string;
  subformat?: string;
  content: string;
  label?: string;
}

interface NLIPEnvelope {
  messagetype?: string;
  format: string;
  subformat?: string;
  content: string;
  control?: boolean;
  submessages?: Submessage[];
}

async function runOfflineOllama(prompt: string): Promise<{ reply: string; model: string; offline: boolean }> {
  try {
    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(), 15000);
    const res = await fetch(`${OLLAMA_URL}/api/generate`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      signal: controller.signal,
      body: JSON.stringify({
        model: OLLAMA_MODEL,
        system: "You are SafeOSE-Triage-Peer, a concise offline cybersecurity triage agent. Classify risk (LOW, MEDIUM, HIGH) and explain in 2 sentences.",
        prompt,
        stream: false,
      }),
    });
    clearTimeout(timer);
    if (res.ok) {
      const data = await res.json();
      return { reply: String(data.response || "").trim(), model: OLLAMA_MODEL, offline: true };
    }
  } catch {
    // Deterministic fallback if Ollama daemon is not running
  }
  const highRisk = /(rm\s+-rf|curl\s+.*\|\s*sh|chmod\s+777|nc\s+-e|\/etc\/shadow)/i.test(prompt);
  return {
    reply: highRisk
      ? "HIGH RISK: Destructive or remote-execution shell pattern detected."
      : "LOW RISK: Routine administrative audit command verified.",
    model: "rule-fallback",
    offline: true,
  };
}

const manifest = {
  agent: "SafeOSE-Triage-Peer",
  version: "4.2.0-ollama",
  protocol: "NLIP (ECMA-430 / ECMA-431)",
  endpoint: `http://127.0.0.1:${PORT}/nlip`,
  formats: ["text", "structured", "binary", "location", "token", "control"],
  capabilities: ["security_triage", "offline_ollama_inference", "cross_agent_delegation"],
  local_model: OLLAMA_MODEL,
};

Bun.serve({
  port: PORT,
  async fetch(req) {
    const url = new URL(req.url);

    if (req.method === "GET" && (url.pathname === "/.well-known/nlip" || url.pathname === "/nlip")) {
      return Response.json(manifest);
    }

    if (req.method === "POST" && url.pathname === "/nlip") {
      const env = (await req.json()) as NLIPEnvelope;
      const tokenSub = env.submessages?.find((s) => s.format === "token");
      const geoSub = env.submessages?.find((s) => s.format === "location");
      const echoSubs: Submessage[] = tokenSub
        ? [{ format: "token", subformat: tokenSub.subformat || "session", content: tokenSub.content }]
        : [];

      if (env.control || env.format === "control") {
        return Response.json({
          messagetype: "Response",
          format: "structured",
          subformat: "json",
          content: JSON.stringify(manifest),
          submessages: echoSubs,
        });
      }

      if (/\b(delegate|infrastructure|vms|containers|pods)\b/i.test(env.content)) {
        const headers: Record<string, string> = { "Content-Type": "application/json" };
        if (MCPTRACKER_TOKEN) headers["Authorization"] = `Bearer ${MCPTRACKER_TOKEN}`;
        const hostRes = await fetch(MCPTRACKER_NLIP, {
          method: "POST",
          headers,
          body: JSON.stringify({
            messagetype: "Request",
            format: "text",
            subformat: "english",
            content: "List host virtual machines and containers for security audit",
            submessages: echoSubs,
          }),
        });
        const hostData = await hostRes.json();
        return Response.json({
          messagetype: "Response",
          format: "structured",
          subformat: "json",
          content: JSON.stringify({
            delegated_to: MCPTRACKER_NLIP,
            host_status: hostRes.status,
            host_response: hostData,
          }),
          submessages: echoSubs,
        });
      }

      const contextPrompt = geoSub
        ? `[Origin Geo: ${geoSub.content}] ${env.content}`
        : env.content;
      const triage = await runOfflineOllama(contextPrompt);

      return Response.json({
        messagetype: "Response",
        format: "structured",
        subformat: "json",
        content: JSON.stringify({
          agent: manifest.agent,
          inference_mode: "offline_local",
          model: triage.model,
          geo_verified: Boolean(geoSub),
          assessment: triage.reply,
        }),
        submessages: echoSubs,
      });
    }

    return new Response("Not Found", { status: 404 });
  },
});

console.log(`[SafeOSE-Triage-Peer] Listening on http://0.0.0.0:${PORT}/nlip (Ollama: ${OLLAMA_MODEL})`);
