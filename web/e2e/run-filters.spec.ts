import { test, expect } from "@playwright/test";
import { mockAllAPIs } from "./helpers/api-mock";

test.describe("Run filters", () => {
  test("composes optional multi-value facets and updates KPIs", async ({ page }) => {
    await mockAllAPIs(page);
    await page.goto("/");

    await expect(page.getByText("3 of 3 runs")).toBeVisible();

    await page.locator("summary").filter({ hasText: /^Skill/ }).click();
    await page.getByRole("checkbox", { name: "code-explainer" }).check();
    await page.getByRole("checkbox", { name: "skill-checker" }).check();
    await expect(page.locator("tbody tr")).toHaveCount(2);
    await expect(page.getByText("2 of 3 runs")).toBeVisible();

    await page.locator("summary").filter({ hasText: /^Model/ }).click();
    await page.getByRole("checkbox", { name: "gpt-4o" }).check();
    await expect(page.locator("tbody tr")).toHaveCount(1);
    await expect(page.getByText("1 of 3 runs")).toBeVisible();

    const cards = page.locator("div.grid").first();
    const totalRunsCard = cards
      .locator("div")
      .filter({ hasText: /^Total Runs$/ })
      .locator("..");
    await expect(totalRunsCard).toContainText("1");

    await page.getByRole("button", { name: "Clear filters" }).click();
    await expect(page.locator("tbody tr")).toHaveCount(3);
  });

  test("filters the same run facets and custom dates on Trends", async ({ page }) => {
    await mockAllAPIs(page);
    await page.goto("/#/trends");

    await page.locator("summary").filter({ hasText: /^Engine/ }).click();
    await page.getByRole("checkbox", { name: "copilot-cli" }).check();
    await expect(page.getByText("1 of 3 runs")).toBeVisible();

    await page.getByLabel("Period").selectOption("custom");
    await page.getByLabel("From").fill("2099-01-01");
    await expect(page.getByText("0 of 3 runs")).toBeVisible();
    await expect(page.getByText("No runs found.")).toBeVisible();
  });
});
