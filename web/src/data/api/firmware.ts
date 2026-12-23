import type { Command } from "./generated/Command";
import type { CommandList } from "./generated/CommandList";
import type { CommandRequest } from "./generated/CommandRequest";
import type { DeviceDetail } from "./generated/DeviceDetail";
import type { FirmwareDownload } from "./generated/FirmwareDownload";
import type { FirmwareList } from "./generated/FirmwareList";
import type { FirmwareVersion } from "./generated/FirmwareVersion";
import { request } from "./planning";

// The firmware versions on the server, and the updates of the mowers (wiki
// Server-App, "Firmware versions"). An update is the command "ota".

export type { Command, FirmwareDownload, FirmwareVersion };

/** The largest file that the server takes: the room for a version on the mower. */
export const MAX_FIRMWARE_BYTES = 0x3f0000;

/** GET /api/firmware: newest upload first. */
export async function fetchVersions(): Promise<FirmwareVersion[]> {
    return (await request<FirmwareList>("GET", "/firmware")).versions;
}

/** POST /api/firmware: the server checks the file, and reads the version from it. */
export function uploadVersion(file: File, notes: string): Promise<FirmwareVersion> {
    return request<FirmwareVersion>("POST", `/firmware?notes=${encodeURIComponent(notes)}`, file);
}

export interface MowerFirmware {
    online: boolean;
    /** Null when the mower did not report it. */
    version: string | null;
    mode: string | null;
}

/** GET /api/devices/{name}: what the mower runs and does. */
export async function fetchMowerFirmware(name: string): Promise<MowerFirmware> {
    const d = await request<DeviceDetail>("GET", `/devices/${encodeURIComponent(name)}`);
    const state = (d.state ?? {}) as Record<string, unknown>;
    const text = (v: unknown) => (typeof v === "string" && v !== "" ? v : null);
    return { online: d.status === "online", version: text(state.firmware), mode: text(state.mode) };
}

/** The updates of a mower, newest first. */
export async function fetchUpdates(name: string): Promise<Command[]> {
    return (await request<CommandList>("GET", `/devices/${encodeURIComponent(name)}/commands?cmd=ota&limit=20`)).commands;
}

/** GET /api/firmware/downloads/{name}: the last part that the server sent, or null. */
export async function fetchDownload(name: string): Promise<FirmwareDownload | null> {
    return (await request<FirmwareDownload | undefined>("GET", `/firmware/downloads/${encodeURIComponent(name)}`)) ?? null;
}

/** Tells the mower to update. The answer comes at once; the update takes minutes. */
export function startUpdate(name: string, v: FirmwareVersion): Promise<Command> {
    const body: CommandRequest = { cmd: "ota", params: { version: v.version, size: v.size }, expires_in: null };
    return request<Command>("POST", `/devices/${encodeURIComponent(name)}/commands`, body);
}
