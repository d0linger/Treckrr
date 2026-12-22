import { test, expect } from "@playwright/test";
import { readFileSync } from "node:fs";
import path from "node:path";

const script = readFileSync(path.resolve(__dirname, "../../internal/web/static/js/recovery.js"), "utf8");

/** The codes are shown only once, so a failed copy must not look like a success. */
for (const { name, copies } of [{ name: "succeeds", copies: true }, { name: "fails", copies: false }]) {
  for (const clipboard of [true, false]) {
    test(`copying recovery codes ${name} ${clipboard ? "with" : "without"} the clipboard API`, async ({ page }) => {
      await page.setContent('<button data-copy-codes>Kopieren</button><div data-codes><code>aaaa</code><code>bbbb</code></div>');
      await page.evaluate(({ copies, clipboard }) => {
        Object.defineProperty(navigator, "clipboard", { configurable: true, value: clipboard
          ? { writeText: () => copies ? Promise.resolve() : Promise.reject(new Error("denied")) } : undefined });
        document.execCommand = () => copies;
      }, { copies, clipboard });
      await page.addScriptTag({ content: script });
      const button = page.locator("[data-copy-codes]");
      await button.click();
      await expect(button).toHaveText(copies ? "Kopiert ✓" : /^Kopieren fehlgeschlagen/);
      await button.click(); // a second click must not keep the message as the label
      await expect(button).toHaveText("Kopieren", { timeout: 8000 });
    });
  }
}
