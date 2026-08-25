import { test, expect } from "@playwright/test";
import { mockAllAPIs } from "./helpers/api-mock";

test.describe("Run filters", () => {
  test("closes a filter when another opens or the user clicks away", async ({ page }) => {
    await mockAllAPIs(page);
    await page.goto("/");

    await expect(page.getByLabel("Filter by Task status")).toBeVisible();
    await expect(page.getByLabel("Filter by Outcome")).toHaveCount(0);

    await page.getByLabel("Filter by Skill").click();
    await expect(page.getByRole("checkbox", { name: "code-explainer" })).toBeVisible();

    await page.getByLabel("Filter by Model").click();
    await expect(page.getByRole("checkbox", { name: "code-explainer" })).not.toBeVisible();
    await expect(page.getByRole("checkbox", { name: "gpt-4o" })).toBeVisible();

    await page.getByRole("heading", { name: "Eval Runs" }).click();
    await expect(page.getByRole("checkbox", { name: "gpt-4o" })).not.toBeVisible();
  });

  test("composes optional multi-value facets and updates KPIs", async ({ page }) => {
    await mockAllAPIs(page);
    await page.goto("/");

    await expect(page.getByText("3 of 3 runs")).toBeVisible();

    await page.getByLabel("Filter by Skill").click();
    await page.getByRole("checkbox", { name: "code-explainer" }).check();
    await page.getByRole("checkbox", { name: "skill-checker" }).check();
    await expect(page.locator("tbody tr")).toHaveCount(2);
    await expect(page.getByText("2 of 3 runs")).toBeVisible();

    await page.getByLabel("Filter by Model").click();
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

    await page.getByLabel("Filter by Task status").click();
    await page.getByRole("checkbox", { name: "error", exact: true }).check();
    await expect(page.locator("tbody tr")).toHaveCount(1);
    await expect(page.getByText("1 of 3 runs")).toBeVisible();
  });

  test("filters the same run facets and custom dates on Trends", async ({ page }) => {
    await mockAllAPIs(page);
    await page.goto("/#/trends");

    await page.getByLabel("Filter by Engine").click();
    await page.getByRole("checkbox", { name: "copilot-cli" }).check();
    await expect(page.getByText("1 of 3 runs")).toBeVisible();

    await page.getByLabel("Filter by Date").click();
    await page.getByRole("radio", { name: "Custom range" }).check();
    await expect(page.getByLabel("From")).toHaveAttribute("type", "datetime-local");
    await expect(page.getByLabel("To", { exact: true })).toHaveAttribute("type", "datetime-local");
    await page.getByLabel("From").fill("2099-01-01T12:30");
    await expect(page.getByText("0 of 3 runs")).toBeVisible();
    await expect(page.getByText("No runs found.")).toBeVisible();
  });
});
