import { test, expect, type APIRequestContext, type APIResponse, type Page } from "@playwright/test";

// Run with the populated CI fixture, before booking/invoice/session specs write
// to it. The latter deliberately void all bookings and close the billing year.
const USER = process.env.E2E_ADMIN_USER || "admin";
const PASS = process.env.E2E_ADMIN_PASS || "e2e-admin-password-123";

/** Signs into the seeded admin account within the supplied page's isolated browser context. */
async function login(page: Page) {
  await page.goto("/login");
  await page.locator('input[name="username"]').fill(USER);
  await page.locator('input[name="password"]').fill(PASS);
  await page.getByRole("button", { name: "Anmelden", exact: true }).click();
  await expect(page.locator(".appbar")).toBeVisible();
}

async function csrfFromPage(response: APIResponse) {
  expect(response.status()).toBe(200);
  const token = (await response.text()).match(/<meta name="csrf-token" content="([^"]+)"/)?.[1];
  if (!token) throw new Error("Missing CSRF token in fixture response");
  return token;
}

/**
 * Exercises keyboard revocation through the collapsed list and checks that other sessions survive.
 * Creates and cleans up its own auxiliary sessions without revoking sessions owned by other tests.
 */
test("collapsed sessions remain keyboard-accessible and revoke only the selected session", async ({ page, playwright, baseURL }) => {
  test.setTimeout(90_000);
  const sessions: { request: APIRequestContext; label: string }[] = [];
  const sessionGroup = Date.now();
  try {
    // Own every auxiliary session. Do not rely on sessions left by earlier specs
    // or use the global revoke-others action to clean up another test's session.
    for (let i = 0; i < 5; i++) {
      const label = `Treckrr disclosure regression ${sessionGroup}-${i}`;
      const request = await playwright.request.newContext({ baseURL, userAgent: label });
      sessions.push({ request, label });
      const csrf = await csrfFromPage(await request.get("/login"));
      const signedIn = await request.post("/login", {
        form: { username: USER, password: PASS, csrf_token: csrf }, maxRedirects: 0,
      });
      expect(signedIn.headers().location).toBe("/");
    }
    await login(page);
    await page.setViewportSize({ width: 390, height: 844 });
    await page.goto("/profile");
    const disclosure = page.locator(".session-disclosure");
    await expect(disclosure).toBeVisible();
    await expect(disclosure).not.toHaveAttribute("open", "");
    const selected = disclosure.locator(".list__row").filter({ hasText: sessions[0].label });
    await expect(selected).toBeHidden();
    const summary = disclosure.locator("summary");
    await summary.focus();
    await page.keyboard.press("Enter");
    await expect(selected).toBeVisible();

    const revoke = selected.getByRole("button", { name: "Beenden", exact: true });
    await revoke.focus();
    await expect(revoke).toBeFocused();
    await Promise.all([
      page.waitForResponse(response => response.url().endsWith("/account/sessions/revoke") && response.request().method() === "POST"),
      page.keyboard.press("Enter"),
    ]);
    await expect(page.locator(".appbar")).toBeVisible();
    await expect(page.getByText(sessions[0].label, { exact: false })).toHaveCount(0);
    const revoked = await sessions[0].request.get("/profile", { maxRedirects: 0 });
    expect(revoked.headers().location).toMatch(/^\/login(?:\?|$)/);
    for (const survivor of sessions.slice(1)) {
      expect((await survivor.request.get("/profile", { maxRedirects: 0 })).status()).toBe(200);
    }
  } finally {
    const cleanup = await Promise.allSettled(sessions.map(async ({ request }) => {
      try {
        const profile = await request.get("/profile", { maxRedirects: 0 });
        if (profile.status() === 200) {
          const logout = await request.post("/logout", {
            form: { csrf_token: await csrfFromPage(profile) }, maxRedirects: 0,
          });
          expect(logout.headers().location).toBe("/login");
        }
      } finally {
        await request.dispose();
      }
    }));
    for (const result of cleanup) if (result.status === "rejected") throw result.reason;
  }
});

/** Keeps browser recovery links usable while preserving the plain 404 contract for image requests. */
test("missing records offer recovery without changing image-client responses", async ({ page }) => {
  await login(page);
  const response = await page.goto("/neighbors/invalid?year=1");
  expect(response?.status()).toBe(404);
  await expect(page.getByRole("heading", { name: "Seite nicht gefunden" })).toBeVisible();
  await page.getByRole("link", { name: "Zur Übersicht", exact: true }).click();
  await expect(page.locator(".appbar")).toBeVisible();

  const image = await page.request.get("/entries/invalid/photos/1", {
    headers: { Accept: "image/avif,image/webp,*/*" },
  });
  expect(image.status()).toBe(404);
  expect(image.headers()["content-type"]).toContain("text/plain");
  expect(await image.text()).toBe("404 page not found\n");
});

/** Checks labeled native file selection and clearing without submitting or persisting an upload. */
test("booking photo selection has a usable label and preserves native input behavior", async ({ page }) => {
  await login(page);
  await page.goto("/entries/1/edit");
  const photo = page.getByLabel("Belege auswählen", { exact: false });
  await expect(photo).toHaveAttribute("type", "file");
  await expect(photo).toHaveAttribute("accept", /image/);
  await photo.setInputFiles({
    name: "regression-photo.png",
    mimeType: "image/png",
    buffer: Buffer.from("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO6Z3Y8AAAAASUVORK5CYII=", "base64"),
  });
  expect(await photo.evaluate((input: HTMLInputElement) => input.files?.[0]?.name)).toBe("regression-photo.png");
  await photo.setInputFiles([]);
  expect(await photo.evaluate((input: HTMLInputElement) => input.files?.length)).toBe(0);
  // This checks native file selection only. Image decoding and persistence are
  // covered by the server integration tests; no upload is made by this test.
});

/** Guards chart touch targets, page overflow, and keyboard navigation at 320px and 390px in both themes. */
test("chart links remain reachable at narrow mobile widths in both themes", async ({ page }) => {
  await login(page);
  for (const colorScheme of ["light", "dark"] as const) {
    await page.emulateMedia({ colorScheme });
    for (const width of [320, 390]) {
      await page.setViewportSize({ width, height: 844 });
      await page.goto("/stats?year=1");
      const labels = page.locator("a.barchart__label");
      expect(await labels.count()).toBeGreaterThan(0);
      expect(await labels.evaluateAll(nodes => nodes.every(node => node.getBoundingClientRect().height >= 43.5))).toBe(true);
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
      const first = labels.first();
      await first.focus();
      await expect(first).toBeFocused();
      const href = await first.getAttribute("href");
      await Promise.all([
        page.waitForURL(url => url.pathname + url.search === href),
        page.keyboard.press("Enter"),
      ]);
      await expect(page.locator(".appbar")).toBeVisible();
    }
  }
});

/** Verifies server-rendered authentication and profile navigation with browser scripting disabled. */
test("login, profile, and navigation remain usable without JavaScript", async ({ browser, baseURL }) => {
  const context = await browser.newContext({ baseURL, javaScriptEnabled: false });
  try {
    const page = await context.newPage();
    await login(page);
    await page.goto("/profile");
    await expect(page.getByRole("link", { name: "Passwort ändern", exact: true })).toBeVisible();
    const disclosure = page.locator(".session-disclosure");
    if (await disclosure.count()) {
      await disclosure.locator("summary").click();
      await expect(disclosure.locator(".list__row").first()).toBeVisible();
    }
    await page.getByRole("link", { name: "Passwort ändern", exact: true }).click();
    await expect(page).toHaveURL(/\/account\/password/);
  } finally {
    await context.close();
  }
});
