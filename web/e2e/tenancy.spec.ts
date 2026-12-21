import { expect, test } from "@playwright/test";

test("tenant key binds browser views and revocation ends the session", async ({
  page,
}) => {
  const fixture = (await (
    await page.request.get("/__test/fixture")
  ).json()) as Record<string, string>;
  await page.goto("/dashboard/");
  await page.getByLabel("Management token").fill(fixture.m5_key);
  await page.getByRole("button", { name: "Open console" }).click();
  await expect(page.getByTestId("tenant-scope")).toHaveText("M5 tenant");
  await expect(page.getByText("Tenant-only endpoint")).toBeVisible();
  await expect(page.getByText("Billing hooks")).toHaveCount(0);
  await page.screenshot({ path: "../docs/images/dashboard-m5.png" });
  const foreign = await page.request.get(
    `/dashboard/api/events/${fixture.delivered}`,
  );
  expect(foreign.status()).toBe(404);
  const session = await (
    await page.request.get("/dashboard/api/session")
  ).json();
  expect(JSON.stringify(session)).not.toContain(fixture.m5_key);
  const revoked = await page.request.delete(
    `/v1/api-keys/${fixture.m5_key_id}`,
    { headers: { Authorization: `Bearer ${fixture.m5_key}` } },
  );
  expect(revoked.status()).toBe(204);
  await page.reload();
  await expect(page.getByLabel("Management token")).toBeVisible();
  expect(await page.evaluate(() => Object.keys(localStorage))).toEqual([]);
  expect(await page.evaluate(() => Object.keys(sessionStorage))).toEqual([]);
});
