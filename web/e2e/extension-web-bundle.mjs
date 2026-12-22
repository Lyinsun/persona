// node web/e2e/extension-web-bundle.mjs <loopback Web origin> <screenshot directory> [chromium|webkit]
import assert from "node:assert/strict";
import { mkdir, readFile } from "node:fs/promises";
import { join } from "node:path";
import { chromium, webkit } from "playwright-core";

const [base, directory, engine = "chromium"] = process.argv.slice(2);
const { origin, hostname } = new URL(base);
assert.ok(["127.0.0.1", "localhost", "[::1]"].includes(hostname), "use a local Web server");
assert.ok(engine === "chromium" || engine === "webkit");
await mkdir(directory, { recursive: true });

const extension = "example-workbench";
const page = "custom";
const digest = "a".repeat(64);
const backend = "b".repeat(64);
const activation = "workbench-activation";
const appPath = `/extension/${extension}`;
const apiPath = `/api/v1/extensions/${extension}`;
const ownerPath = `${apiPath}/-/web-bundles/${page}`;
const runtimePath = `${apiPath}/web-bundles/${page}`;
const html = `<link rel="stylesheet" href="assets/styles.css"><main>
  <h1>Example workbench</h1>
  <button id="solve">Calculate</button> <button id="reset">Reset record</button> <button id="other">Other action</button>
  <p id="result">Ready</p><p id="isolated"></p>
  <p id="rows"></p><img src="./assets/icon.png" width="32" alt="">
  </main><script type="module" src="./assets/workbench.js"></script>`;
const script = `
  import { title } from "./title.mjs";
  document.querySelector("h1").textContent = title;
  const result = document.getElementById("result");
  fetch("https://example.com").catch(() => document.getElementById("isolated").textContent = "Offline content");
  const refresh = async () => {
    const data = await persona.data.query("read", { range: [0, 2] });
    document.getElementById("rows").textContent = data.version + ": " + data.content.length;
  };
  persona.events.subscribe("ui.invalidate", event => {
    if (JSON.stringify(event) !== '{"topic":"ui.invalidate"}') throw new Error("Unexpected event data");
    refresh();
  });
  persona.theme.subscribe(theme => document.body.dataset.accent = theme.vars["--p-accent"]);
  refresh();
  persona.data.query("unlisted").catch(() => {});
  persona.actions.invoke("solve", {input: "startup"}).catch(() => {});
  for (const [id, action] of [["solve", "solve"], ["reset", "reset"], ["other", "unlisted"]]) {
    const button = document.getElementById(id);
    button.onclick = () => {
      const call = id === "solve" ? persona.invokeAction(action, {input: "fixture"}) : persona.actions.invoke(action, { rows: [1, 2] });
      call.catch(() => false).then(value => { result.textContent = value ? value.data?.title ?? value.state : "Action declined"; });
      setTimeout(() => persona.invokeAction("solve", {input: "timer"}), 50);
    };
  }`;
const styles = `@import "./type.css";main { padding: 1rem; font-family: Local; } button { font-weight: 700; padding: 0.5rem; }`;
const resources = { scripts: { "assets/workbench.js": script, "assets/title.mjs": `import labels from "./labels.json"; export const title = labels.title;` },
  styles: { "assets/styles.css": styles, "assets/type.css": "@font-face{font-family: Local;src:url(./local.woff2)}" } };
const assets = {
  "assets/labels.json": `data:application/json;base64,${Buffer.from('{"title":"Monthly activity"}').toString("base64")}`,
  "assets/icon.png": `data:image/png;base64,${await readFile(new URL("../public/app-icon-64.png", import.meta.url), "base64")}`,
  "assets/local.woff2": `data:font/woff2;base64,${await readFile(new URL("../src/ui/font-assets/inter-latin-wght-normal.woff2", import.meta.url), "base64")}`,
};
const empty = { machines: [], sessions: [], agents: [], groups: [], items: [], interactions: [], todos: [], workflows: [],
  extensions: [], conversations: [], providers: [], channels: [], personas: [], count: 0, total: 0 };

async function verify(browser, width, theme, textSize, provenance) {
  const context = await browser.newContext({ viewport: { width, height: 900 }, colorScheme: theme,
    locale: "en-US", reducedMotion: "reduce", serviceWorkers: "block" });
  await context.addInitScript(({ theme, textSize }) => {
    if (window.top !== window) return;
    localStorage.setItem("persona.token", "fixture-token");
    localStorage.setItem("persona.language", "en");
    localStorage.setItem("persona.theme", theme);
    localStorage.setItem("persona.text-size", textSize);
  }, { theme, textSize });

  let revision = "initial";
  let phase = provenance === "official_signed" ? "enabled" : "reviewed_pending_owner";
  let grant = "active-grant";
  const decisions = [];
  let statusReads = 0;
  const startedAt = "2026-01-01T12:00:00Z";
  const attempts = [];
  const queries = [];
  const blocked = [];
  const errors = [];
  const outside = [];
  const bundleReads = [];
  let push;
  const status = () => ({
    identity: { extension_id: extension, page_id: page }, extension_name: "Example extension", page_title: "Workbench",
    activation_id: activation, digest, page_revision: revision, entry: "index.html",
    tier: "privileged", backend_artifact_digest: backend, state: phase, provenance,
    publisher: provenance !== "unsigned" ? "fixture-key" : "unsigned",
    files: Object.entries({ "index.html": html, ...resources.scripts, ...resources.styles, ...assets }).map(([path, value]) => ({ path, sha256: digest, bytes: value.length })),
    static_scan_summary: { findings: [] }, allowed_queries: ["read"],
    action_contract: { allowed_actions: ["solve", "reset"], confirm_actions: ["reset"], destructive_actions: ["reset"] },
    revoked: phase !== "enabled" && revision === "after-revocation",
    ...(phase === "enabled" ? { grant: { id: grant, digest, page_revision: revision, granted_at: startedAt } } : {}),
  });
  await context.route("**/*", async (route) => {
    const request = route.request();
    const url = new URL(request.url());
    if (url.origin !== origin) { outside.push(url.href); return route.abort(); }
    if (!url.pathname.startsWith("/api/v1/")) return route.continue();
    const send = (json, status = 200) => route.fulfill({ status, json });
    const path = url.pathname.replace("/api/v1/plugins", "/api/v1/extensions");
    if (path === "/api/v1/managers") return send({ default: "assistant", managers: [{ id: "assistant", name: "Persona", online: true, builtin: true }] });
    if (path === "/api/v1/extensions/-/ui") {
      assert.equal(request.headers()["x-persona-ui-capabilities"], "web_bundle");
      return send({ ui: [
      { id: page, extension, placement: "nav_page", title: "Workbench", fallback_ui: "standard", web_bundle: { tier: "privileged", entry: "index.html" } },
      { id: "standard", extension, placement: "extension_page", title: "Standard page" },
      ] });
    }
    if (path === `${apiPath}/-/ui/standard`) return send({ view: { title: "Standard page", sections: [{ items: [{ type: "text", text: "Standard declarative view" }] }] } });
    if (path === `${apiPath}/-/ui/${page}`) return send({ view: { sections: [] } });
    if (path === ownerPath) { statusReads++; return send(status()); }
    if (path === `${ownerPath}/authorize` || path === `${ownerPath}/revoke`) {
      assert.deepEqual(request.postDataJSON(), { digest, page_revision: revision });
      decisions.push(path);
      phase = path.endsWith("/authorize") ? "enabled" : "reviewed_pending_owner";
      if (phase === "enabled") grant = `grant-${decisions.length}`;
      else revision = "after-revocation";
      return send(status());
    }
    if (path.startsWith(`${ownerPath}/`) || path.endsWith("/models")) errors.push(path);
    if (path === `${runtimePath}/payload`) {
      bundleReads.push(phase);
      assert.equal(phase, "enabled");
      assert.equal(url.searchParams.get("digest"), digest);
      return send({ digest, revision, entry: "index.html", html, assets, resources });
    }
    if (path.startsWith(`${runtimePath}/queries/`)) {
      assert.equal(path, `${runtimePath}/queries/read`);
      assert.equal(request.method(), "POST");
      assert.deepEqual(request.postDataJSON(), { digest, page_revision: revision, activation_id: activation,
        grant_id: grant, backend_artifact_digest: backend, params: { range: [0, 2] } });
      queries.push(path);
      return send({ data: { version: queries.length, content: "x".repeat(32768) } });
    }
    if (path.startsWith(`${runtimePath}/actions/`)) {
      const action = path.split("/").at(-1);
      const body = request.postDataJSON();
      attempts.push({ action, body });
      return send(action === "solve" ? { state: "Calculation complete" } : { data: { title: "Record reset" } });
    }
    return send(empty);
  });
  await context.routeWebSocket("**/api/v1/ws**", (socket) => socket.onMessage((raw) => {
    const message = JSON.parse(String(raw));
    if (message.type === "client_hello") {
      push = (event) => socket.send(JSON.stringify(event));
      push({ type: "hello", server_version: "fixture", features: ["extensions", "extension_ui_slots", "managers"] });
      push({ type: "machines", machines: [] });
      push({ type: "sessions", sessions: [] });
    } else if (message.type === "app_ping") socket.send(JSON.stringify({ type: "pong" }));
  }));

  const view = await context.newPage();
  view.setDefaultTimeout(20_000);
  view.on("pageerror", (error) => errors.push(error.message));
  view.on("console", (message) => {
    if (message.text().includes("https://example.com") && /Content Security Policy|connect-src/i.test(message.text())) {
      blocked.push(message.text());
      return;
    }
    // The app shell's keyboard viewport hint is Chromium-only.
    if (engine === "webkit" && message.text() === 'Viewport argument key "interactive-widget" not recognized and ignored.') return;
    if (message.type() === "error") errors.push(message.text());
  });
  const outer = view.locator("[data-extension-web-sandbox] iframe");
  const frame = outer.contentFrame().frameLocator("iframe");
  const risk = view.locator("[data-extension-web-risk-card]");
  const dialog = view.getByRole("dialog");
  const name = `${engine}-${width}-${theme}-${textSize}-${provenance}`;
  const shot = async (step) => {
    assert.equal(await view.evaluate(() => document.documentElement.scrollWidth > innerWidth + 1), false, step);
    await view.screenshot({ path: join(directory, `${name}-${step}.png`), animations: "disabled" });
  };
  try {
    await view.goto(`${origin}${appPath}/${page}`);
    if (phase !== "enabled") {
      await risk.waitFor();
      assert.equal(bundleReads.length, 0);
      await shot("risk");
      await risk.getByText(provenance === "unsigned" ? "Unsigned / Local" : "Third-party signature · fixture-key").waitFor();
      await risk.getByText("Can modify or delete data").waitFor();
      assert.equal(await risk.getByText("Sensitive actions").count(), 0); // needs per-action verification (upstream #31661)
      await view.getByTestId("ext-web-authorize-btn").click();
    }
    await frame.getByText("Offline content", { exact: true }).waitFor();
    assert.ok(blocked.length > 0);
    assert.equal(await outer.getAttribute("sandbox"), "allow-scripts");
    assert.match(await outer.getAttribute("name"), /^persona-html-sandbox:/);
    await frame.getByText("Monthly activity").waitFor();
    await frame.getByText("1: 32768").waitFor();
    assert.equal(await frame.locator("img").evaluate(async image => { await image.decode(); return image.naturalWidth; }), 64);
    assert.equal(await frame.locator("main").evaluate(async () => (await document.fonts.load("16px Local")).length), 1);
    assert.equal(await frame.locator("main").evaluate(() => Object.isFrozen(persona) && !persona.reply && !persona.open && !persona.host &&
      Object.keys(persona.theme.vars).length === 25 && window.origin === "null"), true);
    const invalidate = { type: "extension_ui", extension, id: page, invalidate: true, manager: "assistant", private: "must not cross" };
    push({ ...invalidate, extension: "other" });
    push({ ...invalidate, manager: "other" });
    push({ ...invalidate, id: "other" });
    push(invalidate);
    await frame.getByText("2: 32768").waitFor();
    await frame.locator("main").evaluate(element => element.dataset.marker = "preserved");
    await view.evaluate(() => document.documentElement.style.setProperty("--accent", "rgb(17 29 41)"));
    await frame.locator('body[data-accent="rgb(17 29 41)"] main[data-marker=preserved]').waitFor();
    assert.equal(await frame.locator("main").evaluate(() => getComputedStyle(document.documentElement).getPropertyValue("--p-accent").trim()), "rgb(17 29 41)");
    assert.equal(queries.length, 2);
    assert.equal(bundleReads.length, 1);
    assert.equal(await view.locator("vite-error-overlay").count(), 0);
    assert.deepEqual(decisions, provenance === "official_signed" ? [] : [`${ownerPath}/authorize`]);
    const initialReads = statusReads;
    const solve = frame.getByRole("button", { name: "Calculate" });
    assert.equal(await solve.evaluate((el) => getComputedStyle(el).fontWeight), "700");
    assert.ok(await view.locator("[data-extension-web-chrome]").evaluate(bar =>
      bar.querySelector("[data-chrome-publisher-verified]").getBoundingClientRect().right <= bar.lastElementChild.getBoundingClientRect().left));
    await shot("sandbox");
    await solve.evaluate((el) => el.click());
    await frame.getByText("Action declined", { exact: true }).waitFor();
    assert.equal(attempts.length, 0, "startup and simulated clicks cannot dispatch");
    await solve.press("Enter");
    await frame.getByText("Calculation complete", { exact: true }).waitFor();
    assert.deepEqual(attempts, [{ action: "solve", body: { digest, page_revision: revision, activation_id: activation,
      grant_id: grant, backend_artifact_digest: backend, payload: { input: "fixture" }, confirmed: false, user_gesture: true } }]);
    await frame.getByRole("button", { name: "Other action" }).click();
    await frame.getByText("Action declined", { exact: true }).waitFor();
    assert.equal(attempts.length, 1, "unlisted actions cannot dispatch");

    const reset = frame.getByRole("button", { name: "Reset record" });
    await reset.click();
    await dialog.getByText("This action can change or remove data.").waitFor();
    await shot("confirm");
    assert.equal(attempts.length, 1);
    await dialog.getByRole("button", { name: "Cancel" }).click();
    await dialog.waitFor({ state: "hidden" });
    assert.equal(attempts.length, 1);
    await reset.click();
    await view.getByTestId("ext-web-confirm-action").click();
    await frame.getByText("Record reset", { exact: true }).waitFor();
    assert.equal(attempts.length, 2);
    assert.equal(attempts[1].action, "reset");
    assert.equal(attempts[1].body.confirmed, true);
    assert.deepEqual(attempts[1].body.params, { rows: [1, 2] });

    await reset.click();
    await dialog.waitFor();
    assert.equal(statusReads, initialReads, "no background status polls");
    phase = "reviewed_pending_owner";
    revision = "after-revocation";
    push({ type: "extensions.web_bundle_grant_revoked", manager: "assistant", grant_id: grant });
    await risk.waitFor();
    assert.equal(await view.getByTestId("ext-web-authorize-btn").isEnabled(), true);
    await dialog.waitFor({ state: "hidden" });
    assert.equal(await view.locator("[data-extension-web-sandbox] iframe").count(), 0);
    assert.equal(attempts.length, 2, "revocation cancels the pending confirmation");
    await risk.getByText("Disabled", { exact: true }).waitFor();
    await shot("disabled");
    await risk.getByRole("button", { name: "Enable again" }).click();
    await frame.getByText("Offline content", { exact: true }).waitFor();
    if (engine === "chromium" && provenance === "official_signed") {
      await frame.locator("main").evaluate(() => { location.href = "https://example.com/escape"; });
      await view.locator('[data-sandbox-reason="crash"]').waitFor();
      assert.ok(blocked.some(message => message.includes("frame-src")));
    }
    await view.getByTestId("ext-web-revoke-btn").click();
    await risk.getByRole("button", { name: "Enable again" }).waitFor();
    assert.deepEqual(decisions.slice(-2), [`${ownerPath}/authorize`, `${ownerPath}/revoke`]);
    await view.getByTestId("ext-web-fallback-btn").click();
    await view.getByText("Standard declarative view").waitFor();
    assert.equal(new URL(view.url()).pathname, `${appPath}/standard`);
    assert.deepEqual(errors, []);
    assert.deepEqual(outside, []);
    console.log(`PASS ${name} sealed modules/JSON/font/image, 32 KiB query, invalidation, live theme, gesture, consent, revocation, fallback, CSP and zero external requests`);
  } catch (error) {
    console.error({ errors, outside, queries, frames: view.frames().map(frame => frame.url()), body: (await view.locator("body").innerText()).slice(-600) });
    throw error;
  } finally {
    await context.close();
  }
}

const browser = await (engine === "webkit" ? webkit : chromium).launch({ ...(process.env.PERSONA_E2E_BROWSER ? { executablePath: process.env.PERSONA_E2E_BROWSER } : {}) });
try {
  for (const width of [1440, 390]) {
    for (const theme of ["light", "dark"]) {
      for (const textSize of ["standard", "large"]) await verify(browser, width, theme, textSize, "third_party_signed");
    }
  }
  await verify(browser, 1440, "light", "standard", "official_signed");
  await verify(browser, 390, "dark", "large", "unsigned");
} finally {
  await browser.close();
}
