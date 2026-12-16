import { afterEach, describe, expect, test } from "bun:test";
import { stickOfKeys } from "@/features/drive/hooks/useDriveKeys";
import { readDriveSettings } from "@/features/drive/stores/driveSettingsStore";

describe("keys", () => {
    test("steer like the joystick", () => {
        expect(stickOfKeys(new Set())).toEqual({ x: 0, y: 0 });
        expect(stickOfKeys(new Set(["KeyW"]))).toEqual({ x: 0, y: 1 });
        expect(stickOfKeys(new Set(["ArrowDown", "KeyD"]))).toEqual({ x: 0.5, y: -1 });
        expect(stickOfKeys(new Set(["ArrowLeft"]))).toEqual({ x: -1, y: 0 });
        expect(stickOfKeys(new Set(["KeyW", "ArrowDown"]))).toEqual({ x: 0, y: 0 });
    });
});

describe("the remembered settings", () => {
    const real = globalThis.localStorage;
    const stored = (text: string | null) => {
        Object.defineProperty(globalThis, "localStorage", { value: { getItem: () => text }, configurable: true });
        return readDriveSettings();
    };
    afterEach(() => {
        Object.defineProperty(globalThis, "localStorage", { value: real, configurable: true });
    });

    test("come back, and junk gives the defaults", () => {
        const defaults = { mower: "mower-01", maxSpeed: 0.3, bladeRpm: 1500, certUntil: {} };
        const own = { mower: "mower-02", maxSpeed: 1.5, bladeRpm: 0, certUntil: { "mower-02": 1802426000 } };
        expect(stored(JSON.stringify(own))).toEqual(own);
        for (const junk of [null, "null", "{", "7", '{"mower":"evil.example/","maxSpeed":9,"bladeRpm":"fast"}']) expect(stored(junk)).toEqual(defaults);
    });
});
