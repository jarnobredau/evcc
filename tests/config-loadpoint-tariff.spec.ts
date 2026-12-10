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

async function addTariff(
  page: Page,
  title: string,
  price: string,
  modalId = "loadpoint-modal"
): Promise<void> {
  const lpModal = page.getByTestId(modalId);
  const tariffModal = page.getByTestId("tariff-modal");

  await lpModal.getByRole("button", { name: "Add grid import tariff" }).click();
  await expectModalVisible(tariffModal);
  await expect(
    tariffModal.getByRole("heading", { name: "Add Separate Grid Import Tariff" })
  ).toBeVisible();
  await tariffModal.getByLabel("Title").fill(title);
  await tariffModal.getByLabel("Price").fill(price);
  await tariffModal.getByRole("button", { name: "Validate & save" }).click();
  await expectModalHidden(tariffModal);
  await expectModalVisible(lpModal);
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
    await expect(lpModal.getByLabel("Grid import tariff")).toHaveValue(/^db:\d+$/);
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
    for (const title of ["Heat pump", "Garage"]) {
      await page
        .getByTestId("loadpoint")
        .filter({ hasText: title })
        .getByRole("button", { name: "edit" })
        .click();
      await expectModalVisible(lpModal);
      await lpModal.getByRole("button", { name: "Delete" }).click();
      await expectModalHidden(lpModal);
    }
    await expect(tariffCard).toHaveCount(0);
  });

  test("cancel removes created tariff", async ({ page }) => {
    await start();
    await page.goto("/#/config");

    const lpModal = page.getByTestId("loadpoint-modal");

    await newLoadpoint(page, "Heat pump", LoadpointType.Heating);
    await addDemoCharger(page, LoadpointType.Heating);
    await lpModal.getByRole("link", { name: "Advanced configuration" }).click();
    await addTariff(page, "Heat pump tariff", "23");
    await lpModal.getByRole("button", { name: "Close" }).click();
    await expectModalHidden(lpModal);

    await expect(page.getByTestId("tariff-loadpoint")).toHaveCount(0);
  });

  test("inherit from circuit", async ({ page }) => {
    await start();
    await page.goto("/#/config");

    const lpModal = page.getByTestId("loadpoint-modal");
    const circuitsModal = page.getByTestId("circuits-modal");
    const circuitModal = page.getByTestId("circuit-modal");
    const tariffCard = page.getByTestId("tariff-loadpoint");
    const inherited = lpModal.getByTestId("loadpoint-tariff-inherited");

    // the heat pump brings the tariff
    await newLoadpoint(page, "Heat pump", LoadpointType.Heating);
    await addDemoCharger(page, LoadpointType.Heating);
    await lpModal.getByRole("link", { name: "Advanced configuration" }).click();
    await addTariff(page, "Heat pump tariff", "23");
    await lpModal.getByRole("button", { name: "Save" }).click();
    await expectModalHidden(lpModal);

    // a circuit uses it for its loadpoints
    await page.getByTestId("circuits").getByRole("button", { name: "edit" }).click();
    await expectModalVisible(circuitsModal);
    await circuitsModal.getByRole("button", { name: "Add root circuit" }).click();
    await expectModalVisible(circuitModal);
    await circuitModal.getByLabel("Title").fill("Heat pump branch");
    await circuitModal
      .getByLabel("Circuit", { exact: true })
      .selectOption({ label: "Static circuit" });
    await circuitModal.getByLabel("Maximum power").fill("24000");
    await circuitModal
      .getByLabel("Grid import tariff")
      .selectOption({ label: "Heat pump tariff · 23.0 ct/kWh" });
    await circuitModal.getByRole("button", { name: "Save" }).click();
    await expectModalHidden(circuitModal);
    await circuitsModal.getByRole("button", { name: "Close" }).last().click();
    await expectModalHidden(circuitsModal);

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

    // the circuit keeps the tariff when the heat pump goes
    await expect(tariffCard).toContainText(["Used by", "Heat pump, Heat pump branch"].join(""));
    await page
      .getByTestId("loadpoint")
      .filter({ hasText: "Heat pump" })
      .getByRole("button", { name: "edit" })
      .click();
    await expectModalVisible(lpModal);
    await lpModal.getByRole("button", { name: "Delete" }).click();
    await expectModalHidden(lpModal);

    await restart();
    await page.goto("/#/config");
    await expect(tariffCard).toContainText(["Used by", "Heat pump branch"].join(""));
  });

  test("own tariff of a circuit", async ({ page }) => {
    await start();
    await page.goto("/#/config");

    const circuitsModal = page.getByTestId("circuits-modal");
    const circuitModal = page.getByTestId("circuit-modal");
    const tariffCard = page.getByTestId("tariff-loadpoint");

    const newCircuit = async (button: string) => {
      await circuitsModal.getByRole("button", { name: button }).click();
      await expectModalVisible(circuitModal);
      await circuitModal.getByLabel("Title").fill("Heat pump branch");
      await circuitModal
        .getByLabel("Circuit", { exact: true })
        .selectOption({ label: "Static circuit" });
      await circuitModal.getByLabel("Maximum power").fill("24000");
      await addTariff(page, "Heat pump tariff", "23", "circuit-modal");
    };

    await page.getByTestId("circuits").getByRole("button", { name: "edit" }).click();
    await expectModalVisible(circuitsModal);

    // unsaved circuit takes its new tariff along
    await newCircuit("Add root circuit");
    await circuitModal.getByRole("button", { name: "Close" }).click();
    await expectModalHidden(circuitModal);
    await expectModalVisible(circuitsModal);
    await expect(tariffCard).toHaveCount(0);

    // saved circuit keeps it
    await newCircuit("Add root circuit");
    await expect(circuitModal.getByLabel("Grid import tariff")).not.toHaveValue("");
    await circuitModal.getByRole("button", { name: "Save" }).click();
    await expectModalHidden(circuitModal);
    await circuitsModal.getByRole("button", { name: "Close" }).last().click();
    await expectModalHidden(circuitsModal);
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
