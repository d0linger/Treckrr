import { test, expect, Page } from "@playwright/test";
import { readFileSync } from "node:fs";
import path from "node:path";

// Real application scripts and IndexedDB, with HTTP isolated from the app DB.
// In particular, keep all three submit handlers in their production order.
const web = path.resolve(__dirname, "../../internal/web");
const layout = readFileSync(path.join(web, "templates/layout.html"), "utf8");
const panel = layout.slice(layout.indexOf('<div class="offlineq"'), layout.indexOf('<script src="/static/js/app.js'));
const fixture = `<!doctype html><html lang="de"><head>
  <meta charset="utf-8"><meta name="user-id" content="7">
  <link rel="stylesheet" href="/static/css/app.css">
  </head><body><button data-offline-badge hidden></button>
  <form method="post" action="/entries" data-entry-form data-pricing-url="/api/pricing">
    <input name="csrf_token" value="fresh-csrf" type="hidden">
    <input name="neighbor_id" value="11" type="hidden"><input name="year_id" value="22" type="hidden">
    <input name="entry_date" value="2026-09-10"><input name="task_label" value="Mähen">
    <input name="hours" data-hours value="2"><input name="unit" data-unit value="h">
    <select name="gespann_id" data-gespann-select><option value="33">Mähwerk</option></select>
    <select name="person_id"><option value="44">Helfer</option></select>
    <span data-rate></span><span data-cost></span>
    <button type="submit" class="btn btn--primary">Buchung speichern</button>
  </form>
  <form method="post" action="/entries/quick" data-quick-form>
    <input name="csrf_token" value="fresh-csrf" type="hidden">
    <input name="neighbor_id" value="11" type="hidden"><input name="year_id" value="22" type="hidden">
    ${[1, 2].map(i => `<input name="q_date" value="2026-09-0${i}">
      <input name="q_gespann" value="33"><input name="q_hours" value="${i}">
      <input name="q_person" value="${i === 1 ? "44" : "55"}">
      <input name="q_key" data-quick-key type="hidden">`).join("")}
    <button type="submit">Schnell speichern</button>
  </form>
  <form method="post" action="/logout"><button type="submit">Abmelden</button></form>${panel}
  <script src="/static/js/app.js"></script><script src="/static/js/offline.js"></script>
  <script src="/static/js/entry-form.js"></script></body></html>`;

async function queue(page: Page) {
  return page.evaluate(async () => {
    const db = await new Promise<IDBDatabase>((resolve, reject) => {
      const request = indexedDB.open("treckrr-offline", 1);
      request.onsuccess = () => resolve(request.result);
      request.onerror = () => reject(request.error);
    });
    try {
      return await new Promise<any[]>((resolve, reject) => {
        const request = db.transaction("queue").objectStore("queue").getAll();
        request.onsuccess = () => resolve(request.result);
        request.onerror = () => reject(request.error);
      });
    } finally { db.close(); }
  });
}

/** Reads a successful control from both historical objects and lossless pairs. */
function queuedValue(item: any, name: string): string | undefined {
  return item?.data.__pairs ? item.data.__pairs.find(([key]: string[]) => key === name)?.[1] : item?.data[name];
}

test.beforeEach(async ({ page }) => {
  page.on("pageerror", error => { throw error; });
  await page.route("**/*", async route => {
    const pathname = new URL(route.request().url()).pathname;
    if (pathname === "/fixture") return route.fulfill({ contentType: "text/html", body: fixture });
    if (["/static/js/app.js", "/static/js/offline.js", "/static/js/entry-form.js", "/static/css/app.css"].includes(pathname)) {
      return route.fulfill({
        contentType: pathname.endsWith(".css") ? "text/css" : "application/javascript",
        body: readFileSync(path.join(web, pathname), "utf8"),
      });
    }
    if (pathname === "/api/pricing" || pathname === "/api/entries/precheck") {
      return route.fulfill({ json: {} });
    }
    return route.fulfill({ status: 404 });
  });
  await page.goto("http://offline.test/fixture");
});

test("rejected quick batch survives reload, can be exported and retries with the original row keys", async ({ page, context }) => {
  let status = 422;
  const submissions: URLSearchParams[] = [];
  const reason = "1 Buchung(en) gespeichert, 1 Zeile(n) ungültig: Person braucht einen Stundensatz. <b>kein HTML</b>";
  await page.route("**/entries/quick", async route => {
    submissions.push(new URLSearchParams(route.request().postData()!));
    await route.fulfill({ status, headers: status === 204 ? { "X-Treckrr-Replay": "accepted" } : {}, contentType: "text/plain", body: status === 422 ? reason : "" });
  });
  await context.setOffline(true);
  await page.getByRole("button", { name: "Schnell speichern" }).click();
  await expect.poll(async () => (await queue(page)).length).toBe(1);
  const original = (await queue(page))[0];
  expect(original.data.__pairs.filter(([key]: string[]) => key === "q_key")).toHaveLength(2);
  expect(original.data.__pairs.some(([key]: string[]) => key === "csrf_token")).toBe(false);
  await context.setOffline(false);
  await expect.poll(() => submissions.length).toBe(1);
  await expect.poll(async () => (await queue(page))[0]?.rejection?.status).toBe(422);
  expect((await queue(page))[0].data).toEqual(original.data);

  await page.reload();
  await page.locator("[data-offline-badge]").click();
  await expect(page.locator("[data-offline-list]")).toContainText(reason);
  expect(submissions).toHaveLength(1); // A rejected batch needs a deliberate retry.
  await expect(page.locator("[data-offline-list] b")).toHaveCount(0);
  await page.setViewportSize({ width: 375, height: 812 });
  await page.getByText("Erfasste Daten anzeigen", { exact: true }).click();
  await expect(page.locator(".offlineq__data")).toContainText("q_hours: 2");
  expect(await page.locator(".offlineq__sheet").evaluate(el => el.scrollWidth <= el.clientWidth)).toBe(true);
  await page.screenshot({ path: test.info().outputPath("offline-recovery-mobile.png") });
  const downloadPromise = page.waitForEvent("download");
  await page.getByRole("button", { name: "Daten sichern" }).click();
  const download = await downloadPromise;
  const backup = JSON.parse(readFileSync((await download.path())!, "utf8"));
  expect(backup.data).toEqual(original.data);
  expect(backup.rejection.message).toBe(reason);
  expect((await queue(page)).length).toBe(1); // Export does not discard.

  status = 204; // Master data corrected; an already-saved row must not duplicate.
  await page.locator("[data-offline-flush]").click();
  await expect.poll(async () => (await queue(page)).length).toBe(0);
  expect(submissions).toHaveLength(2);
  expect([...submissions[1]]).toEqual([...submissions[0]]);
  expect(submissions[1].get("csrf_token")).toBe("fresh-csrf");
  await expect(page.locator("[data-offline-list]")).toContainText("Nichts in der Warteschlange");
});

test("400 keeps a single booking until the user explicitly discards it", async ({ page, context }) => {
  await page.route("**/entries", route => route.fulfill({ status: 400, contentType: "text/plain", body: "Jahr gesperrt." }));
  await context.setOffline(true);
  await page.getByRole("button", { name: "Buchung speichern", exact: true }).click();
  await expect.poll(async () => (await queue(page)).length).toBe(1);
  await context.setOffline(false);
  await expect.poll(async () => (await queue(page))[0]?.rejection?.status).toBe(400);
  await page.locator("[data-offline-badge]").click();
  await expect(page.locator("[data-offline-list]")).toContainText("Jahr gesperrt.");
  page.once("dialog", dialog => dialog.dismiss());
  await page.getByRole("button", { name: "Verwerfen", exact: true }).click();
  expect((await queue(page)).length).toBe(1);
  page.once("dialog", dialog => dialog.accept());
  await page.getByRole("button", { name: "Verwerfen", exact: true }).click();
  await expect.poll(async () => (await queue(page)).length).toBe(0);
});

test("a rejected single booking can be corrected without losing its original data or key", async ({ page, context }) => {
  const submissions: URLSearchParams[] = [];
  await page.route("**/entries", route => {
    const data = new URLSearchParams(route.request().postData()!);
    submissions.push(data);
    return route.fulfill(data.get("person_id") === "55" ? { status: 204, headers: { "X-Treckrr-Replay": "accepted" } } : { status: 422 });
  });
  await context.setOffline(true);
  await page.getByRole("button", { name: "Buchung speichern", exact: true }).click();
  await expect.poll(async () => (await queue(page)).length).toBe(1);
  const original = (await queue(page))[0];
  await context.setOffline(false);
  await expect.poll(async () => (await queue(page))[0]?.rejection?.status).toBe(422);
  await page.locator("[data-offline-badge]").click();
  await page.getByText("Buchungsdaten korrigieren", { exact: true }).click();
  await page.getByLabel("Person-ID (leer = ohne Helfer)", { exact: true }).fill("55");
  await page.getByRole("button", { name: "Korrektur speichern", exact: true }).click();
  await expect.poll(async () => queuedValue((await queue(page))[0], "person_id")).toBe("55");
  const corrected = (await queue(page))[0];
  expect(corrected.originalData).toEqual(original.data);
  expect(queuedValue(corrected, "idempotency_key")).toBe(queuedValue(original, "idempotency_key"));
  expect(queuedValue(corrected, "neighbor_id")).toBe(queuedValue(original, "neighbor_id"));
  expect(queuedValue(corrected, "year_id")).toBe(queuedValue(original, "year_id"));
  await page.reload();
  expect(submissions).toHaveLength(1); // Saving/reloading never silently retries an edit.
  await page.locator("[data-offline-badge]").click();
  await page.locator("[data-offline-flush]").click();
  await expect.poll(async () => (await queue(page)).length).toBe(0);
  expect(submissions[1].get("person_id")).toBe("55");
  expect(submissions[1].get("idempotency_key")).toBe(submissions[0].get("idempotency_key"));
});

test("correcting a partially saved quick batch retains every key and deduplicates accepted rows", async ({ page, context }) => {
  const accepted = new Map<string, string>();
  const submissions: URLSearchParams[] = [];
  await page.route("**/entries/quick", route => {
    const data = new URLSearchParams(route.request().postData()!);
    submissions.push(data);
    const keys = data.getAll("q_key"), persons = data.getAll("q_person");
    keys.forEach((key, i) => { if (persons[i] !== "55" && !accepted.has(key)) accepted.set(key, persons[i]); });
    return route.fulfill(persons.includes("55") ? { status: 422 } : { status: 204, headers: { "X-Treckrr-Replay": "accepted" } });
  });
  await context.setOffline(true);
  await page.getByRole("button", { name: "Schnell speichern" }).click();
  await expect.poll(async () => (await queue(page)).length).toBe(1);
  const original = (await queue(page))[0];
  await context.setOffline(false);
  await expect.poll(async () => (await queue(page))[0]?.rejection?.status).toBe(422);
  expect(accepted.size).toBe(1);
  await page.locator("[data-offline-badge]").click();
  await page.getByText("Buchungsdaten korrigieren", { exact: true }).click();
  await page.getByLabel("Zeile 2 · Person-ID (leer = ohne Helfer)", { exact: true }).fill("66");
  await page.setViewportSize({ width: 375, height: 812 });
  expect(await page.locator(".offlineq__sheet").evaluate(el => el.scrollWidth <= el.clientWidth)).toBe(true);
  await page.screenshot({ path: test.info().outputPath("offline-correction-mobile.png") });
  await page.getByRole("button", { name: "Korrektur speichern", exact: true }).click();
  await expect.poll(async () => (await queue(page))[0]?.originalData).toEqual(original.data);
  const corrected = (await queue(page))[0];
  expect(corrected.data.__pairs.filter(([key]: string[]) => key === "q_key"))
    .toEqual(original.data.__pairs.filter(([key]: string[]) => key === "q_key"));
  await page.locator("[data-offline-flush]").click();
  await expect.poll(async () => (await queue(page)).length).toBe(0);
  expect(submissions).toHaveLength(2);
  expect(accepted.size).toBe(2);
  expect([...accepted.values()]).toEqual(["44", "66"]);
});

test("offline capture coordinates all submit handlers and releases the save button", async ({ page, context }) => {
  let prechecks = 0;
  await page.route("**/api/entries/precheck?*", route => { prechecks++; return route.fulfill({ json: {} }); });
  await context.setOffline(true);
  const save = page.getByRole("button", { name: "Buchung speichern", exact: true });
  await save.click();
  await expect.poll(async () => (await queue(page)).length).toBe(1);
  await expect(save).toBeEnabled();
  await save.click();
  await expect.poll(async () => (await queue(page)).length).toBe(2);
  await expect(save).toBeEnabled();
  const items = await queue(page);
  expect(new Set(items.map(item => queuedValue(item, "idempotency_key"))).size).toBe(2);
  expect(items.every(item => item.user === "7" && queuedValue(item, "person_id") === "44")).toBe(true);
  expect(prechecks).toBe(0);
});

// HTTP is mocked. Select the initial online-submit branch even on a loopback-only runner.
async function reportOnline(page: Page) {
  await page.evaluate(() => { Object.defineProperty(navigator, "onLine", { configurable: true, get: () => true }); });
}

for (const outcome of ["expired", "partial", "unexpected-success", "html-error"] as const) {
  test(`first online quick save retains original rows after ${outcome}`, async ({ page }) => {
    await reportOnline(page);
    let keys: string[] = [];
    await page.route("**/entries/quick", async route => {
      const request = route.request();
      expect(request.headers()["x-booking-response"]).toBe("json");
      keys = new URLSearchParams(request.postData()!).getAll("q_key");
      if (outcome === "expired") return route.fulfill({ status: 303, headers: { Location: "/login" } });
      if (outcome === "unexpected-success") return route.fulfill({ status: 204 });
      if (outcome === "html-error") return route.fulfill({ status: 400, contentType: "text/html", body: "<!doctype html><title>Proxy error</title>" });
      return route.fulfill({ status: 422, json: {
        message: "Zeile 2 prüfen",
        rows: { [keys[0]]: { status: "saved" }, [keys[1]]: { status: "invalid" } },
      } });
    });
    await page.getByRole("button", { name: "Schnell speichern" }).click();
    await expect.poll(async () => (await queue(page)).length).toBe(1);
    const item = (await queue(page))[0];
    expect(item.user).toBe("7");
    expect(item.data.__pairs.filter(([k]: string[]) => k === "q_key").map(([,v]: string[]) => v)).toEqual(keys);
    expect(item.data.__pairs.filter(([k]: string[]) => k === "q_hours").map(([,v]: string[]) => v)).toEqual(["1", "2"]);
    if (outcome === "partial") {
      expect(item.rejection.rows[keys[0]].status).toBe("saved");
      expect(item.rejection.rows[keys[1]].status).toBe("invalid");
    }
    if (outcome === "html-error") {
      expect(item.rejection.status).toBe(400);
      expect(item.rejection.message).toBe("");
    }
  });
}

test("first online quick save navigates after explicit acknowledgement", async ({ page }) => {
  await reportOnline(page);
  await page.route("**/entries/quick", route => route.fulfill({ status: 204, headers: { "X-Treckrr-Replay": "accepted" } }));
  await page.route("**/neighbors/11?year=22&view=bookings", route => route.fulfill({ contentType: "text/html", body: "gespeichert" }));
  await page.getByRole("button", { name: "Schnell speichern" }).click();
  await expect(page.locator("body")).toHaveText("gespeichert");
  expect(await queue(page)).toHaveLength(0);
});

test("online save still reaches exactly one POST after the precheck", async ({ page }) => {
  let prechecks = 0, posts = 0;
  await page.route("**/api/entries/precheck?*", route => { prechecks++; return route.fulfill({ json: {} }); });
  await page.route("**/entries", route => {
    posts++;
    expect(route.request().method()).toBe("POST");
    // The server's answer to every booking form: 303 to the account page.
    return route.fulfill({ status: 303, headers: { Location: "/neighbors/11?year=22&view=bookings" } });
  });
  await page.route("**/neighbors/11?year=22&view=bookings", route => route.fulfill({ contentType: "text/html", body: "Buchung gespeichert." }));
  await page.getByRole("button", { name: "Buchung speichern", exact: true }).click();
  await expect(page.locator("body")).toHaveText("Buchung gespeichert.");
  await expect(page).toHaveURL("http://offline.test/neighbors/11?year=22&view=bookings");
  expect(prechecks).toBe(1);
  expect(posts).toBe(1);
});

test("a booking from a portal request stays with it whatever the server answers", async ({ page }) => {
  await page.evaluate(() => {
    const request = Object.assign(document.createElement("input"), { type: "hidden", name: "portal_request", value: "77" });
    document.querySelector("[data-entry-form]")!.append(request);
  });
  await page.route("**/api/entries/precheck?*", route => route.fulfill({ json: {} }));
  await page.route("**/entries", route => route.fulfill({ status: 303, headers: { Location: "/neighbors/11?year=22&view=booking&anfrage=77" } }));
  await page.route("**/neighbors/11?*", route => route.fulfill({ contentType: "text/html", body: "Nicht gespeichert." }));
  await page.getByRole("button", { name: "Buchung speichern", exact: true }).click();
  await expect(page.locator("body")).toHaveText("Nicht gespeichert.");
  // The browser hides the target of the redirect, so the page names the request itself.
  await expect(page).toHaveURL("http://offline.test/neighbors/11?year=22&view=bookings&anfrage=77");
});

test("a local-only connection can retry queued work and save a new booking without an online event", async ({ page }) => {
  await page.addInitScript(() => Object.defineProperty(navigator, "onLine", { get: () => false }));
  let reachable = false;
  await page.route("**/livez", route => route.fulfill({ contentType: "text/plain", body: reachable ? "ok" : "maintenance" }));
  await page.reload();
  const save = page.getByRole("button", { name: "Buchung speichern", exact: true });
  await save.click();
  await expect.poll(async () => (await queue(page)).length).toBe(1);
  const key = queuedValue((await queue(page))[0], "idempotency_key");
  const replayed: string[] = [], posted: string[] = [];
  await page.route("**/entries", route => {
    const id = new URLSearchParams(route.request().postData()!).get("idempotency_key")!;
    if (route.request().headers()["x-offline-replay"] === "1") {
      replayed.push(id);
      return route.fulfill({ status: 204, headers: { "X-Treckrr-Replay": "accepted" } });
    }
    posted.push(id);
    return route.fulfill({ status: 303, headers: { Location: "/neighbors/11?year=22&view=bookings" } });
  });
  await page.route("**/neighbors/11?year=22&view=bookings", route => route.fulfill({ contentType: "text/html", body: "Buchung gespeichert." }));
  await page.locator("[data-offline-badge]").click();
  reachable = true;
  await page.locator("[data-offline-flush]").click();
  await expect.poll(async () => (await queue(page)).length).toBe(0);
  expect(replayed).toEqual([key]);

  await page.reload();
  await save.click();
  await expect(page.locator("body")).toHaveText("Buchung gespeichert.");
  expect(posted).toHaveLength(1);
  expect(posted[0]).toBeTruthy();
  expect(posted[0]).not.toBe(key);
});

test("an online save whose connection dies is queued instead of lost", async ({ page }) => {
  let posts = 0;
  await page.route("**/entries", route => { posts++; return route.abort("internetdisconnected"); });
  const save = page.getByRole("button", { name: "Buchung speichern", exact: true });
  const key = await page.locator('[name="idempotency_key"]').inputValue();
  await save.click();
  await expect.poll(async () => (await queue(page)).length).toBe(1);
  expect(posts).toBe(1);
  const item = (await queue(page))[0];
  expect(queuedValue(item, "idempotency_key")).toBe(key); // the POST that may have arrived deduplicates
  expect(item.created).toBeGreaterThan(0);
  await expect(save).toBeEnabled();
  expect(await page.locator('[name="idempotency_key"]').inputValue()).not.toBe(key);
});

test("pending online capture freezes controls and queues the exact submitted snapshot", async ({ page }) => {
  let reply!: () => void;
  const release = new Promise<void>(resolve => { reply = resolve; });
  let submitted: URLSearchParams | undefined;
  await page.route("**/entries", async route => {
    submitted = new URLSearchParams(route.request().postData()!);
    await release;
    await route.abort("internetdisconnected");
  });
  await page.getByRole("button", { name: "Buchung speichern", exact: true }).click();
  await expect.poll(() => submitted?.get("hours")).toBe("2");
  await expect(page.locator('[name="hours"]')).toBeDisabled();
  await expect(page.locator('[name="task_label"]')).toBeDisabled();
  // Even a script changing disabled controls cannot corrupt the replay payload.
  await page.locator('[name="hours"]').evaluate((input: HTMLInputElement) => { input.value = "99"; });
  reply();
  await expect.poll(async () => (await queue(page)).length).toBe(1);
  const saved = (await queue(page))[0];
  expect(queuedValue(saved, "hours")).toBe("2");
  expect(queuedValue(saved, "idempotency_key")).toBe(submitted!.get("idempotency_key"));
  await expect(page.locator('[name="hours"]')).toBeEnabled();
  await expect(page.getByRole("button", { name: "Buchung speichern", exact: true })).toBeEnabled();
});

for (const mode of ["offline", "lost-response"] as const) {
  test(`${mode} save stays locked until IndexedDB commits`, async ({ page, context }) => {
    // An open write transaction delays the real queue transaction, without
    // substituting a mock for IndexedDB's durability semantics.
    await page.evaluate(async () => {
      const db = await new Promise<IDBDatabase>((resolve, reject) => {
        const request = indexedDB.open("treckrr-offline", 1);
        request.onsuccess = () => resolve(request.result);
        request.onerror = () => reject(request.error);
      });
      let hold = true;
      const transaction = db.transaction("queue", "readwrite");
      const store = transaction.objectStore("queue");
      function keepAlive() { store.get("not-a-booking").onsuccess = () => { if (hold) keepAlive(); }; }
      keepAlive();
      (window as any).releaseQueueTransaction = () => { hold = false; };
      transaction.oncomplete = () => db.close();
      (window as any).queuedEvents = 0;
      document.querySelector("[data-entry-form]")!.addEventListener("treckrr:booking-queued", () => { (window as any).queuedEvents++; });
    });
    if (mode === "offline") await context.setOffline(true);
    else await page.route("**/entries", route => route.abort("internetdisconnected"));
    const save = page.getByRole("button", { name: "Buchung speichern", exact: true });
    await save.click();
    await expect(page.locator('[name="hours"]')).toBeDisabled();
    await expect(save).toBeDisabled();
    await expect(page.locator("[data-entry-form]")).toHaveAttribute("aria-busy", "true");
    // Even another submit event cannot create a second item while commit waits.
    await page.locator("[data-entry-form]").evaluate(form => form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true })));
    expect(await page.evaluate(() => (window as any).queuedEvents)).toBe(0);
    await page.evaluate(() => (window as any).releaseQueueTransaction());
    await expect.poll(async () => (await queue(page)).length).toBe(1);
    await expect(save).toBeEnabled();
    await expect(page.locator('[name="hours"]')).toBeEnabled();
    expect(await page.evaluate(() => (window as any).queuedEvents)).toBe(1);
  });
}

test("an unreachable precheck queues the booking without attempting the POST", async ({ page }) => {
  let posts = 0;
  await page.route("**/api/entries/precheck?*", route => route.abort("internetdisconnected"));
  await page.route("**/entries", route => { posts++; return route.fulfill({ status: 204, headers: { "X-Treckrr-Replay": "accepted" } }); });
  await page.getByRole("button", { name: "Buchung speichern", exact: true }).click();
  await expect.poll(async () => (await queue(page)).length).toBe(1);
  expect(posts).toBe(0);
  await expect(page.getByRole("button", { name: "Buchung speichern", exact: true })).toBeEnabled();
});

test("an empty date is filled with the capture day", async ({ page, context }) => {
  await page.locator('[name="entry_date"]').fill("");
  await context.setOffline(true);
  await page.getByRole("button", { name: "Buchung speichern", exact: true }).click();
  await expect.poll(async () => (await queue(page)).length).toBe(1);
  expect(queuedValue((await queue(page))[0], "entry_date")).toMatch(/^\d{4}-\d{2}-\d{2}$/);
});

test("discarding is blocked while the booking is being sent", async ({ page, context }) => {
  let reply!: () => void;
  const release = new Promise<void>(resolve => { reply = resolve; });
  let started = false;
  await page.route("**/entries", async route => {
    started = true;
    await release;
    await route.fulfill({ status: 422, contentType: "text/plain", body: "Person fehlt." });
  });
  await context.setOffline(true);
  await page.getByRole("button", { name: "Buchung speichern", exact: true }).click();
  await expect.poll(async () => (await queue(page)).length).toBe(1);
  await page.locator("[data-offline-badge]").click();
  await context.setOffline(false);
  await expect.poll(() => started).toBe(true);
  // The POST may already have stored it: "Verwerfen" must not pretend otherwise.
  await expect(page.getByRole("button", { name: "Verwerfen", exact: true })).toBeDisabled();
  const response = page.waitForResponse("**/entries");
  reply();
  await response;
  await expect(page.locator("[data-offline-list]")).toContainText("Person fehlt.");
  page.once("dialog", dialog => dialog.accept());
  await page.getByRole("button", { name: "Verwerfen", exact: true }).click();
  await expect.poll(async () => (await queue(page)).length).toBe(0);
  await expect(page.locator("[data-offline-list]")).toContainText("Nichts in der Warteschlange");
});

test("a failed badge read after replay restores queue controls", async ({ page, context }) => {
  await page.route("**/entries", route => route.fulfill({ status: 503 }));
  await context.setOffline(true);
  await page.getByRole("button", { name: "Buchung speichern", exact: true }).click();
  await page.locator("[data-offline-badge]").click();
  const discard = page.getByRole("button", { name: "Verwerfen", exact: true });
  await expect(discard).toBeVisible();
  await page.evaluate(() => {
    const original = IDBObjectStore.prototype.getAll;
    let reads = 0;
    IDBObjectStore.prototype.getAll = function (...args) {
      const request = original.apply(this, args);
      if (++reads === 2) { // sendAll reads first, then refreshBadge.
        IDBObjectStore.prototype.getAll = original;
        this.transaction.abort();
      }
      return request;
    };
  });
  await context.setOffline(false);
  await expect(page.getByText("Problem mit dem Offline-Speicher. Bitte die Warteschlange erneut prüfen.")).toBeVisible();
  await expect(discard).toBeEnabled();
  expect(await queue(page)).toHaveLength(1);
});

test("an aborted deletion after acknowledgement is reported and retries the same booking key", async ({ page, context }) => {
  const keys: (string | null)[] = [];
  await page.route("**/entries", route => {
    keys.push(new URLSearchParams(route.request().postData() || "").get("idempotency_key"));
    return route.fulfill({ status: 204, headers: { "X-Treckrr-Replay": "accepted" } });
  });
  await context.setOffline(true);
  await page.getByRole("button", { name: "Buchung speichern", exact: true }).click();
  await page.locator("[data-offline-badge]").click();
  await expect(page.getByRole("button", { name: "Verwerfen", exact: true })).toBeVisible();
  await page.evaluate(() => {
    const original = IDBObjectStore.prototype.delete;
    IDBObjectStore.prototype.delete = function (key) {
      IDBObjectStore.prototype.delete = original;
      const request = original.call(this, key);
      this.transaction.abort();
      return request;
    };
  });
  await context.setOffline(false);
  await expect(page.getByText("Problem mit dem Offline-Speicher. Bitte die Warteschlange erneut prüfen.")).toBeVisible();
  expect(await queue(page)).toHaveLength(1);
  expect(keys).toHaveLength(1);
  expect(keys[0]).toBeTruthy();
  await page.locator("[data-offline-flush]").click();
  await expect.poll(() => queue(page)).toHaveLength(0);
  expect(keys).toEqual([keys[0], keys[0]]);
});

test("a replay stored with different data is shown as saved, without a correction editor", async ({ page, context }) => {
  await page.route("**/entries", route => route.fulfill({
    status: 422, headers: { "X-Treckrr-Replay": "stored" }, contentType: "text/plain",
    body: "Bereits gespeichert (abweichend): Unter diesem Buchungsschlüssel ist schon eine Buchung mit anderen Daten gespeichert.",
  }));
  await context.setOffline(true);
  await page.getByRole("button", { name: "Buchung speichern", exact: true }).click();
  await expect.poll(async () => (await queue(page)).length).toBe(1);
  await context.setOffline(false);
  await expect.poll(async () => (await queue(page))[0]?.rejection?.stored).toBe(true);
  await page.locator("[data-offline-badge]").click();
  await expect(page.locator("[data-offline-list]")).toContainText("nicht neu erfassen");
  await expect(page.getByText("Buchungsdaten korrigieren", { exact: true })).toHaveCount(0);
  await expect(page.getByRole("link", { name: /im Konto ansehen/ })).toHaveAttribute("href", "/neighbors/11?year=22");
});

test("saved quick rows are read-only in the correction editor", async ({ page, context }) => {
  await page.route("**/entries/quick", route => {
    const keys = new URLSearchParams(route.request().postData()!).getAll("q_key");
    return route.fulfill({ status: 422, json: { message: "1 Buchung(en) gespeichert, 1 Zeile(n) ungültig.",
      rows: { [keys[0]]: { status: "saved" }, [keys[1]]: { status: "invalid", message: "Person fehlt." } } } });
  });
  await context.setOffline(true);
  await page.getByRole("button", { name: "Schnell speichern" }).click();
  await expect.poll(async () => (await queue(page)).length).toBe(1);
  await context.setOffline(false);
  await expect.poll(async () => (await queue(page))[0]?.rejection?.rows).toBeTruthy();
  await page.locator("[data-offline-badge]").click();
  await expect(page.locator("[data-offline-list]")).toContainText("Zeile 2: abgelehnt – Person fehlt.");
  await page.getByText("Buchungsdaten korrigieren", { exact: true }).click();
  await expect(page.getByLabel("Zeile 1 · Stunden (gespeichert)", { exact: true })).toHaveAttribute("readonly", "");
  await expect(page.getByLabel("Zeile 2 · Stunden", { exact: true })).toBeEditable();
});

test("403 without a CSRF cause needs attention after repeated attempts", async ({ page, context }) => {
  let posts = 0;
  await page.route("**/entries", route => { posts++; return route.fulfill({ status: 403, body: "Nur-Lese-Konto." }); });
  await context.setOffline(true);
  await page.getByRole("button", { name: "Buchung speichern", exact: true }).click();
  await expect.poll(async () => (await queue(page)).length).toBe(1);
  await context.setOffline(false);
  for (let attempt = 1; attempt <= 3; attempt++) {
    if (attempt > 1) await page.reload();
    await expect.poll(() => posts).toBe(attempt);
  }
  await expect.poll(async () => (await queue(page))[0]?.rejection?.status).toBe(403);
  await page.reload();
  await page.waitForTimeout(300);
  expect(posts).toBe(3); // now waits for a deliberate "Jetzt senden"
});

test("other owners and unstamped legacy items remain quarantined", async ({ page, context }) => {
  let posts = 0;
  await page.route("**/entries", route => { posts++; return route.fulfill({ status: 204, headers: { "X-Treckrr-Replay": "accepted" } }); });
  await context.setOffline(true);
  await page.getByRole("button", { name: "Buchung speichern", exact: true }).click();
  await expect.poll(async () => (await queue(page)).length).toBe(1);
  const item = (await queue(page))[0];
  await page.evaluate(async item => {
    const old = Date.now() - 31 * 24 * 60 * 60 * 1000;
    await new Promise<void>((resolve, reject) => {
      const request = indexedDB.open("treckrr-offline", 1);
      request.onsuccess = () => {
        const db = request.result;
        const tx = db.transaction("queue", "readwrite");
        tx.objectStore("queue").put({
          ...item, id: "foreign", user: "8", created: old, ownerSeen: old, quarantinedAt: old,
          rejection: { status: 422, message: "Private Fremdbuchung" },
        });
        tx.objectStore("queue").put({ ...item, id: "legacy", user: undefined });
        tx.oncomplete = () => { db.close(); resolve(); };
        tx.onerror = () => { db.close(); reject(tx.error); };
      };
      request.onerror = () => reject(request.error);
    });
  }, item);
  await page.locator("[data-offline-badge]").click();
  await expect(page.locator(".offlineq__row")).toHaveCount(1);
  await expect(page.locator("[data-offline-list]")).not.toContainText("Private Fremdbuchung");
  await context.setOffline(false);
  await expect.poll(() => posts).toBe(1);
  await page.reload();
  await expect.poll(async () => (await queue(page)).length).toBe(2);
  expect(posts).toBe(1);
  expect((await queue(page)).map(item => item.id).sort()).toEqual(["foreign", "legacy"]);
});

for (const status of [200, 202, 204, 401, 403, 500]) {
  test(`transient ${status} stays queued and retries automatically`, async ({ page, context }) => {
    let acknowledged = false;
    let posts = 0;
    await page.route("**/entries", route => {
      posts++;
      if (acknowledged) return route.fulfill({ status: 204, headers: { "X-Treckrr-Replay": "accepted" } });
      return route.fulfill({ status, contentType: "text/html", body: status === 200 ? "<title>Wartung</title>" : "" });
    });
    await context.setOffline(true);
    await page.getByRole("button", { name: "Buchung speichern", exact: true }).click();
    await expect.poll(async () => (await queue(page)).length).toBe(1);
    const original = (await queue(page))[0];
    await context.setOffline(false);
    await expect.poll(() => posts).toBe(1);
    const retained = (await queue(page))[0];
    expect(retained?.id).toBe(original.id);
    expect(retained.data).toEqual(original.data);
    expect(retained.rejection).toBeUndefined();
    acknowledged = true;
    await page.reload();
    await expect.poll(async () => (await queue(page)).length).toBe(0);
    expect(posts).toBe(2);
  });
}

for (const action of ["read", "delete"] as const) {
  test(`logout reports an aborted queue ${action} and keeps the booking`, async ({ page, context }) => {
    let logouts = 0;
    await page.route("**/logout", route => { logouts++; return route.fulfill({ contentType: "text/html", body: "Abgemeldet." }); });
    await context.setOffline(true);
    await page.getByRole("button", { name: "Buchung speichern", exact: true }).click();
    await expect.poll(async () => (await queue(page)).length).toBe(1);
    await expect(page.locator("[data-offline-badge]")).toBeVisible();
    await page.evaluate(action => {
      const prototype = IDBObjectStore.prototype;
      if (action === "delete") {
        const original = prototype.delete;
        prototype.delete = function (key) {
          prototype.delete = original;
          const result = original.call(this, key);
          this.transaction.abort();
          return result;
        };
      } else {
        const original = prototype.getAll;
        prototype.getAll = function (...args) {
          prototype.getAll = original;
          const result = original.apply(this, args);
          this.transaction.abort();
          return result;
        };
      }
    }, action);
    const warning = page.waitForEvent("dialog").then(async dialog => {
      const message = dialog.message();
      await dialog.dismiss();
      return message;
    });
    await page.getByRole("button", { name: "Abmelden", exact: true }).click();
    if (action === "delete") await page.getByRole("button", { name: "Sichern und löschen" }).click();
    expect(await warning).toContain("Trotzdem abmelden?");
    expect(logouts).toBe(0);
    expect(await queue(page)).toHaveLength(1);
  });
}

test("logout with unsent bookings asks first and can export and delete them", async ({ page, context }) => {
  let logouts = 0;
  await page.route("**/logout", route => { logouts++; return route.fulfill({ contentType: "text/html", body: "Abgemeldet." }); });
  await context.setOffline(true);
  await page.getByRole("button", { name: "Buchung speichern", exact: true }).click();
  await expect.poll(async () => (await queue(page)).length).toBe(1);
  await page.getByRole("button", { name: "Abmelden", exact: true }).click();
  const dialog = page.getByRole("dialog", { name: /noch nicht gesendet/ });
  await expect(dialog).toBeVisible();
  await dialog.getByRole("button", { name: "Abbrechen" }).click();
  await expect(page.locator("[data-offline-panel]")).toBeVisible();
  expect(logouts).toBe(0);
  await expect(page.getByRole("button", { name: "Abmelden", exact: true })).toBeEnabled();
  await page.locator("[data-offline-close]").click();
  await page.getByRole("button", { name: "Abmelden", exact: true }).click();
  const download = page.waitForEvent("download");
  await page.getByRole("button", { name: "Sichern und löschen" }).click();
  const backup = JSON.parse(readFileSync((await (await download).path())!, "utf8"));
  expect(backup.items).toHaveLength(1);
  await expect(page.locator("body")).toHaveText("Abgemeldet.");
  expect(logouts).toBe(1);
  expect(await queue(page)).toEqual([]);
});
