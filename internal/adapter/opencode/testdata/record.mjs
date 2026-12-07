#!/usr/bin/env node
// Records an OpenCode ACP session to <case>.jsonl for the adapter probe
// (docs/adapter-opencode.md, ark:rein#168). Not part of the build.
//
//   node record.mjs <scenario.json> <out.jsonl>
//
// scenario: { "cwd": "<scratch git repo>", "config": {<opencode config>},
//   "steps": [ {"prompt": "..."}, {"prompt": "...", "cancelAfterMs": 4000},
//              {"mode": "plan"}, {"restart": true}, {"load": true},
//              {"permission": "allow"|"reject"}, {"waitMs": 60000} ] }
//
// The key comes from Keychain (service elk-probe, account OPENROUTER_API_KEY)
// and is replaced by <KEY> in every recorded line. The config home is a fresh
// directory beside the output, never ~/.config/opencode.
import { spawn, execFileSync } from "node:child_process";
import { mkdtempSync, writeFileSync, appendFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { createInterface } from "node:readline";

const [scenarioPath, out] = process.argv.slice(2);
if (!scenarioPath || !out) { console.error("usage: record.mjs <scenario.json> <out.jsonl>"); process.exit(2); }
const sc = JSON.parse(await import("node:fs").then((f) => f.readFileSync(scenarioPath, "utf8")));
const bin = process.env.OPENCODE_BIN || "/opt/homebrew/bin/opencode";

const keys = {};
for (const name of ["OPENROUTER_API_KEY", "ANTHROPIC_API_KEY", "OPENAI_API_KEY"]) {
  try { keys[name] = execFileSync("security", ["find-generic-password", "-s", "elk-probe", "-a", name, "-w"], { encoding: "utf8", stdio: ["ignore", "pipe", "ignore"] }).trim(); } catch {}
}
const redact = (s) => Object.values(keys).reduce((t, k) => (k ? t.split(k).join("<KEY>") : t), s);

const home = mkdtempSync(join(tmpdir(), "oc-probe-"));
const cfgPath = join(home, "opencode.json");
writeFileSync(cfgPath, JSON.stringify(sc.config ?? {}, null, 2));
const env = {
  PATH: process.env.PATH, HOME: process.env.HOME, TERM: "dumb", ...keys,
  XDG_CONFIG_HOME: join(home, "config"), XDG_DATA_HOME: join(home, "data"),
  XDG_STATE_HOME: join(home, "state"), XDG_CACHE_HOME: join(home, "cache"),
  OPENCODE_CONFIG: cfgPath, ...(sc.env ?? {}),
};
writeFileSync(out, "");
const rec = (dir, obj) => appendFileSync(out, redact(JSON.stringify({ t: Date.now(), dir, ...obj })) + "\n");
rec("meta", { version: execFileSync(bin, ["--version"], { encoding: "utf8", env }).trim(), config: sc.config, envNames: Object.keys(env).sort() });

let child, nextId = 1, pending = new Map(), sessionId, permission = "allow";
function start() {
  child = spawn(bin, ["acp", ...(sc.args ?? [])], { cwd: sc.cwd, env, stdio: ["pipe", "pipe", "pipe"] });
  createInterface({ input: child.stdout }).on("line", (line) => {
    let msg; try { msg = JSON.parse(line); } catch { return rec("agent-raw", { line }); }
    rec("agent", { msg });
    if (msg.id != null && pending.has(msg.id) && !msg.method) { pending.get(msg.id)(msg); pending.delete(msg.id); return; }
    if (msg.method === "session/request_permission") {
      const opts = msg.params?.options ?? [];
      const pick = opts.find((o) => (permission === "allow" ? /allow/ : /reject/).test(o.kind)) ?? opts[0];
      send({ jsonrpc: "2.0", id: msg.id, result: { outcome: pick ? { outcome: "selected", optionId: pick.optionId } : { outcome: "cancelled" } } });
    } else if (msg.id != null && msg.method) {
      send({ jsonrpc: "2.0", id: msg.id, error: { code: -32601, message: "not offered by the probe" } });
    }
  });
  createInterface({ input: child.stderr }).on("line", (line) => rec("stderr", { line }));
  child.on("exit", (code, sig) => rec("exit", { code, sig }));
}
function send(msg) { rec("client", { msg }); child.stdin.write(JSON.stringify(msg) + "\n"); }
const call = (method, params, timeoutMs = 600000) => new Promise((res) => {
  const id = nextId++; pending.set(id, res); send({ jsonrpc: "2.0", id, method, params });
  setTimeout(() => { if (pending.delete(id)) res({ timeout: true }); }, timeoutMs);
});
const init = () => call("initialize", { protocolVersion: 1, clientCapabilities: { fs: { readTextFile: false, writeTextFile: false }, terminal: false } });

start();
await init();
sessionId = (await call("session/new", { cwd: sc.cwd, mcpServers: [] })).result?.sessionId;
for (const step of sc.steps ?? []) {
  if (step.permission) permission = step.permission;
  // OpenCode 2 takes mode and model as ACP config options, not set_mode/set_model.
  if (step.mode) await call("session/set_config_option", { sessionId, configId: "mode", value: step.mode });
  if (step.model) await call("session/set_config_option", { sessionId, configId: "model", value: step.model });
  if (step.waitMs) await new Promise((r) => setTimeout(r, step.waitMs));
  if (step.restart) { child.kill("SIGTERM"); await new Promise((r) => setTimeout(r, 1500)); start(); await init(); }
  if (step.load) await call("session/load", { sessionId, cwd: sc.cwd, mcpServers: [] });
  if (step.prompt) {
    const p = call("session/prompt", { sessionId, prompt: [{ type: "text", text: step.prompt }] });
    if (step.cancelAfterMs) setTimeout(() => send({ jsonrpc: "2.0", method: "session/cancel", params: { sessionId } }), step.cancelAfterMs);
    await p;
  }
}
child.kill("SIGTERM");
setTimeout(() => process.exit(0), 1000);
