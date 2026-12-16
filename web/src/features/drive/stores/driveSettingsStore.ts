import { create } from "zustand";

export const MAX_SPEED = 1.5; // m/s
export const MAX_BLADE_RPM = 3000;
/** Used when nothing else is chosen, also when the server knows no mower. */
export const DEFAULT_MOWER = "mower-01";

const KEY = "rmx:drive";

interface DriveSettings {
    /** The device name of the mower to connect to. */
    mower: string;
    maxSpeed: number;
    bladeRpm: number;
    /** When the certificate of each mower ends, as it said the last time. Unix time. */
    certUntil: Record<string, number>;
}

const within = (v: unknown, max: number, fallback: number) => (typeof v === "number" && v >= 0 && v <= max ? v : fallback);

/** The values of the last time; storage may be blocked or hold junk, then the defaults apply. */
export function readDriveSettings(): DriveSettings {
    let v: Partial<Record<keyof DriveSettings, unknown>> = {};
    try {
        v = (JSON.parse(localStorage.getItem(KEY) ?? "{}") as typeof v | null) ?? {};
    } catch {
        // The defaults.
    }
    return {
        // It becomes part of an address, so only what can be a device name.
        mower: typeof v.mower === "string" && /^[A-Za-z0-9_-]{1,32}$/.test(v.mower) ? v.mower : DEFAULT_MOWER,
        maxSpeed: within(v.maxSpeed, MAX_SPEED, 0.3),
        bladeRpm: within(v.bladeRpm, MAX_BLADE_RPM, 1500),
        certUntil: typeof v.certUntil === "object" && v.certUntil !== null ? (v.certUntil as Record<string, number>) : {},
    };
}

/** What the driving screen remembers in this browser. */
export const useDriveSettingsStore = create<DriveSettings>()(readDriveSettings);

useDriveSettingsStore.subscribe((settings) => {
    try {
        localStorage.setItem(KEY, JSON.stringify(settings));
    } catch {
        // Not remembered.
    }
});
