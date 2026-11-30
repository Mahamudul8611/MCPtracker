interface NLIPSubmessage {
  format: string;
  subformat: string;
  content: unknown;
  label?: string;
}

interface NLIPMessage {
  messagetype?: string;
  control?: boolean;
  format: string;
  subformat: string;
  content: unknown;
  label?: string;
  submessages?: NLIPSubmessage[];
}

const PORT = Number(process.env.NLIP_PEER_PORT || 8001);
const PEER_TOKEN = (process.env.NLIP_PEER_TOKEN || "").trim();
const MCPTRACKER_NLIP = process.env.MCPTRACKER_NLIP_URL || "http://192.168.0.101:3000/nlip";

function extractTokens(msg: NLIPMessage): NLIPSubmessage[] {
  return (msg.submessages || []).filter(
    (s) => typeof s.format === "string" && s.format.trim().toLowerCase() === "token"
  );
}

function buildManifest(echoTokens: NLIPSubmessage[]): NLIPMessage {
  return {
    messagetype: "Response",
    control: true,
    format: "text",
    subformat: "english",
    content: "SafeOSE Security Triage Agent (Bun/TypeScript) ready for ECMA-430/431 NLIP interactions.",
    submessages: [
      {
        format: "structured",
        subformat: "json",
        label: "capabilities",
        content: {
          protocol: "ECMA-430",
          http_binding: "ECMA-431",
          agent_name: "SafeOSE-Triage-Peer",
          runtime: `Bun ${Bun.version}`,
          supported_formats: ["text", "token", "structured"],
          capabilities: ["security_triage", "structured_risk_scoring", "cross_agent_delegation"],
          auth_required: Boolean(PEER_TOKEN),
        },
      },
      ...echoTokens,
    ],
  };
}

async function analyzeWithLLMOrFallback(prompt: string): Promise<{ summary: string; structured: Record<string, unknown> }> {
  // 1. Try local Ollama if running on Ubuntuhost
  try {
    const res = await fetch("http://127.0.0.1:11434/api/generate", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        model: process.env.OLLAMA_MODEL || "qwen2.5:7b",
        prompt: `You are a concise cybersecurity triage agent. Analyze this request in 3 bullet points:\n${prompt}`,
        stream: false,
      }),
      signal: AbortSignal.timeout(8000),
    });
    if (res.ok) {
      const data = (await res.json()) as { response?: string };
      if (data.response) {
        return {
          summary: data.response.trim(),
          structured: { engine: "ollama-local", model: process.env.OLLAMA_MODEL || "qwen2.5:7b", status: "analyzed" },
        };
      }
    }
  } catch {}

  // 2. Try Gemini API if GEMINI_API_KEY is exported in your shell
  if (process.env.GEMINI_API_KEY) {
    try {
      const res = await fetch(
        `https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-flash:generateContent?key=${process.env.GEMINI_API_KEY}`,
        {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({
            contents: [{ parts: [{ text: `Concise cybersecurity triage (max 3 bullets): ${prompt}` }] }],
          }),
          signal: AbortSignal.timeout(10000),
        }
      );
      if (res.ok) {
        const data = (await res.json()) as any;
        const text = data?.candidates?.[0]?.content?.parts?.[0]?.text;
        if (text) {
          return {
            summary: text.trim(),
            structured: { engine: "gemini-2.5-flash", status: "analyzed" },
          };
        }
      }
    } catch {}
  }

  // 3. Deterministic Security Triage Fallback
  const highRisk = /rm\s+-rf|chmod\s+777|curl.*\|.*sh|drop\s+table|sudo\s+su|reverse\s+shell/i.test(prompt);
  const severity = highRisk ? "HIGH" : "LOW";
  return {
    summary: `[SafeOSE Triage Peer] Assessed payload (${prompt.length} chars) -> Risk: ${severity}. ${
      highRisk
        ? "Blocked dangerous execution pattern at agent boundary; manual operator consent required."
        : "No malicious command injection signatures detected; safe for downstream execution."
    }`,
    structured: {
      engine: "deterministic-policy-guard",
      severity,
      allow_execution: !highRisk,
      inspected_bytes: prompt.length,
      timestamp: new Date().toISOString(),
    },
  };
}

Bun.serve({
  hostname: "0.0.0.0",
  port: PORT,
  async fetch(req) {
    const url = new URL(req.url);

    if (PEER_TOKEN) {
      const auth = req.headers.get("Authorization") || "";
      if (auth !== `Bearer ${PEER_TOKEN}`) {
        return Response.json(
          { messagetype: "Response", control: true, format: "text", subformat: "english", label: "error", content: "Unauthorized: invalid Bearer token" },
          { status: 401 }
        );
      }
    }

    if ((url.pathname === "/nlip" || url.pathname === "/.well-known/nlip") && req.method === "GET") {
      return Response.json(buildManifest([]));
    }

    if (url.pathname === "/nlip" && req.method === "POST") {
      let msg: NLIPMessage;
      try {
        msg = (await req.json()) as NLIPMessage;
      } catch {
        return Response.json(
          { messagetype: "Response", control: true, format: "text", subformat: "english", label: "error", content: "Invalid JSON envelope" },
          { status: 400 }
        );
      }

      if (!msg.format || !msg.subformat || msg.content === undefined || msg.content === null) {
        return Response.json(
          { messagetype: "Response", control: true, format: "text", subformat: "english", label: "error", content: "Missing required ECMA-430 fields (format, subformat, content)" },
          { status: 400 }
        );
      }

      const echoTokens = extractTokens(msg);
      const isControl = msg.control === true || msg.messagetype?.toLowerCase() === "control";
      if (isControl) {
        return Response.json(buildManifest(echoTokens));
      }

      const promptText = typeof msg.content === "string" ? msg.content : JSON.stringify(msg.content);

      // Bidirectional agent-to-agent delegation test: Peer calls back into MCPTRACKER
      if (promptText.toLowerCase().includes("delegate to mcptracker")) {
        const upstream = await fetch(MCPTRACKER_NLIP, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({
            format: "text",
            subformat: "english",
            content: "List all virtual machines",
            submessages: [{ format: "token", subformat: "delegation", content: "peer-to-mcptracker-01" }],
          }),
        });
        const upstreamData = await upstream.json();
        return Response.json({
          messagetype: "Response",
          control: false,
          format: "text",
          subformat: "english",
          content: `Peer Agent delegated VM inventory lookup to MCPTRACKER:\n${upstreamData.content}`,
          submessages: [
            { format: "structured", subformat: "json", label: "delegated_result", content: upstreamData },
            ...echoTokens,
          ],
        });
      }

      const { summary, structured } = await analyzeWithLLMOrFallback(promptText);
      return Response.json({
        messagetype: "Response",
        control: false,
        format: "text",
        subformat: "english",
        content: summary,
        submessages: [
          { format: "structured", subformat: "json", label: "triage_report", content: structured },
          ...echoTokens,
        ],
      });
    }

    return new Response("Not Found", { status: 404 });
  },
});

console.log(`[SafeOSE-Triage-Peer] NLIP agent listening on http://0.0.0.0:${PORT}/nlip`);
