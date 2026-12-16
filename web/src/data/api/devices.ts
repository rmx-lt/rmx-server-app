import type { DeviceList } from "./generated/DeviceList";
import { request } from "./planning";

/** GET /api/devices: the names of the mowers the server knows. */
export async function fetchDeviceNames(): Promise<string[]> {
    return (await request<DeviceList>("GET", "/devices")).devices.map((d) => d.name);
}
