import { expect, test } from "@playwright/test";

test("worker upgrade preserves foreign caches and uses only its own offline shell", async ({ page, context }) => {
  // A document without the automatic worker registration lets us seed the origin first.
  await page.goto("/livez");
  const names = await page.evaluate(async () => {
    const cache = await caches.open("other-app");
    await cache.put("/foreign-page", new Response("foreign private page"));
    await cache.put("/offline", new Response("foreign private shell"));
    await caches.open("treckrr-deadbeef01");
    await navigator.serviceWorker.register("/sw.js");
    await navigator.serviceWorker.ready;
    if (!navigator.serviceWorker.controller) {
      await new Promise<void>(resolve => navigator.serviceWorker.addEventListener("controllerchange", () => resolve(), { once: true }));
    }
    return caches.keys();
  });
  expect(names).toContain("other-app");
  expect(names).not.toContain("treckrr-deadbeef01");
  await context.setOffline(true);
  await page.goto("/foreign-page");
  await expect(page.locator("body")).toContainText("Keine Verbindung");
  await expect(page.locator("body")).not.toContainText("foreign private");
});
