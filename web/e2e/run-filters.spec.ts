import { test, expect } from "@playwright/test";
import { mockAllAPIs } from "./helpers/api-mock";
import { RUNS } from "./fixtures/mock-data";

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

  test("applies inclusive custom minutes and averages filtered AI credits", async ({ page }) => {
    await mockAllAPIs(page);
    await page.goto("/");

    // run-001 (2.5 credits) is newest, run-002 (4.75 credits) one hour older,
    // run-003 (no credits) one day older.
    const [run1, run2] = RUNS;
    // datetime-local values are browser-local minutes, so format in the page.
    const localMinute = (timestamp: string, offsetMinutes = 0) =>
      page.evaluate(
        ([value, offset]) => {
          const date = new Date(new Date(value).getTime() + offset * 60_000);
          const pad = (part: number) => String(part).padStart(2, "0");
          return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())}T${pad(date.getHours())}:${pad(date.getMinutes())}`;
        },
        [timestamp, offsetMinutes] as const,
      );
    const row = (spec: string) => page.locator("tbody tr").filter({ hasText: spec });
    const avgCredits = page
      .locator("div.rounded-lg.border")
      .filter({ hasText: "Avg AI Credits" })
      .locator("p");

    await expect(avgCredits).toHaveText("3.25");

    await page.getByLabel("Filter by Date").click();
    await page.getByRole("radio", { name: "Custom range" }).check();
    await page.getByLabel("From", { exact: true }).fill(await localMinute(run2.timestamp));
    // To equal to run-001's minute still includes run-001.
    await page.getByLabel("To", { exact: true }).fill(await localMinute(run1.timestamp));
    await expect(page.getByText("2 of 3 runs")).toBeVisible();
    await expect(row("code-explainer")).toBeVisible();
    await expect(row("doc-writer")).toHaveCount(0);
    await expect(avgCredits).toHaveText("3.625");

    // Ending the range one minute earlier excludes run-001.
    await page.getByLabel("To", { exact: true }).fill(await localMinute(run1.timestamp, -1));
    await expect(page.getByText("1 of 3 runs")).toBeVisible();
    await expect(row("code-explainer")).toHaveCount(0);
    await expect(row("skill-checker")).toBeVisible();
    await expect(avgCredits).toHaveText("4.75");

    // Starting one minute after run-002 excludes it as well.
    await page.getByLabel("From", { exact: true }).fill(await localMinute(run2.timestamp, 1));
    await expect(page.getByText("0 of 3 runs")).toBeVisible();
  });
});
