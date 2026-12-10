import { test, expect, type Page } from "@playwright/test";
import { start, stop, restart, baseUrl } from "./evcc";
import {
  expectModalVisible,
  expectModalHidden,
  LoadpointType,
  addDemoCharger,
  newLoadpoint,
} from "./utils";

test.use({ baseURL: baseUrl() });
test.describe.configure({ mode: "parallel" });

test.afterEach(async () => {
  await stop();
});

async function addTariff(page: Page, title: string, price: string, modalId = "loadpoint-modal") {
  const parent = page.getByTestId(modalId);
  const tariffModal = page.getByTestId("tariff-modal");

  await parent.getByRole("button", { name: "Add grid import tariff" }).click();
  await expectModalVisible(tariffModal);
  await tariffModal.getByLabel("Title").fill(title);
  await tariffModal.getByLabel("Price").fill(price);
  await tariffModal.getByRole("button", { name: "Validate & save" }).click();
  await expectModalHidden(tariffModal);
  await expectModalVisible(parent);
}

async function newCircuit(page: Page): Promise<void> {
  const circuitsModal = page.getByTestId("circuits-modal");
  const circuitModal = page.getByTestId("circuit-modal");

  await circuitsModal.getByRole("button", { name: "Add root circuit" }).click();
  await expectModalVisible(circuitModal);
  await circuitModal.getByLabel("Title").fill("Heat pump branch");
  await circuitModal
    .getByLabel("Circuit", { exact: true })
    .selectOption({ label: "Static circuit" });
  await circuitModal.getByLabel("Maximum power").fill("24000");
  await addTariff(page, "Heat pump tariff", "23", "circuit-modal");
}

test.describe("loadpoint tariff", async () => {
  test("create, share and delete with loadpoint", async ({ page }) => {
    await start();
    await page.goto("/#/config");

    const lpModal = page.getByTestId("loadpoint-modal");
    const tariffCard = page.getByTestId("tariff-loadpoint");

    // create from the heater's dialog, selected right away
    await newLoadpoint(page, "Heat pump", LoadpointType.Heating);
    await addDemoCharger(page, LoadpointType.Heating);
    await lpModal.getByRole("link", { name: "Advanced configuration" }).click();
    await addTariff(page, "Heat pump tariff", "23");
    await lpModal.getByRole("button", { name: "Save" }).click();
    await expectModalHidden(lpModal);

    await expect(tariffCard).toContainText("Heat pump tariff");
    await expect(tariffCard).toContainText(["Used by", "Heat pump"].join(""));

    // a second loadpoint picks the same tariff
    await newLoadpoint(page, "Garage", LoadpointType.Charging);
    await addDemoCharger(page, LoadpointType.Charging);
    await lpModal.getByRole("link", { name: "Advanced configuration" }).click();
    await lpModal
      .getByLabel("Grid import tariff")
      .selectOption({ label: "Heat pump tariff · 23.0 ct/kWh" });
    await lpModal.getByRole("button", { name: "Save" }).click();
    await expectModalHidden(lpModal);

    // referenced tariffs survive a restart
    await restart();
    await page.goto("/#/config");
    await expect(tariffCard).toContainText(["Used by", "Heat pump, Garage"].join(""));

    // deleting one loadpoint keeps the shared tariff, deleting the last removes it
    for (const [title, count] of [
      ["Heat pump", 1],
      ["Garage", 0],
    ] as const) {
      await page
        .getByTestId("loadpoint")
        .filter({ hasText: title })
        .getByRole("button", { name: "edit" })
        .click();
      await expectModalVisible(lpModal);
      await lpModal.getByRole("button", { name: "Delete" }).click();
      await expectModalHidden(lpModal);
      await expect(tariffCard).toHaveCount(count);
    }

    // cancel removes a created tariff
    await newLoadpoint(page, "Heat pump", LoadpointType.Heating);
    await addDemoCharger(page, LoadpointType.Heating);
    await lpModal.getByRole("link", { name: "Advanced configuration" }).click();
    await addTariff(page, "Heat pump tariff", "23");
    await lpModal.getByRole("button", { name: "Close" }).click();
    await expectModalHidden(lpModal);
    await expect(tariffCard).toHaveCount(0);
  });

  test("reopen after deleting the tariff", async ({ page }) => {
    await start();
    await page.goto("/#/config");

    const lpModal = page.getByTestId("loadpoint-modal");
    const tariffModal = page.getByTestId("tariff-modal");
    const tariffCard = page.getByTestId("tariff-loadpoint");
    const editLoadpoint = page.getByTestId("loadpoint").getByRole("button", { name: "edit" });

    await newLoadpoint(page, "Heat pump", LoadpointType.Heating);
    await addDemoCharger(page, LoadpointType.Heating);
    await lpModal.getByRole("link", { name: "Advanced configuration" }).click();
    await addTariff(page, "Heat pump tariff", "23");
    await lpModal.getByRole("button", { name: "Save" }).click();
    await expectModalHidden(lpModal);

    await editLoadpoint.click();
    await expectModalVisible(lpModal);
    await lpModal.getByRole("button", { name: "Close" }).click();
    await expectModalHidden(lpModal);

    await tariffCard.getByRole("button", { name: "edit" }).click();
    await expectModalVisible(tariffModal);
    await tariffModal.getByRole("button", { name: "Delete" }).click();
    await expectModalHidden(tariffModal);
    await expect(tariffCard).toHaveCount(0);

    await editLoadpoint.click();
    await expectModalVisible(lpModal);
    await expect(lpModal.getByRole("button", { name: "Add grid import tariff" })).toBeVisible();
    await lpModal.getByLabel("Title").fill("Boiler");
    await lpModal.getByRole("button", { name: "Save" }).click();
    await expectModalHidden(lpModal);
    await expect(page.getByTestId("loadpoint")).toContainText("Boiler");
  });

  test("edit next to yaml tariffs", async ({ page }) => {
    await start("config-with-tariffs.evcc.yaml");
    await page.goto("/#/config");

    const lpModal = page.getByTestId("loadpoint-modal");
    const tariffModal = page.getByTestId("tariff-modal");
    const tariffCard = page.getByTestId("tariff-loadpoint");

    await newLoadpoint(page, "Heat pump", LoadpointType.Heating);
    await addDemoCharger(page, LoadpointType.Heating);
    await lpModal.getByRole("link", { name: "Advanced configuration" }).click();
    await addTariff(page, "Heat pump tariff", "23");
    await lpModal.getByRole("button", { name: "Save" }).click();
    await expectModalHidden(lpModal);

    await expect(page.getByTestId("tariffs-legacy")).toBeVisible();
    await tariffCard.getByRole("button", { name: "edit" }).click();
    await expectModalVisible(tariffModal);
    await tariffModal.getByLabel("Price").fill("25");
    await tariffModal.getByRole("button", { name: "Validate & save" }).click();
    await expectModalHidden(tariffModal);
    await expect(tariffCard).toContainText("25");
  });

  test("circuit tariff", async ({ page }) => {
    await start();
    await page.goto("/#/config");

    const lpModal = page.getByTestId("loadpoint-modal");
    const circuitsModal = page.getByTestId("circuits-modal");
    const circuitModal = page.getByTestId("circuit-modal");
    const tariffCard = page.getByTestId("tariff-loadpoint");
    const inherited = lpModal.getByText(/Without an own tariff/);

    await page.getByTestId("circuits").getByRole("button", { name: "edit" }).click();
    await expectModalVisible(circuitsModal);

    // unsaved circuit takes its new tariff along
    await newCircuit(page);
    await circuitModal.getByRole("button", { name: "Close" }).click();
    await expectModalHidden(circuitModal);
    await expectModalVisible(circuitsModal);
    await expect(tariffCard).toHaveCount(0);

    // saved circuit keeps it
    await newCircuit(page);
    await circuitModal.getByRole("button", { name: "Save" }).click();
    await expectModalHidden(circuitModal);
    await circuitsModal.getByRole("button", { name: "Close" }).last().click();
    await expectModalHidden(circuitsModal);
    await expect(tariffCard).toContainText(["Used by", "Heat pump branch"].join(""));

    // a loadpoint in the circuit without own tariff inherits it
    await newLoadpoint(page, "Garage", LoadpointType.Charging);
    await addDemoCharger(page, LoadpointType.Charging);
    await lpModal.getByRole("link", { name: "Advanced configuration" }).click();
    await expect(inherited).toHaveCount(0);
    await lpModal
      .getByLabel("Circuit", { exact: true })
      .selectOption({ label: "Heat pump branch" });
    await expect(inherited).toHaveText(
      "Without an own tariff, Heat pump tariff · 23.0 ct/kWh from circuit Heat pump branch applies."
    );
    await lpModal.getByRole("button", { name: "Save" }).click();
    await expectModalHidden(lpModal);

    // referenced only by the circuit, it survives a restart
    await restart();
    await page.goto("/#/config");
    await expect(tariffCard).toContainText(["Used by", "Heat pump branch"].join(""));

    // deleting the circuit deletes its tariff
    await page.getByTestId("circuits").getByRole("button", { name: "edit" }).click();
    await expectModalVisible(circuitsModal);
    await circuitsModal.getByRole("button", { name: "edit" }).first().click();
    await expectModalVisible(circuitModal);
    await circuitModal.getByRole("button", { name: "Delete" }).click();
    await expectModalHidden(circuitModal);
    await expect(tariffCard).toHaveCount(0);
  });
});
