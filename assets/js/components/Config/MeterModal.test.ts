import { describe, expect, it, vi } from "vite-plus/test";
import MeterModal from "./MeterModal.vue";

const { handleSave, emitChanged, handleClose } = (MeterModal as any).methods;

describe("closing while saving", () => {
  it("keeps the consumer's circuit", () => {
    const ctx = {
      id: 7 as number | undefined,
      isNew: false,
      selectedType: "consumer" as string | undefined,
      circuit: "db:3",
      saving: {},
      $emit: vi.fn(),
    };
    handleSave.call(ctx);
    handleClose.call(ctx);
    ctx.id = undefined;
    ctx.selectedType = undefined;
    emitChanged.call(ctx, "updated");
    expect(ctx.$emit).toHaveBeenLastCalledWith("changed", {
      action: "updated",
      name: "db:7",
      type: "consumer",
      circuit: "db:3",
    });
  });
});
