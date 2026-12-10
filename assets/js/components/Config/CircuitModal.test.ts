import { describe, expect, it } from "vite-plus/test";
import CircuitModal from "./CircuitModal.vue";
import { ConfigType } from "@/types/evcc";
import type { ApiData } from "./DeviceModal";

const transform = (data: ApiData) => {
  const ctx = { savedTariff: "" };
  const res = (CircuitModal as any).methods.transformApiData.call(ctx, data) as ApiData;
  return { res, savedTariff: ctx.savedTariff };
};

describe("transformApiData", () => {
  it("sends the selected tariff of a template circuit", () => {
    const { res, savedTariff } = transform({ type: ConfigType.Template, tariff: "db:5" });
    expect(res["tariff"]).toBe("db:5");
    expect(savedTariff).toBe("db:5");
  });

  it("leaves the tariff of a custom circuit to its yaml", () => {
    const { res, savedTariff } = transform({
      type: ConfigType.Custom,
      yaml: "tariff: db:7",
      tariff: "db:5",
    });
    expect(res).not.toHaveProperty("tariff");
    expect(savedTariff).toBe("");
  });
});
