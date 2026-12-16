import assert from "node:assert/strict";
import { spawn, spawnSync } from "node:child_process";
import { existsSync } from "node:fs";
import { mkdir, mkdtemp, rm, unlink, writeFile } from "node:fs/promises";
import net from "node:net";
import os from "node:os";
import path from "node:path";

const root = path.resolve(import.meta.dirname, "..");
const serverDir = path.join(root, "src", "server");
const fixtureURL = "https://www.youtube.com/watch?v=E2EVIDEO001";

function findChrome() {
  const explicit = process.env.CHROME_BIN;
  if (explicit && existsSync(explicit)) return explicit;
  for (const command of ["google-chrome", "google-chrome-stable", "chromium", "chromium-browser"]) {
    const result = spawnSync(process.platform === "win32" ? "where" : "which", [command], { encoding: "utf8" });
    if (result.status === 0) {
      const candidate = result.stdout.split(/\r?\n/).find(Boolean)?.trim();
      if (candidate && existsSync(candidate)) return candidate;
    }
  }
  throw new Error("Browser E2E requires Google Chrome or Chromium on PATH (or CHROME_BIN).");
}

async function freePort() {
  const server = net.createServer();
  await new Promise((resolve, reject) => {
    server.once("error", reject);
    server.listen(0, "127.0.0.1", resolve);
  });
  const address = server.address();
  const port = typeof address === "object" && address ? address.port : 0;
  await new Promise(resolve => server.close(resolve));
  return port;
}

function captureProcess(child, label) {
  let output = "";
  const append = chunk => {
    output += chunk.toString();
    if (output.length > 12000) output = output.slice(-12000);
  };
  child.stdout?.on("data", append);
  child.stderr?.on("data", append);
  child.on("error", error => append(`${label} process error: ${error.stack || error}\n`));
  return () => output;
}

async function waitForHTTP(url, timeoutMs = 30000) {
  const deadline = Date.now() + timeoutMs;
  let lastError;
  while (Date.now() < deadline) {
    try {
      const response = await fetch(url, { signal: AbortSignal.timeout(2000) });
      if (response.ok) return response;
      lastError = new Error(`${response.status} ${response.statusText}`);
    } catch (error) {
      lastError = error;
    }
    await new Promise(resolve => setTimeout(resolve, 150));
  }
  throw new Error(`Timed out waiting for ${url}: ${lastError?.message || "unknown error"}`);
}

async function stopProcess(child) {
  if (!child || child.exitCode !== null) return;
  child.kill("SIGTERM");
  const exited = await Promise.race([
    new Promise(resolve => child.once("exit", () => resolve(true))),
    new Promise(resolve => setTimeout(() => resolve(false), 5000)),
  ]);
  if (!exited && child.exitCode === null) {
    child.kill("SIGKILL");
    await new Promise(resolve => child.once("exit", resolve));
  }
}

class CDP {
  constructor(url) {
    this.url = url;
    this.nextId = 1;
    this.pending = new Map();
    this.waiters = new Map();
    this.events = [];
  }

  async connect() {
    this.ws = new WebSocket(this.url);
    await new Promise((resolve, reject) => {
      const timer = setTimeout(() => reject(new Error("Timed out opening Chrome DevTools WebSocket")), 10000);
      this.ws.addEventListener("open", () => {
        clearTimeout(timer);
        resolve();
      }, { once: true });
      this.ws.addEventListener("error", event => {
        clearTimeout(timer);
        reject(new Error(`Chrome DevTools WebSocket failed: ${event.message || "unknown error"}`));
      }, { once: true });
    });
    this.ws.addEventListener("message", event => {
      const message = JSON.parse(event.data);
      if (message.id) {
        const pending = this.pending.get(message.id);
        if (!pending) return;
        this.pending.delete(message.id);
        clearTimeout(pending.timer);
        if (message.error) pending.reject(new Error(message.error.message));
        else pending.resolve(message.result);
        return;
      }
      if (["Runtime.exceptionThrown", "Runtime.consoleAPICalled", "Log.entryAdded", "Network.loadingFailed", "Network.requestWillBeSent", "Network.responseReceived"].includes(message.method)) {
        this.events.push({ method: message.method, params: message.params });
        if (this.events.length > 100) this.events.shift();
      }
      const listeners = this.waiters.get(message.method);
      if (!listeners?.length) return;
      for (const waiter of [...listeners]) {
        if (!waiter.predicate || waiter.predicate(message.params)) {
          clearTimeout(waiter.timer);
          listeners.splice(listeners.indexOf(waiter), 1);
          waiter.resolve(message.params);
        }
      }
    });
  }

  send(method, params = {}, timeoutMs = 15000) {
    const id = this.nextId++;
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => {
        this.pending.delete(id);
        reject(new Error(`CDP ${method} timed out`));
      }, timeoutMs);
      this.pending.set(id, { resolve, reject, timer });
      this.ws.send(JSON.stringify({ id, method, params }));
    });
  }

  waitEvent(method, predicate = null, timeoutMs = 15000) {
    const result = new Promise((resolve, reject) => {
      const waiter = {
        predicate,
        resolve,
        reject,
        timer: setTimeout(() => {
          const listeners = this.waiters.get(method) ?? [];
          const index = listeners.indexOf(waiter);
          if (index >= 0) listeners.splice(index, 1);
          reject(new Error(`CDP event ${method} timed out`));
        }, timeoutMs),
      };
      const listeners = this.waiters.get(method) ?? [];
      listeners.push(waiter);
      this.waiters.set(method, listeners);
    });
    // Callers register before clicking and await after the interaction. Keep an
    // early timeout from becoming an unhandled rejection before diagnostics run;
    // awaiting the original promise still propagates the failure.
    void result.catch(() => {});
    return result;
  }

  async evaluate(expression, timeoutMs = 15000) {
    const result = await this.send("Runtime.evaluate", {
      expression,
      awaitPromise: true,
      returnByValue: true,
    }, timeoutMs);
    if (result.exceptionDetails) {
      throw new Error(result.exceptionDetails.exception?.description || result.exceptionDetails.text || "Browser evaluation failed");
    }
    return result.result?.value;
  }

  close() {
    for (const listeners of this.waiters.values()) {
      for (const waiter of listeners) {
        clearTimeout(waiter.timer);
        waiter.reject(new Error("Chrome DevTools connection closed"));
      }
    }
    this.waiters.clear();
    this.ws?.close();
  }
}

async function waitFor(cdp, expression, label, timeoutMs = 20000) {
  const deadline = Date.now() + timeoutMs;
  let lastValue;
  while (Date.now() < deadline) {
    try {
      lastValue = await cdp.evaluate(expression);
      if (lastValue) return lastValue;
    } catch {
      // The page may be navigating/reloading. Keep polling until the deadline.
    }
    await new Promise(resolve => setTimeout(resolve, 100));
  }
  throw new Error(`Timed out waiting for ${label}; last value: ${JSON.stringify(lastValue)}`);
}

function bodyIncludes(text) {
  return `document.body?.innerText.includes(${JSON.stringify(text)}) === true`;
}

async function clickButton(cdp, label) {
  const result = await cdp.evaluate(`(() => {
    const label = ${JSON.stringify(label)};
    const button = [...document.querySelectorAll("button")].find(item => item.textContent.trim() === label)
      ?? [...document.querySelectorAll("button")].find(item => item.textContent.trim().startsWith(label));
    if (!button) return false;
    button.click();
    return true;
  })()`);
  assert.equal(result, true, `button not found: ${label}`);
}

async function clickSelector(cdp, selector) {
  const result = await cdp.evaluate(`(() => {
    const element = document.querySelector(${JSON.stringify(selector)});
    if (!element || element.disabled) return false;
    element.click();
    return true;
  })()`);
  assert.equal(result, true, `enabled element not found: ${selector}`);
}

async function rightClickSelector(cdp, selector) {
  const point = await cdp.evaluate(`(async () => {
    const element = document.querySelector(${JSON.stringify(selector)});
    if (!element) return null;
    element.scrollIntoView({ block: "center", behavior: "instant" });
    // Context menus close on scroll. Deliver the scroll/layout events before
    // opening the menu so a pending event cannot dismiss it before the click.
    await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
    const bounds = element.getBoundingClientRect();
    return { x: bounds.left + bounds.width / 2, y: bounds.top + bounds.height / 2 };
  })()`);
  assert.ok(point, `context-menu surface not found: ${selector}`);
  await cdp.send("Input.dispatchMouseEvent", { type: "mousePressed", ...point, button: "right", buttons: 2, clickCount: 1 });
  await cdp.send("Input.dispatchMouseEvent", { type: "mouseReleased", ...point, button: "right", buttons: 0, clickCount: 1 });
  await waitFor(cdp, `Boolean(document.querySelector('[role="menu"]'))`, "context menu");
  assert.equal(await cdp.evaluate(`(() => {
    const bounds = document.querySelector('[role="menu"]').getBoundingClientRect();
    return bounds.left >= 0 && bounds.top >= 0 && bounds.right <= innerWidth && bounds.bottom <= innerHeight;
  })()`), true, "context menu extends outside the viewport");
}

async function waitForEnabledSelector(cdp, selector, label, timeoutMs = 15000) {
  return waitFor(
    cdp,
    `(() => { const element = document.querySelector(${JSON.stringify(selector)}); return Boolean(element && !element.disabled); })()`,
    label,
    timeoutMs,
  );
}

async function setValue(cdp, selector, value) {
  const result = await cdp.evaluate(`(() => {
    const element = document.querySelector(${JSON.stringify(selector)});
    if (!element) return false;
    const value = ${JSON.stringify(value)};
    let proto = HTMLInputElement.prototype;
    if (element instanceof HTMLTextAreaElement) proto = HTMLTextAreaElement.prototype;
    else if (element instanceof HTMLSelectElement) proto = HTMLSelectElement.prototype;
    const descriptor = Object.getOwnPropertyDescriptor(proto, "value");
    descriptor.set.call(element, value);
    element.dispatchEvent(new Event("input", { bubbles: true }));
    element.dispatchEvent(new Event("change", { bubbles: true }));
    return element.value;
  })()`);
  assert.equal(String(result), String(value), `could not set ${selector}`);
}

async function readValue(cdp, selector) {
  return cdp.evaluate(`document.querySelector(${JSON.stringify(selector)})?.value ?? null`);
}

async function captureScreenshot(cdp, name, width = 1440, height = 1000) {
  await cdp.send("Emulation.setDeviceMetricsOverride", { width, height, deviceScaleFactor: 1, mobile: width < 640 });
  await cdp.send("Emulation.setTouchEmulationEnabled", { enabled: width < 640 });
  await cdp.evaluate("new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)))");
  assert.equal(await cdp.evaluate("document.documentElement.scrollWidth <= window.innerWidth"), true, `${name} has horizontal page overflow`);
  if (name.startsWith("library-")) {
    const clipped = await cdp.evaluate(`Array.from(document.querySelectorAll('article button[aria-label], article h4')).filter(element => {
      const bounds = element.getBoundingClientRect();
      const card = element.closest('article').getBoundingClientRect();
      return bounds.width <= 0 || bounds.left < card.left || bounds.right > card.right || bounds.bottom > card.bottom;
    }).map(element => element.getAttribute('aria-label') || element.textContent)`);
    assert.deepEqual(clipped, [], `${name} has clipped file controls or titles`);
  }
  if (process.env.E2E_SCREENSHOT_DIR) {
    await mkdir(process.env.E2E_SCREENSHOT_DIR, { recursive: true });
    const { cssContentSize } = await cdp.send("Page.getLayoutMetrics");
    const { data } = await cdp.send("Page.captureScreenshot", { format: "png", captureBeyondViewport: true, clip: { ...cssContentSize, scale: 1 } });
    await writeFile(path.join(process.env.E2E_SCREENSHOT_DIR, `${name}.png`), Buffer.from(data, "base64"));
  }
  await cdp.send("Emulation.setDeviceMetricsOverride", { width: 1440, height: 1000, deviceScaleFactor: 1, mobile: false });
  await cdp.send("Emulation.setTouchEmulationEnabled", { enabled: false });
}

async function getJSON(url) {
  const response = await fetch(url);
  assert.equal(response.ok, true, `GET ${url} failed: ${response.status}`);
  return response.json();
}

async function waitForBackendJobStatus(baseURL, status, timeoutMs = 20000, jobID = "") {
  const deadline = Date.now() + timeoutMs;
  let lastJob = null;
  while (Date.now() < deadline) {
    const data = await getJSON(jobID ? `${baseURL}/api/jobs/${jobID}` : `${baseURL}/api/jobs`);
    lastJob = jobID ? data : data.jobs?.[0] ?? null;
    if (lastJob?.status === status) return lastJob;
    await new Promise(resolve => setTimeout(resolve, 100));
  }
  throw new Error(`Timed out waiting for backend job status ${status}; last job: ${JSON.stringify(lastJob)}`);
}

async function main() {
  const chromePath = findChrome();
  const tempRoot = await mkdtemp(path.join(os.tmpdir(), "yt-dl-go-browser-e2e-"));
  const dataDir = path.join(tempRoot, "data");
  const chromeData = path.join(tempRoot, "chrome");
  const binary = path.join(tempRoot, process.platform === "win32" ? "yt-dl-go-e2e.exe" : "yt-dl-go-e2e");
  await mkdir(dataDir, { recursive: true, mode: 0o700 });
  await mkdir(chromeData, { recursive: true, mode: 0o700 });
  if (process.platform === "win32") {
    // Node's mkdir mode does not restrict Windows ACLs. The fixture must meet
    // the same private DATA_DIR policy as a normal service instance.
    const identity = spawnSync("whoami", ["/user", "/fo", "csv", "/nh"], { encoding: "utf8", windowsHide: true });
    const sid = identity.stdout?.match(/S-1-[0-9-]+/)?.[0];
    assert.ok(sid, `Could not resolve the Windows test identity: ${identity.stderr}`);
    const acl = spawnSync("icacls", [dataDir, "/inheritance:r", "/grant:r", `*${sid}:(OI)(CI)F`], { encoding: "utf8", windowsHide: true });
    assert.equal(acl.status, 0, `Could not secure the E2E data directory: ${acl.stdout}\n${acl.stderr}`);
  }

  let service;
  let chrome;
  let cdp;
  let baseURL = "";
  let serviceLog = () => "";
  let chromeLog = () => "";

  try {
    const build = spawnSync("go", ["build", "-tags=e2e", "-o", binary, "."], {
      cwd: serverDir,
      encoding: "utf8",
      env: process.env,
    });
    if (build.status !== 0) {
      throw new Error(`E2E fixture server build failed:\n${build.stdout}\n${build.stderr}`);
    }

    const port = await freePort();
    const debugPort = await freePort();
    baseURL = `http://127.0.0.1:${port}`;

    const startService = async () => {
      service = spawn(binary, [], {
        cwd: serverDir,
        env: {
          ...process.env,
          ADDR: `127.0.0.1:${port}`,
          DATA_DIR: dataDir,
          YT_DL_GO_E2E_FIXTURE: "1",
          NO_BROWSER: "1",
          RETENTION: "1h",
          JOB_TIMEOUT: "2m",
        },
        stdio: ["ignore", "pipe", "pipe"],
      });
      serviceLog = captureProcess(service, "service");
      await waitForHTTP(`${baseURL}/api/health`);
    };

    await startService();
    const folderSettings = await fetch(`${baseURL}/api/settings`, {
      method: "PUT", headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ downloadLocation: path.join(tempRoot, "library") }),
    });
    assert.equal(folderSettings.ok, true);

    chrome = spawn(chromePath, [
      "--headless=new",
      "--disable-gpu",
      "--disable-dev-shm-usage",
      "--no-sandbox",
      "--no-first-run",
      "--no-default-browser-check",
      `--remote-debugging-port=${debugPort}`,
      `--user-data-dir=${chromeData}`,
      "about:blank",
    ], { stdio: ["ignore", "pipe", "pipe"] });
    chromeLog = captureProcess(chrome, "chrome");
    // Cold hosted runners can take over 30 seconds to expose DevTools.
    await waitForHTTP(`http://127.0.0.1:${debugPort}/json/version`, 60000);

    const targets = await (await fetch(`http://127.0.0.1:${debugPort}/json/list`)).json();
    const target = targets.find(item => item.type === "page" && item.webSocketDebuggerUrl);
    assert.ok(target, "Chrome did not expose a debuggable page target");

    cdp = new CDP(target.webSocketDebuggerUrl);
    await cdp.connect();
    await cdp.send("Runtime.enable");
    await cdp.send("Page.enable");
    await cdp.send("Log.enable");
    await cdp.send("Network.enable");
    await cdp.send("Emulation.setDeviceMetricsOverride", { width: 1440, height: 1000, deviceScaleFactor: 1, mobile: false });
    const navigation = await cdp.send("Page.navigate", { url: `${baseURL}/` });
    if (navigation.errorText) throw new Error(`Chrome navigation failed: ${navigation.errorText}`);
    await waitFor(cdp, `document.readyState === "complete"`, "browser document load");
    await waitFor(cdp, bodyIncludes("Ready"), "service connection in browser");
    await captureScreenshot(cdp, "queue-empty");
    await captureScreenshot(cdp, "queue-empty-mobile", 390, 844);

    // 1-3: actual service startup, URL inspection, and queue creation.
    await setValue(cdp, "#video-url", fixtureURL);
    await clickButton(cdp, "View options");
    await waitFor(cdp, bodyIncludes("E2E Fixture Video"), "fixture inspection result");
    await captureScreenshot(cdp, "inspection");
    await captureScreenshot(cdp, "inspection-mobile", 390, 844);
    await clickSelector(cdp, 'input[aria-label="Confirm download rights"]');
    await clickSelector(cdp, 'input[aria-label="Add as paused"]');
    await clickButton(cdp, "Add 1 to queue");
    await waitFor(cdp, `document.querySelector("#new-download-form")?.hidden === true`, "collapsed new-download form");
    for (const width of [320, 680]) {
      await cdp.send("Emulation.setDeviceMetricsOverride", { width, height: 720, deviceScaleFactor: 1, mobile: width < 640 });
      await clickButton(cdp, "Settings");
      await clickButton(cdp, "Add links");
      await waitFor(cdp, `document.activeElement?.id === "video-url"`, "reopened download field");
      await waitFor(cdp, `document.querySelector("#new-download-heading").getBoundingClientRect().top >= document.querySelector("header").getBoundingClientRect().bottom`, "download form heading below header");
    }
    await cdp.send("Emulation.setDeviceMetricsOverride", { width: 1440, height: 1000, deviceScaleFactor: 1, mobile: false });
    await waitForBackendJobStatus(baseURL, "paused");
    await waitForEnabledSelector(cdp, '[aria-label^="Edit queued settings for "]', "paused configuration editor");
    await rightClickSelector(cdp, 'article[id^="queue-job-"]');
    await clickButton(cdp, "Edit queued settings");
    await setValue(cdp, 'select[aria-label^="Quality for "]', "480");
    await captureScreenshot(cdp, "queue-editor");
    await captureScreenshot(cdp, "queue-editor-mobile", 390, 844);
    const configurationResponse = cdp.waitEvent("Network.responseReceived", params => params?.response?.url?.endsWith("/configuration") === true);
    await clickButton(cdp, "Save queue settings");
    assert.equal((await configurationResponse).response.status, 200);
    assert.equal((await getJSON(`${baseURL}/api/jobs`)).jobs[0].quality, "480");
    await clickSelector(cdp, 'input[aria-label^="Select "]');
    const bulkResponse = cdp.waitEvent("Network.responseReceived", params => params?.response?.url?.endsWith("/bulk") === true);
    await clickSelector(cdp, '[aria-label="Resume selected jobs"]');
    assert.equal((await bulkResponse).response.status, 200);
    await waitFor(cdp, bodyIncludes("Downloading"), "active download");

    // 4: pause and resume through the browser UI while the fixture stream is live.
    // Queue creation can briefly leave row actions disabled even after the first
    // live "Downloading" paint. Wait for the actual enabled controls so a DOM
    // click cannot be silently ignored by the browser.
    const pauseSelector = '[aria-label^="Pause E2E Fixture Video"]';
    const resumeSelector = '[aria-label^="Resume E2E Fixture Video"]';
    await waitForEnabledSelector(cdp, pauseSelector, "enabled pause control");
    const pauseRequestPromise = cdp.waitEvent(
      "Network.requestWillBeSent",
      params => params?.request?.url?.endsWith("/pause") === true,
      15000,
    );
    const pauseResponsePromise = cdp.waitEvent(
      "Network.responseReceived",
      params => params?.response?.url?.endsWith("/pause") === true,
      15000,
    );
    await rightClickSelector(cdp, 'article[id^="queue-job-"]');
    await clickSelector(cdp, '[role="menuitem"]');
    const pauseRequest = await pauseRequestPromise;
    assert.equal(pauseRequest.request.method, "POST", `pause request used ${pauseRequest.request.method}`);
    const pauseResponse = await pauseResponsePromise;
    assert.equal(pauseResponse.response.status, 200, `pause API returned ${pauseResponse.response.status}`);
    await waitForBackendJobStatus(baseURL, "paused", 20000);
    await waitFor(cdp, bodyIncludes("Paused"), "paused job");
    await waitForEnabledSelector(cdp, resumeSelector, "enabled resume control");
    await clickSelector(cdp, resumeSelector);

    // 5-6: completion must surface in the queue and Library.
    await waitFor(cdp, bodyIncludes("Completed"), "completed job", 30000);
    await clickButton(cdp, "Vault");
    await waitFor(cdp, bodyIncludes("Media Vault"), "Vault page");
    assert.equal(await cdp.evaluate(`new URL(location.href).searchParams.get("view")`), "vault");
    await waitFor(cdp, bodyIncludes("E2E Fixture Video"), "completed Vault item");
    await captureScreenshot(cdp, "library-desktop");
    await captureScreenshot(cdp, "library-mobile", 390, 844);
    await captureScreenshot(cdp, "library-narrow", 320, 720);
    await rightClickSelector(cdp, '[data-media-card]');
    if (process.env.E2E_SCREENSHOT_DIR) {
      // Capture the current viewport without the layout helper's resize/scroll,
      // which intentionally dismisses an open context menu.
      const { data } = await cdp.send("Page.captureScreenshot", { format: "png", captureBeyondViewport: false });
      await writeFile(path.join(process.env.E2E_SCREENSHOT_DIR, "library-context-menu.png"), Buffer.from(data, "base64"));
    }
    await clickButton(cdp, "Add favorite");
    await waitFor(cdp, `Boolean(document.querySelector('[data-media-card] button[aria-label^="Remove favorite:"]'))`, "favorite from context menu");

    const beforeRestart = await getJSON(`${baseURL}/api/library`);
    assert.equal(beforeRestart.jobs.length, 1, "completed Vault item was not persisted");
    assert.equal(beforeRestart.jobs[0].status, "completed", "fixture Vault item did not complete");

    // 7: save settings through the real UI/API.
    await clickButton(cdp, "Settings");
    assert.equal(await cdp.evaluate(`new URL(location.href).searchParams.get("view")`), "settings");
    assert.equal(await cdp.evaluate(`document.querySelector('button[aria-controls="advanced-settings"]').getAttribute("aria-expanded")`), "false");
    assert.equal(await cdp.evaluate(`document.querySelector('#advanced-settings') === null`), true);
    await captureScreenshot(cdp, "settings-basic");
    await captureScreenshot(cdp, "settings-basic-mobile", 390, 844);
    await clickSelector(cdp, 'button[aria-controls="advanced-settings"]');
    await captureScreenshot(cdp, "settings-advanced");
    await captureScreenshot(cdp, "settings-advanced-mobile", 390, 844);
    await setValue(cdp, "#naming-pattern", "E2E {title}");
    await setValue(cdp, 'select[aria-label="Default video format"]', "av1");
    await setValue(cdp, 'input[aria-label="Maximum concurrent downloads"]', "2");
    await clickSelector(cdp, 'button[aria-controls="advanced-settings"]');
    await clickButton(cdp, "Save preferences");
    await waitFor(cdp, bodyIncludes("Saved"), "settings save acknowledgement");

    let settings = (await getJSON(`${baseURL}/api/settings`)).settings;
    assert.equal(settings.namingPattern, "E2E {title}");
    assert.equal(settings.defaultVideoStrategy, "av1");
    assert.equal(settings.maxConcurrentDownloads, 2);

    // 8: restart the service against the same SQLite/data directory, then reload
    // the browser and prove both settings and completed Library state survive.
    await stopProcess(service);
    await startService();
    await cdp.send("Page.reload", { ignoreCache: true });
    await waitFor(cdp, bodyIncludes("Ready"), "service reconnect after restart", 30000);
    await clickButton(cdp, "Settings");
    await clickSelector(cdp, 'button[aria-controls="advanced-settings"]');
    await waitFor(cdp, `document.querySelector("#naming-pattern")?.value === "E2E {title}"`, "persisted naming pattern");
    assert.equal(await readValue(cdp, 'select[aria-label="Default video format"]'), "av1");
    assert.equal(await readValue(cdp, 'input[aria-label="Maximum concurrent downloads"]'), "2");
    await clickButton(cdp, "Vault");
    await waitFor(cdp, bodyIncludes("E2E Fixture Video"), "persisted Vault item after restart");

    settings = (await getJSON(`${baseURL}/api/settings`)).settings;
    assert.equal(settings.namingPattern, "E2E {title}");
    assert.equal(settings.defaultVideoStrategy, "av1");
    const afterRestart = await getJSON(`${baseURL}/api/library`);
    assert.equal(afterRestart.jobs.length, 1);
    assert.equal(afterRestart.jobs[0].status, "completed");

    // Missing files keep their Library metadata because an unavailable volume
    // can look empty. Only explicit forget removes that metadata.
    const addedResponse = await fetch(`${baseURL}/api/jobs`, {
      method: "POST", headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ url: fixtureURL, quality: "best", rightsConfirmed: true }),
    });
    assert.equal(addedResponse.status, 202);
    const addedJob = await addedResponse.json();
    const secondJob = await waitForBackendJobStatus(baseURL, "completed", 30000, addedJob.id);
    assert.equal(secondJob.id, addedJob.id);
    const folderResponse = await fetch(`${baseURL}/api/jobs/${addedJob.id}/filesystem`, {
      method: "POST", headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ fileId: secondJob.files[0].id, action: "copy-path" }),
    });
    assert.equal(folderResponse.ok, true);
    await unlink((await folderResponse.json()).path);
    await stopProcess(service);
    await startService();
    const reconciled = await getJSON(`${baseURL}/api/library`);
    assert.deepEqual(new Set(reconciled.jobs.map(job => job.id)), new Set([beforeRestart.jobs[0].id, secondJob.id]));
    const unavailable = reconciled.jobs.find(job => job.id === secondJob.id);
    const surviving = reconciled.jobs.find(job => job.id === beforeRestart.jobs[0].id);
    assert.equal(unavailable.files[0].publishedAvailable, false, "missing file should be reported unavailable");
    assert.equal(surviving.files[0].publishedAvailable, true, "surviving file should remain available");
    const forgetResponse = await fetch(`${baseURL}/api/jobs/${secondJob.id}/library-items/${secondJob.files[0].id}`, { method: "DELETE" });
    assert.equal(forgetResponse.status, 204, "missing metadata should remain explicitly removable");
    const afterForget = await getJSON(`${baseURL}/api/library`);
    assert.deepEqual(afterForget.jobs.map(job => job.id), [beforeRestart.jobs[0].id]);
    await cdp.send("Page.reload", { ignoreCache: true });
    await waitFor(cdp, bodyIncludes("Ready"), "service reconnect after reconciliation", 30000);
    await clickButton(cdp, "Vault");
    await waitFor(cdp, bodyIncludes("E2E Fixture Video"), "surviving Vault item");

    // 9: destructive browser actions must surface an explicit confirmation
    // before the API mutation is allowed.
    const dialogPromise = cdp.waitEvent("Page.javascriptDialogOpening");
    const clickPromise = cdp.evaluate(`(() => {
      const button = [...document.querySelectorAll("button")].find(item => item.textContent.trim() === "Delete entire download");
      if (!button) return false;
      button.click();
      return true;
    })()`, 30000);
    const dialog = await dialogPromise;
    let acceptDeletion = false;
    try {
      assert.equal(dialog.type, "confirm");
      assert.match(dialog.message, /permanently delete ALL files belonging to this download/i);
      assert.match(dialog.message, /including media on Vault pages you have not loaded/i);
      assert.match(dialog.message, /cannot be undone/i);
      acceptDeletion = true;
    } finally {
      // Dismiss even an unexpected dialog before collecting diagnostics, so a
      // failed assertion cannot leave Runtime.evaluate blocked on confirmation.
      await cdp.send("Page.handleJavaScriptDialog", { accept: acceptDeletion });
      assert.equal(await clickPromise, true);
    }
    await waitFor(cdp, bodyIncludes("Your media vault is empty"), "destructive deletion completion", 20000);
    const afterDelete = await getJSON(`${baseURL}/api/library`);
    assert.equal(afterDelete.jobs.length, 0, "confirmed delete-everywhere did not remove Vault history");

    console.log("Browser E2E passed: startup, inspect, add-as-paused, configuration editing, bulk resume, pause/resume, completion, Vault, settings, restart persistence, deleted-file reconciliation, confirmation.");
  } catch (error) {
    console.error(error?.stack || error);
    if (cdp) {
      try {
        const browserState = await cdp.evaluate(`({
          url: location.href,
          readyState: document.readyState,
          title: document.title,
          body: document.body?.innerText?.slice(0, 5000) ?? "",
          html: document.documentElement?.outerHTML?.slice(0, 3000) ?? ""
        })`, 5000);
        console.error("\n--- browser state ---\n" + JSON.stringify(browserState, null, 2));
        const interestingEvents = cdp.events.filter(event => {
          if (event.method === "Network.responseReceived") {
            const response = event.params?.response;
            return response && (response.status >= 400 || response.url?.includes("/assets/"));
          }
          return true;
        });
        console.error("\n--- browser DevTools events ---\n" + JSON.stringify(interestingEvents, null, 2));
        try {
          const jobsState = await getJSON(`${baseURL}/api/jobs`);
          console.error("\n--- backend jobs ---\n" + JSON.stringify(jobsState, null, 2));
        } catch (jobsError) {
          console.error("\n--- backend jobs diagnostic failed ---\n" + jobsError);
        }
      } catch (diagnosticError) {
        console.error("\n--- browser diagnostics failed ---\n" + diagnosticError);
      }
    }
    console.error("\n--- service log ---\n" + serviceLog());
    console.error("\n--- chrome log ---\n" + chromeLog());
    process.exitCode = 1;
  } finally {
    cdp?.close();
    await stopProcess(service);
    await stopProcess(chrome);
    for (let attempt = 0; attempt < 5; attempt++) {
      try {
        await rm(tempRoot, { recursive: true, force: true });
        break;
      } catch (cleanupError) {
        if (attempt === 4) {
          console.warn(`Could not fully remove E2E temp directory: ${cleanupError.message}`);
          break;
        }
        await new Promise(resolve => setTimeout(resolve, 250));
      }
    }
  }
}

await main();
