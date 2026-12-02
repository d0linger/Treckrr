import { expect, test, type Page } from "@playwright/test";

const USER = process.env.E2E_ADMIN_USER || "admin";
const PASS = process.env.E2E_ADMIN_PASS || "e2e-admin-password-123";

/** Signs into the disposable fixture and waits for the authenticated app shell. */
async function login(page: Page) {
  await page.goto("/login");
  await page.getByLabel("Benutzername").fill(USER);
  await page.locator('input[name="password"]').fill(PASS);
  await page.getByRole("button", { name: "Anmelden", exact: true }).click();
  await expect(page.locator(".appbar")).toBeVisible();
}

// The plates, tiles and stepper are presentation on top of the original form
// controls. These tests pin that contract: every choice lands in the control the
// server, the drafts and the offline queue read, and nothing is saved here.

test("booking kind plates mirror the select in both directions", async ({ page }) => {
  await login(page);
  await page.goto("/neighbors/1?year=1&view=booking");
  const form = page.locator("[data-entry-form]");
  const select = form.locator('[name="booking_kind"]');
  const plates = form.getByRole("radiogroup", { name: "Was wird verrechnet?" });

  await expect(plates.getByRole("radio")).toHaveText(["Maschine", "Arbeitszeit", "Menge", "Pauschale"]);
  await expect(select).toHaveAttribute("aria-hidden", "true");
  await expect(select).toHaveAttribute("tabindex", "-1");

  await plates.getByRole("radio", { name: "Menge" }).click();
  await expect(select).toHaveValue("quantity");
  await expect(form.locator('[data-booking-panel="quantity:out quantity:in"]')).toBeVisible();
  await expect(form.locator("[data-rate-preview]")).toBeHidden();

  // A value set by a script or a restored draft reaches the plates as well.
  await select.selectOption("fixed");
  await expect(plates.getByRole("radio", { name: "Pauschale" })).toHaveAttribute("aria-checked", "true");
  await expect(plates.getByRole("radio", { name: "Menge" })).toHaveAttribute("aria-checked", "false");

  // Arrow keys move the choice like a native radio group and keep focus on it.
  await plates.getByRole("radio", { name: "Pauschale" }).focus();
  await page.keyboard.press("ArrowLeft");
  await expect(select).toHaveValue("quantity");
  await expect(plates.getByRole("radio", { name: "Menge" })).toBeFocused();
  await page.keyboard.press("ArrowRight");
  await page.keyboard.press("ArrowRight");
  await expect(select).toHaveValue("equipment");
  await expect(plates.getByRole("radio", { name: "Maschine" })).toBeFocused();
  await expect(plates.locator('[tabindex="0"]')).toHaveCount(1);
});

test("rate plate, hour stepper and save bar follow the original fields", async ({ page }) => {
  await login(page);
  await page.goto("/neighbors/1?year=1&view=booking");
  const form = page.locator("[data-entry-form]");
  await form.locator('[name="mode"]').selectOption("manual");
  await form.locator("[data-tractor-select]").selectOption({ index: 1 });
  await form.locator("[data-load-select]").selectOption({ index: 1 });
  await form.locator("[data-machine]").first().check();

  // The plate lists the parts the rate is made of; the rate itself is unchanged.
  const lines = form.locator("[data-rate-lines] .plate__row");
  await expect(lines).toHaveCount(2);
  await expect(lines.nth(0)).toContainText(/\d+ PS × \d+,\d{2} €/);
  await expect(lines.nth(1)).toContainText(/AB × \d+,\d{2} €/);
  const rate = (await form.locator("[data-rate]").innerText()).replace(/\s*\/\s*h$/, "");
  expect(rate).toMatch(/^\d+,\d{2}\s€$/);

  const hours = form.locator("[data-hours]");
  const plus = form.getByRole("button", { name: "Viertelstunde mehr" });
  const minus = form.getByRole("button", { name: "Viertelstunde weniger" });
  for (let i = 0; i < 5; i++) await plus.click();
  await minus.click();
  await expect(hours).toHaveValue("1");
  await expect(form.locator("[data-cost]")).toHaveText(rate);
  await expect(form.locator("[data-save-total]")).toHaveText(await form.locator(".booking-preview__total strong").innerText());
  for (let i = 0; i < 6; i++) await minus.click();
  await expect(hours).toHaveValue("");
  await expect(form.locator("[data-save-total]")).toHaveText("–");

  // Phones: amount and save action stay reachable above the tab bar.
  await page.setViewportSize({ width: 390, height: 844 });
  await page.evaluate(() => window.scrollTo(0, 0));
  const bar = (await form.locator(".savebar").boundingBox())!;
  const tabs = (await page.locator(".tabbar").boundingBox())!;
  expect(bar.y + bar.height).toBeLessThanOrEqual(tabs.y + 1);
  expect(bar.y).toBeGreaterThan(200);
  const save = (await form.getByRole("button", { name: "Buchung speichern", exact: true }).boundingBox())!;
  expect(save.height).toBeGreaterThanOrEqual(43.5);
  for (const selector of [".seg__item", ".stepper__btn"]) {
    const heights = await form.locator(`${selector}:visible`).evaluateAll((nodes) => nodes.map((n) => n.getBoundingClientRect().height));
    expect(heights.every((h) => h >= 43.5), `${selector} touch targets`).toBe(true);
  }
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true);
});

test("Gespann tiles set the select and show the rate", async ({ page }) => {
  await login(page);
  // The fixture has no fixed rig. Add one to the pricing answer and to the
  // select on this page only, so no catalogue data is written.
  await page.route("**/api/base/*/pricing", async (route) => {
    const response = await route.fetch();
    const pricing = await response.json();
    pricing.gespanne = [{ id: 901, tractor: pricing.tractors[0].id, load: pricing.loads[0].id, machines: [pricing.machines[0].id] }];
    await route.fulfill({ response, json: pricing });
  });
  await page.goto("/neighbors/1?year=1&view=booking");
  const form = page.locator("[data-entry-form]");
  const select = form.locator('[name="gespann_id"]');
  await select.evaluate((node: HTMLSelectElement) => node.add(new Option("Fixture-Gespann", "901")));

  const tile = form.getByRole("radiogroup", { name: "Gespann" }).getByRole("radio", { name: /Fixture-Gespann/ });
  await expect(tile).toBeVisible();
  await expect(tile).toContainText(/\d+,\d{2}\s€\/h/);
  await expect(select).toHaveAttribute("aria-hidden", "true");
  await tile.click();
  await expect(select).toHaveValue("901");
  await expect(tile).toHaveAttribute("aria-checked", "true");
  await expect(form.locator("[data-rate-title]")).toHaveText("Fixture-Gespann");
  await expect(form.locator("[data-rate-lines] .plate__row")).toHaveCount(2);
  const tileRate = (await tile.locator(".tile__rate").innerText()).replace("/h", "").trim();
  expect((await form.locator("[data-rate]").innerText()).replace(/\s*\/\s*h$/, "")).toBe(tileRate);

  // The select is hidden from assistive technology, so the tiles carry its
  // required state, and drop it when the rig is not part of the booking.
  const tiles = form.locator("[data-gespann-tiles]");
  await expect(tiles).toHaveAttribute("aria-required", "true");
  await form.locator('[name="mode"]').selectOption("manual");
  await expect(tiles).not.toHaveAttribute("aria-required", /.*/);
  await form.locator('[name="mode"]').selectOption("gespann");
  await expect(tiles).toHaveAttribute("aria-required", "true");
});

test("dashboard ledger keeps filter, labels and totals", async ({ page }) => {
  await login(page);
  const ledger = page.locator(".nb-ledger");
  const rows = ledger.locator("[data-nb-item]");
  await expect(rows.first()).toBeVisible();
  const total = await rows.count();

  // Desktop: one uppercase column head row, figures right-aligned beneath it.
  const head = ledger.locator(".nb-ledger__head");
  await expect(head).toBeVisible();
  const headBox = (await head.locator("span").nth(1).boundingBox())!;
  const valueBox = (await rows.first().locator(".neighbor-account-card__total .list__value").boundingBox())!;
  expect(Math.abs(headBox.x + headBox.width - (valueBox.x + valueBox.width))).toBeLessThan(2);
  await expect(ledger.locator(".nb-ledger__foot")).toContainText(/Alle Nachbarn \d{4}/);

  // The filter plates drive the original select and its row filter.
  const filter = page.getByRole("radiogroup", { name: "Zahlungsstand" });
  const source = page.locator("select[data-filter]");
  await filter.getByRole("radio", { name: "Guthaben" }).click();
  await expect(source).toHaveValue("credit");
  expect(await ledger.locator("[data-nb-item]:visible").count()).toBeLessThanOrEqual(total);
  await filter.getByRole("radio", { name: "Alle" }).click();
  await expect(ledger.locator("[data-nb-item]:visible")).toHaveCount(total);

  // Phones: no column heads, so every row carries its own labels.
  await page.setViewportSize({ width: 390, height: 844 });
  await expect(head).toBeHidden();
  await expect(rows.first().getByText("Leistungssaldo", { exact: true })).toBeVisible();
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true);
});

test("years, neighbours and rate tables show their figures", async ({ page }) => {
  await login(page);

  // Years: each row carries the totals the dashboard shows for that year.
  await page.goto("/years");
  const figures = page.locator(".year-row").first().locator(".year-row__figures");
  await expect(figures.locator("dt")).toHaveText(["Leistungssaldo", "Offen", "Nachbarn"]);
  await expect(figures.locator("dd").nth(0)).toHaveText(/\d+,\d{2}\s€/);
  await expect(figures.locator("dd").nth(2)).toHaveText(/^\d+$/);

  // Neighbours: address and e-mail are part of the row, under column heads on wide screens.
  await page.goto("/neighbors");
  // Other specs add neighbours to the shared fixture, so each row is checked
  // against its own stored master data instead of a fixed name.
  const row = page.locator(".neighbor-row").first();
  await expect(page.locator(".neighbor-list__head")).toBeVisible();
  const address = (await row.locator('textarea[name="address"]').inputValue()).split(/\r?\n/)[0].trim();
  await expect(row.locator(".neighbor-row__addr")).toContainText(address || "Keine Anschrift");
  const email = (await row.locator('input[name="email"]').inputValue()).trim();
  await expect(row.locator(".neighbor-row__mail")).toContainText(email || "Keine E-Mail");
  await expect(row.getByText("Stammdaten & Verlauf")).toBeVisible();

  // Rate tables: one rate per load level for a tractor, and width x cost for a machine.
  await page.goto("/prices?base=1");
  const tractors = page.getByRole("region", { name: "Traktoren und ihre Stundensätze" });
  const loads = (await tractors.locator("thead th").count()) - 2;
  expect(loads).toBeGreaterThan(0);
  const tractor = tractors.locator("tbody tr").first();
  await expect(tractor.locator("th")).not.toBeEmpty();
  await expect(tractor.locator("td")).toHaveCount(loads + 1);
  // The machine rate shown is working width x cost per AB-hour of the same row.
  const machine = page.getByRole("region", { name: "Maschinen und ihre Stundensätze" }).locator("tbody tr[data-catalog-machine]").first();
  const figure = async (index: number) => Number((await machine.locator("td").nth(index).innerText()).replace(/[^0-9,]/g, "").replace(",", "."));
  const width = await figure(1), cost = await figure(2), rate = await figure(3);
  expect(width).toBeGreaterThan(0);
  expect(rate).toBeCloseTo(width * cost, 2);

  // Phones: the same pages stay within the viewport.
  await page.setViewportSize({ width: 390, height: 844 });
  for (const path of ["/prices?base=1", "/neighbors", "/years"]) {
    await page.goto(path);
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth), `${path} fits`).toBe(true);
  }
  await expect(page.locator(".year-row__figures").first()).toBeVisible();
  await page.goto("/neighbors");
  await expect(page.locator(".neighbor-list__head")).toBeHidden();
  await expect(page.locator(".neighbor-row__addr").first()).toBeVisible();
});
