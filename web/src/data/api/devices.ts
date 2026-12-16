import type { DeviceList } from "./generated/DeviceList";
import type { DirectCert } from "./generated/DirectCert";
import { request } from "./planning";

/** GET /api/devices: the names of the mowers the server knows. */
export async function fetchDeviceNames(): Promise<string[]> {
    return (await request<DeviceList>("GET", "/devices")).devices.map((d) => d.name);
}

/**
 * GET /api/devices/{name}/direct-cert: the certificate and key of the mower's
 * link, or null when the server has none that ends after `after` (Unix time).
 * Never store it.
 */
export async function fetchNewerCert(name: string, after: number): Promise<DirectCert | null> {
    return (await request<DirectCert | undefined>("GET", `/devices/${encodeURIComponent(name)}/direct-cert?after=${after}`)) ?? null;
}
