// Reproducible Evaluation & Security Benchmark for MCPTRACKER v4.2
// Covers ECMA-430..434 / ISO/IEC 26637, 26638 (HTTP), 26639 (WebSocket), 26641 (Security Profiles)
// Run: bun run eval-nlip.ts

const GO_BASE = process.env.MCPTRACKER_URL || "http://127.0.0.1:3000";
const WS_URL = GO_BASE.replace(/^http/, "ws") + "/nlip/ws";
const BUN_PEER = process.env.NLIP_PEER_URL || "http://127.0.0.1:8001/nlip";
const TOKEN = process.env.MCPTRACKER_TOKEN || "";

const authHeaders: Record<string, string> = { "Content-Type": "application/json" };
if (TOKEN) authHeaders["Authorization"] = `Bearer ${TOKEN}`;

async function timeCall(fn: () => Promise<Response>) {
  const t0 = performance.now();
  const res = await fn();
  const ms = performance.now() - t0;
  return { res, ms };
}

async function testWebSocketBinding(): Promise<{ avgMs: string; echoed: number; tamperedBlocked: boolean }> {
  return new Promise((resolve, reject) => {
    const ws = new WebSocket(WS_URL, { headers: authHeaders });
    const latencies: number[] = [];
    let echoed = 0;
    let step = 0;
    let t0 = 0;
    let tamperedBlocked = false;

    ws.onopen = () => {
      t0 = performance.now();
      ws.send(JSON.stringify({
        messagetype: "Control",
        format: "control",
        subformat: "json",
        content: "ECMA-432 capability probe",
        control: true,
        submessages: [{ format: "token", subformat: "session", content: "ws-eval-tok-1" }],
      }));
    };

    ws.onmessage = (ev) => {
      const msg = JSON.parse(String(ev.data));
      if (step === 0) {
        latencies.push(performance.now() - t0);
        if (msg.submessages?.[0]?.content === "ws-eval-tok-1" && msg.signature) echoed++;
        step = 1;
        // Send a message with a forged ECMA-434 HMAC signature to verify cryptographic rejection
        ws.send(JSON.stringify({
          messagetype: "Request",
          format: "text",
          subformat: "english",
          content: "Forged signature probe",
          signature: "deadbeef00000000000000000000000000000000000000000000000000000000",
          submessages: [{ format: "token", subformat: "session", content: "ws-eval-tok-2" }],
        }));
      } else if (step === 1) {
        if (msg.error === "ecma434_signature_invalid") tamperedBlocked = true;
        ws.close();
        const avg = (latencies.reduce((a, b) => a + b, 0) / Math.max(1, latencies.length)).toFixed(2);
        resolve({ avgMs: avg, echoed, tamperedBlocked });
      }
    };

    ws.onerror = (err) => reject(err);
  });
}

async function main() {
  console.log("=== MCPTRACKER v4.2 Multi-Binding & Security Profile Evaluation ===");

  // 1. ECMA-431 / ISO 26638 HTTP Discovery Handshake Latency (20 iterations)
  const discLatencies: number[] = [];
  for (let i = 0; i < 20; i++) {
    const { res, ms } = await timeCall(() =>
      fetch(`${GO_BASE}/api/nlip/discover`, {
        method: "POST",
        headers: authHeaders,
        body: JSON.stringify({ target_url: BUN_PEER }),
      })
    );
    if (res.ok) discLatencies.push(ms);
  }

  // 2. Multi-Turn Session + Geo Submessages + Token Echo (10 turns)
  const sessionId = `eval-sess-${Date.now()}`;
  const turnLatencies: number[] = [];
  let echoedCount = 0;
  for (let t = 1; t <= 10; t++) {
    const { res, ms } = await timeCall(() =>
      fetch(`${GO_BASE}/api/nlip/send`, {
        method: "POST",
        headers: authHeaders,
        body: JSON.stringify({
          target_url: BUN_PEER,
          session_id: sessionId,
          format: "text",
          subformat: "english",
          content: `Audit command turn ${t}: ls -la /var/log`,
          location: "43.6532,-79.3832",
        }),
      })
    );
    const data = await res.json();
    if (res.ok) {
      turnLatencies.push(ms);
      if (data.token_echoed) echoedCount++;
    }
  }

  // 3. Schema Validation Rejection (Malformed ECMA-430 envelope -> HTTP 400)
  const badRes = await fetch(`${GO_BASE}/nlip`, {
    method: "POST",
    headers: authHeaders,
    body: JSON.stringify({ format: "invalid_fmt", content: "test" }),
  });

  // 4. ECMA-432 / ISO 26639 WebSocket Binding + ECMA-434 Forged Signature Rejection
  const wsResult = await testWebSocketBinding();

  // 5. ECMA-434 / ISO 26641 Tamper-Evident SHA-256 Audit Chain Verification
  const verifyRes = await fetch(`${GO_BASE}/api/nlip/audit/verify`, { headers: authHeaders });
  const verifyData = await verifyRes.json();

  const avg = (arr: number[]) => (arr.reduce((a, b) => a + b, 0) / Math.max(1, arr.length)).toFixed(2);
  console.log(`ECMA-431 HTTP Discovery (n=${discLatencies.length}): avg ${avg(discLatencies)} ms`);
  console.log(`Multi-Turn HTTP + Geo (n=${turnLatencies.length}): avg ${avg(turnLatencies)} ms | Token Echoed: ${echoedCount}/10`);
  console.log(`Malformed ECMA-430 Envelope Status: HTTP ${badRes.status} (expected 400)`);
  console.log(`ECMA-432 WebSocket Handshake: ${wsResult.avgMs} ms | Token Echoed: ${wsResult.echoed}/1 | Forged Sig Blocked: ${wsResult.tamperedBlocked}`);
  console.log(`ECMA-434 SHA-256 Audit Chain Valid: ${verifyData.valid} (${verifyData.verified_entries} entries, head=${String(verifyData.head_hash).slice(0, 16)}...)`);
}

main().catch(console.error);
