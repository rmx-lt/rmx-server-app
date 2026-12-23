import { expect, test } from "bun:test";
import { rowsOf } from "@/features/drive/utils/condition";

test("an answer becomes rows, also with fields that the app does not know", () => {
    expect(rowsOf({ uptime: 86412, clock: true, gateway: null, load: [12, 31.5], parts: { gnss: false }, new_field: { deep: "x" } })).toEqual([
        ["uptime", "86,412"],
        ["clock", "yes"],
        ["gateway", "–"],
        ["load", "12, 31.5"],
        ["parts gnss", "no"],
        ["new field deep", "x"],
    ]);
    expect(rowsOf({ tasks: [{ name: "motion", core: null, cpu: 11.8 }], blades: [{ diameter: 0.22 }], outline: [[-0.15, 0.1], [0, 1]] })).toEqual([
        ["motion", "core –, cpu 11.8"],
        ["blades 1", "diameter 0.22"],
        ["outline", "(-0.15, 0.1), (0, 1)"],
    ]);
});
