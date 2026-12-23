import type { Problem } from "@/components/ui/Step";
import type { Command, FirmwareDownload, FirmwareVersion, MowerFirmware } from "@/data/api/firmware";
import { ApiRequestError } from "@/data/api/planning";
import { formatWait } from "@/utils/formatWait";

/** What the mobile connection of a mower carries (wiki Mower-Protocol §12). */
const BYTES_PER_SECOND = 11_000;
/** So long without a request for the next part is not normal. */
const QUIET_SECONDS = 30;

export interface UpdateStatus {
    tone: "busy" | "ok" | "bad" | "unknown";
    title: string;
    text: string;
    /** 0 to 1, while the mower downloads. */
    progress?: number;
}

export const isOpen = (c: Command | undefined) => c?.state === "sent" || c?.state === "accepted";

const field = (from: unknown, name: string): string | null => {
    const v = (from as Record<string, unknown> | null)?.[name];
    return typeof v === "string" ? v : null;
};
export const versionOf = (c: Command) => field(c.params, "version") ?? "?";

export function formatSize(bytes: number): string {
    return bytes < 1_000_000 ? `${Math.ceil(bytes / 1000)} KB` : `${(bytes / 1_000_000).toFixed(1)} MB`;
}

export function formatMinutes(seconds: number): string {
    const m = Math.max(1, Math.ceil(seconds / 60));
    return `about ${m} ${m === 1 ? "minute" : "minutes"}`;
}

export const downloadTime = (v: FirmwareVersion) => formatMinutes(v.size / BYTES_PER_SECOND);

/** How an update stands, for people. */
export function updateStatus(name: string, c: Command, download: FirmwareDownload | null): UpdateStatus {
    const version = versionOf(c);
    switch (c.state) {
        case "sent":
            return { tone: "busy", title: `Update to ${version} starts`, text: "The server sent the update to the mower, and waits for its answer." };
        case "accepted":
            return running(version, c, download);
        case "done": {
            const before = field(c.result, "previous");
            return { tone: "ok", title: `Update to ${version} worked`, text: `${name} started version ${version}, and it is connected to the server.${before ? ` Before, it ran version ${before}.` : ""}` };
        }
        case "unknown":
            return { tone: "unknown", title: `No answer about the update to ${version}`, text: "The server does not know how the update ended. Look at the version that the mower runs now. If the mower answers later, this text changes." };
        case "failed":
            if (c.error === "rolled_back") {
                return {
                    tone: "bad",
                    title: `Update to ${version} was rolled back`,
                    text: `The mower started version ${version}, but this version did not connect to the server in time. The mower then started its old version again by itself, and it works with that version now. Try again when the mower has a good signal. If it happens again, do not use version ${version}, and tell the person who makes the firmware.`,
                };
            }
            if (c.error === "same_version") return { tone: "ok", title: `${name} runs ${version} already`, text: "The mower had nothing to update." };
            return { tone: "bad", title: `Update to ${version} did not work`, text: `${failure(c)} ${name} still runs its old version.` };
    }
}

function running(version: string, c: Command, download: FirmwareDownload | null): UpdateStatus {
    // The last part can be from an earlier update.
    const started = Date.parse(c.created_at);
    const d = download?.version === version && Date.parse(download.sent_at) >= started ? download : null;
    if (!d) return { tone: "busy", title: `Downloading ${version}`, text: "The mower starts the download.", progress: 0 };
    if (d.sent >= d.size) {
        return { tone: "busy", title: `Installing ${version}`, text: "The mower has the whole file. It checks the version and restarts. This takes a few minutes. Keep the mower on." };
    }
    const seconds = ((Date.parse(d.sent_at) - started) / d.sent) * (d.size - d.sent) / 1000;
    const quiet = d.idle >= QUIET_SECONDS;
    return {
        tone: "busy",
        title: `Downloading ${version}`,
        text: `${formatSize(d.sent)} of ${formatSize(d.size)}. ${quiet ? `The mower asked for nothing for ${formatWait(d.idle)}. Its connection can be weak.` : `${formatMinutes(seconds).replace("a", "A")} left.`}`,
        progress: d.sent / d.size,
    };
}

/** Why an update failed, in one or two sentences. */
function failure(c: Command): string {
    switch (c.error) {
        case "download_failed":
            return "The mower could not download the whole file. Check its signal, then try again.";
        case "bad_image":
        case "bad_size":
            return "The mower refused the file, because it is damaged or not made for this mower.";
        case "low_signal":
            return "The mobile signal of the mower is too weak. Move the mower to a place with a better signal, then try again.";
        case "cancelled":
            return "Somebody stopped the mower, and this ended the update.";
        case "busy":
            return "The mower was busy with another update.";
        case "wrong_mode":
            return "The mower was not idle. Stop it, then try again.";
        case "not_in_control":
            return "A phone or a laptop on the Wi-Fi of the mower controls it. End that first, then try again.";
    }
    return `The mower answered: ${c.message || c.error || "no reason"}.`;
}

/** The result of an earlier update in a few words. */
export function shortResult(c: Command): string {
    if (c.state === "done") return "Worked";
    if (c.state === "failed") return c.error === "rolled_back" ? "Rolled back" : c.error === "cancelled" ? "Stopped" : "Did not work";
    return c.state === "unknown" ? "No answer" : "Running";
}

/** Why the mower cannot start an update now. The battery is never a reason. */
export function notNow(name: string, m: MowerFirmware): string | undefined {
    if (!m.online) return `${name} is not connected to the server. It can update when it is connected.`;
    if (m.mode === "fault") return `${name} has a fault. Look at the mower and clear the fault first.`;
    if (m.mode !== null && m.mode !== "idle") return `${name} works now. Stop it first.`;
    return undefined;
}

/** Why the server refused something on this page. */
export function serverProblem(err: unknown): Problem {
    if (!(err instanceof ApiRequestError)) return { text: "Something went wrong. Try again.", detail: String(err) };
    switch (err.status) {
        case 0:
        case 502:
            return { text: "The server does not answer. Check the internet connection of this device, then try again." };
        case 429:
            return { text: "Another upload runs now. Try again in a few seconds." };
        case 400:
        case 404:
        case 409:
            return { text: `The server refused this: ${err.message}.` };
    }
    return { text: "The server could not do this. Try again later.", detail: err.message };
}
