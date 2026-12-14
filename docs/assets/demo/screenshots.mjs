// Captures the README screenshots of the web console, in light and dark
// mode, from a console started by console.sh. Uses an installed Chrome or
// Chromium through the DevTools protocol; needs Node 22+ and nothing else.
//
//   node docs/assets/demo/screenshots.mjs [http://127.0.0.1:8088]
//
// CHROME may point to the browser binary.
import { spawn } from "node:child_process";
import { mkdtempSync, rmSync, writeFileSync, existsSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, dirname } from "node:path";
import { fileURLToPath } from "node:url";

const base = process.argv[2] ?? "http://127.0.0.1:8088";
const outDir = join(dirname(fileURLToPath(import.meta.url)), "..");
const user = "admin";
const password = "demo-admin-password-not-secret"; // see console.sh
const width = 1280;
const height = 800;

const candidates = [
  process.env.CHROME,
  "C:/Program Files/Google/Chrome/Application/chrome.exe",
  "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
  "/usr/bin/google-chrome",
  "/usr/bin/chromium",
].filter(Boolean);
const chrome = candidates.find((p) => existsSync(p));
if (!chrome) throw new Error("Chrome not found; set CHROME");

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const profile = mkdtempSync(join(tmpdir(), "bilge-pump-shots-"));
const port = 9300 + Math.floor(Math.random() * 500);
const proc = spawn(chrome, [
  "--headless=new", `--remote-debugging-port=${port}`, `--user-data-dir=${profile}`,
  "--no-first-run", "--no-default-browser-check", "--hide-scrollbars", "about:blank",
], { stdio: "ignore" });

let ws;
let nextId = 1;
const pending = new Map();
const waiters = [];

function send(method, params = {}) {
  const id = nextId++;
  ws.send(JSON.stringify({ id, method, params }));
  return new Promise((resolve, reject) => pending.set(id, { resolve, reject }));
}

function once(method) {
  return new Promise((resolve) => waiters.push({ method, resolve }));
}

async function connect() {
  for (let i = 0; i < 50; i++) {
    try {
      const targets = await (await fetch(`http://127.0.0.1:${port}/json/list`)).json();
      const page = targets.find((t) => t.type === "page");
      if (page) return page.webSocketDebuggerUrl;
    } catch {}
    await sleep(200);
  }
  throw new Error("Chrome did not start");
}

async function go(path) {
  const loaded = once("Page.loadEventFired");
  await send("Page.navigate", { url: base + path });
  await loaded;
  await sleep(400);
}

async function evaluate(expression) {
  const r = await send("Runtime.evaluate", { expression, awaitPromise: true, returnByValue: true });
  if (r.exceptionDetails) throw new Error(r.exceptionDetails.text);
  return r.result.value;
}

// submit posts a console form (it carries its CSRF token) and waits for
// the resulting page.
async function submit(selector) {
  const loaded = once("Page.loadEventFired");
  await evaluate(`document.querySelector(${JSON.stringify(selector)}).submit()`);
  await loaded;
}

async function waitIdle() {
  await sleep(1000);
  for (let i = 0; i < 180; i++) {
    const busy = await evaluate(`fetch('/api/v1/jobs').then(r => r.json())
      .then(j => j.items.some(x => x.status === 'queued' || x.status === 'running'))`);
    if (!busy) return;
    await sleep(1000);
  }
  throw new Error("jobs did not finish");
}

async function shoot(name, path, dark) {
  await send("Emulation.setEmulatedMedia", { features: [{ name: "prefers-color-scheme", value: dark ? "dark" : "light" }] });
  await go(path);
  const { data } = await send("Page.captureScreenshot", { format: "png" });
  const file = join(outDir, `${name}-${dark ? "dark" : "light"}.png`);
  writeFileSync(file, Buffer.from(data, "base64"));
  console.log("wrote", file);
}

try {
  ws = new WebSocket(await connect());
  await new Promise((r) => ws.addEventListener("open", r, { once: true }));
  ws.addEventListener("message", (ev) => {
    const msg = JSON.parse(ev.data);
    if (msg.id && pending.has(msg.id)) {
      const p = pending.get(msg.id);
      pending.delete(msg.id);
      msg.error ? p.reject(new Error(msg.error.message)) : p.resolve(msg.result);
    } else if (msg.method) {
      for (let i = waiters.length - 1; i >= 0; i--) {
        if (waiters[i].method === msg.method) waiters.splice(i, 1)[0].resolve(msg.params);
      }
    }
  });
  await send("Page.enable");
  await send("Emulation.setDeviceMetricsOverride", { width, height, deviceScaleFactor: 2, mobile: false });

  await go("/login");
  await evaluate(`document.querySelector('#username').value=${JSON.stringify(user)};
    document.querySelector('#password').value=${JSON.stringify(password)}`);
  await submit('form[action="/login"]');

  // Two nightly runs, a drill and a verification, so every panel has data.
  for (let i = 0; i < 2; i++) {
    await go("/backup?policy=nightly");
    await submit('form[action="/backup"]');
    await waitIdle();
  }
  await go("/verify");
  await submit('form[action="/drill"]');
  await waitIdle();
  await go("/verify");
  await submit('form[action="/verify"]');
  await waitIdle();

  const runs = await evaluate(`fetch('/api/v1/jobs?type=drill').then(r => r.json())`);
  const drill = runs.items[0];
  for (const dark of [false, true]) {
    await shoot("console-dashboard", "/", dark);
    if (drill?.id) await shoot("console-drill", `/runs/${drill.id}`, dark);
  }
} finally {
  ws?.close();
  proc.kill();
  await sleep(500);
  rmSync(profile, { recursive: true, force: true });
}
