import { test, expect, Page } from "@playwright/test";
import { readFileSync } from "node:fs";
import path from "node:path";

const web = path.resolve(__dirname, "../../internal/web");

/** One neighbour row of the dashboard ledger with its sort values. */
function row(id: number, name: string, open: string, cost: string, paid: string, category: string): string {
  return `<div data-favorite-id="${id}" data-nb-item data-category="${category}" data-sort-name="${name}"
    data-sort-open="${open}" data-sort-cost="${cost}" data-sort-paid="${paid}">
    <span>${name}</span><button type="button" data-favorite-toggle aria-pressed="false"><span data-favorite-label>Merken</span></button></div>`;
}

/** The neighbour list tools and a payment form, as the templates render them. */
function fixture(): string {
  return `<!doctype html><html lang="de"><head><meta charset="utf-8"><meta name="csrf-token" content="fixture"><meta name="user-id" content="1"><title>Fixture</title></head><body>
  <main id="main">
    <h2 id="nachbarn">Nachbarn</h2><a href="#nachbarn" data-book>Buchen</a><a href="#main" data-skip>Zum Inhalt</a>
    <div class="listtools" data-list-state="nachbarn-7" data-list-anchors="nachbarn offene-zahlungen auszuzahlen">
      <input type="search" data-search="[data-nb-item]" aria-label="Nachbar suchen" data-search-empty="[data-nb-empty]" data-search-count="[data-nb-count]">
      <span data-nb-count></span><p data-nb-empty hidden>Kein Nachbar passt zur Suche.</p>
      <label><span>Zahlungsstand</span><select data-filter="[data-nb-item]" data-seg>
        <option value="">Alle</option><option value="open">Offen</option><option value="credit">Guthaben</option><option value="settled">Ausgeglichen</option></select></label>
      <label><span>Sortierung</span><select data-list-sort="[data-nb-item]">
        <option value="">Standard</option><option value="name">Name A–Z</option><option value="open">Offener Betrag</option><option value="cost">Leistungssaldo</option><option value="paid">Bezahlt</option></select></label>
    </div>
    <div data-favorite-list="neighbors">
      ${row(1, "Moser", "86.40", "86.40", "0.00", "open")}
      ${row(2, "Ämter", "360.00", "360.00", "0.00", "open")}
      ${row(3, "Gruber", "-12.00", "500.00", "512.00", "credit")}
      ${row(4, "Zeller", "0.00", "900.00", "900.00", "settled")}
    </div>
    <form method="post" action="/neighbors/1/payments" data-payment-form data-payment-balance="227.55">
      <label>Betrag<input type="number" step="0.01" name="amount" data-payment-amount></label>
      <label>Skonto %<input type="number" step="0.1" name="skonto"></label>
      <div data-payment-preview role="status" hidden></div>
    </form>
  </main>
  <script src="/static/js/app.js" defer></script><script src="/static/js/favorites.js" defer></script>
  </body></html>`;
}

/** Serves the fixture and the real scripts from a synthetic origin, so sessionStorage works. */
async function open(page: Page) {
  page.on("pageerror", error => { throw error; });
  await page.route("**/*", route => {
    const pathname = new URL(route.request().url()).pathname;
    if (pathname === "/fixture") return route.fulfill({ contentType: "text/html", body: fixture() });
    if (pathname.startsWith("/static/js/")) {
      return route.fulfill({ contentType: "application/javascript", body: readFileSync(path.join(web, pathname), "utf8") });
    }
    if (pathname === "/account/favorites") return route.fulfill({ json: { enabled: false } });
    return route.fulfill({ status: 404 });
  });
  await page.goto("http://list-tools.test/fixture");
}

/** Names of the visible rows in document order. */
async function names(page: Page): Promise<string[]> {
  return page.locator("[data-nb-item]").evaluateAll(rows =>
    rows.filter(r => (r as HTMLElement).style.display !== "none").map(r => r.getAttribute("data-sort-name")!));
}

test("the neighbour list sorts by name and by amounts and returns to the server order", async ({ page }) => {
  await open(page);
  const sort = page.getByLabel("Sortierung");
  expect(await names(page)).toEqual(["Moser", "Ämter", "Gruber", "Zeller"]);
  await sort.selectOption("name");
  expect(await names(page)).toEqual(["Ämter", "Gruber", "Moser", "Zeller"]);
  await sort.selectOption("open");
  expect(await names(page)).toEqual(["Ämter", "Moser", "Zeller", "Gruber"]);
  await sort.selectOption("cost");
  expect(await names(page)).toEqual(["Zeller", "Gruber", "Ämter", "Moser"]);
  await sort.selectOption("paid");
  expect(await names(page)).toEqual(["Zeller", "Gruber", "Moser", "Ämter"]);
  await sort.selectOption("");
  expect(await names(page)).toEqual(["Moser", "Ämter", "Gruber", "Zeller"]);
});

test("a favourite stays on top of every order", async ({ page }) => {
  await open(page);
  await page.locator('[data-favorite-id="1"] [data-favorite-toggle]').click();
  await expect(page.locator('[data-favorite-id="1"] [data-favorite-toggle]')).toHaveAttribute("aria-pressed", "true");
  await page.getByLabel("Sortierung").selectOption("name");
  expect(await names(page)).toEqual(["Moser", "Ämter", "Gruber", "Zeller"]);
  await page.getByLabel("Sortierung").selectOption("cost");
  expect(await names(page)).toEqual(["Moser", "Zeller", "Gruber", "Ämter"]);
  // Dropping the favourite puts the row back into the chosen order.
  await page.getByLabel("Sortierung").selectOption("name");
  await page.locator('[data-favorite-id="4"] [data-favorite-toggle]').click();
  expect(await names(page)).toEqual(["Moser", "Zeller", "Ämter", "Gruber"]);
  await page.locator('[data-favorite-id="4"] [data-favorite-toggle]').click();
  await page.locator('[data-favorite-id="1"] [data-favorite-toggle]').click();
  expect(await names(page)).toEqual(["Ämter", "Gruber", "Moser", "Zeller"]);
});

test("search, payment state and order survive a reload in the same tab", async ({ page }) => {
  await open(page);
  await page.getByLabel("Nachbar suchen").fill("e");
  await page.locator("select[data-filter]").selectOption("open");
  await page.getByLabel("Sortierung").selectOption("name");
  expect(await names(page)).toEqual(["Ämter", "Moser"]);

  await page.reload();
  await expect(page.getByLabel("Nachbar suchen")).toHaveValue("e");
  await expect(page.locator("select[data-filter]")).toHaveValue("open");
  await expect(page.getByLabel("Sortierung")).toHaveValue("name");
  expect(await names(page)).toEqual(["Ämter", "Moser"]);
  // The plates that mirror the select follow the restored value.
  await expect(page.getByRole("radio", { name: "Offen", exact: true })).toHaveAttribute("aria-checked", "true");
  // The state is kept per year.
  expect(await page.evaluate(() => Object.keys(sessionStorage).filter(key => key.startsWith("treckrr-list:")))).toEqual(["treckrr-list:1:nachbarn-7"]);
  // A hash that does not target the list changes nothing.
  await page.locator("[data-skip]").click();
  await expect(page.getByLabel("Nachbar suchen")).toHaveValue("e");
});

test("a link that targets rows starts from the unfiltered list", async ({ page }) => {
  await open(page);
  await page.getByLabel("Nachbar suchen").fill("Moser");
  await page.getByLabel("Sortierung").selectOption("name");
  // Leave the document first: a hash on the same URL would not reload it.
  await page.goto("about:blank");
  await page.goto("http://list-tools.test/fixture#offene-zahlungen");
  await expect(page.getByLabel("Nachbar suchen")).toHaveValue("");
  expect(await names(page)).toEqual(["Moser", "Ämter", "Gruber", "Zeller"]);

  // Same-document link, also when the hash is already the current one.
  for (let round = 0; round < 2; round++) {
    await page.getByLabel("Nachbar suchen").fill("nobody");
    await page.locator("select[data-filter]").selectOption("credit");
    expect(await names(page)).toEqual([]);
    await page.locator("[data-book]").click();
    await expect(page.getByLabel("Nachbar suchen")).toHaveValue("");
    await expect(page.locator("select[data-filter]")).toHaveValue("");
    expect(await names(page)).toEqual(["Moser", "Ämter", "Gruber", "Zeller"]);
  }
  // The fresh start is what a later plain visit restores.
  await page.goto("about:blank");
  await page.goto("http://list-tools.test/fixture");
  await expect(page.getByLabel("Nachbar suchen")).toHaveValue("");
});

test("list state belongs to the signed-in account", async ({ page }) => {
  await open(page);
  await page.getByLabel("Nachbar suchen").fill("Moser");
  await page.route("**/fixture", route => route.fulfill({ contentType: "text/html", body: fixture().replace('name="user-id" content="1"', 'name="user-id" content="2"') }));
  await page.reload();
  await expect(page.getByLabel("Nachbar suchen")).toHaveValue("");
  expect(await names(page)).toEqual(["Moser", "Ämter", "Gruber", "Zeller"]);
});

test("the payment preview shows the account before and after the entered amount", async ({ page }) => {
  await open(page);
  const amount = page.locator("[data-payment-amount]");
  const preview = page.locator("[data-payment-preview]");
  await expect(preview).toBeHidden();
  await amount.fill("100");
  await expect(preview).toBeVisible();
  await expect(preview).toContainText("Konto bisher");
  await expect(preview).toContainText("offen 227,55");
  await expect(preview).toContainText("offen 127,55");
  await amount.fill("227.55");
  await expect(preview).toContainText("ausgeglichen");
  await amount.fill("300");
  await expect(preview).toContainText("Guthaben 72,45");
  await expect(preview).toContainText("übersteigt den offenen Betrag um 72,45");
  await expect(preview).not.toContainText("Skonto");
  await page.getByLabel("Skonto %").fill("2");
  await expect(preview).toContainText("Skonto ist hier nicht eingerechnet");
  await amount.fill("");
  await expect(preview).toBeHidden();
});
