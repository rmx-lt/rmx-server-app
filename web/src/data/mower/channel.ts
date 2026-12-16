// What a connection to the mower can do, whatever carries it. Today the Wi-Fi
// of the mower (wifiChannel.ts); the one through the server comes with
// rmx-server-app#94. The messages are those of wiki Mower-Protocol 0.4.

/** `replaced`: another device took the link, so this one waits for the user. */
export type LinkState = "connecting" | "open" | "replaced";

/** §7.1; only the fields the app reads. */
export interface MowerState {
    mode: "idle" | "manual" | "recording" | "path" | "fault";
    control: "server" | "link" | null;
    fault: { code: string; message: string } | null;
    speed_limit: { max: number; manual: number };
    cert_until: number | null;
}

/** §7.2: the latest value of each metric, by name. */
export type MowerMetrics = Record<string, number | boolean | string | null>;

/** §7.3. */
export interface MowerEvent {
    event: string;
    [field: string]: unknown;
}

/** §8: a command without its id, which the channel adds. */
export type MowerCommand =
    | { cmd: "stop" | "manual_start" | "clear_fault" }
    | { cmd: "blade"; on: false }
    | { cmd: "blade"; on: true; rpm: number }
    | { cmd: "speed_limit"; limits: { max?: number; manual?: number } }
    | { cmd: "cert"; part: number; parts: number; data: string };

/** Why a command failed: an error code of §5, or `disconnected` or `no_answer`. */
export class CommandError extends Error {
    constructor(
        readonly code: string,
        message: string,
    ) {
        super(message);
        this.name = "CommandError";
    }
}

export interface ChannelHandlers {
    onLink(link: LinkState): void;
    onState(state: MowerState): void;
    onMetrics(metrics: MowerMetrics): void;
    onEvent(event: MowerEvent): void;
}

export interface MowerChannel {
    /** Connects, and keeps the connection until close(). Also the user's "connect again" after `replaced`. */
    open(): void;
    close(): void;
    /** The page is hidden: no new attempts. Visible again: connects at once. */
    setVisible(visible: boolean): void;
    /** Sends a command; resolves with the result of its final ack, rejects with a CommandError. */
    send(command: MowerCommand): Promise<Record<string, unknown>>;
    /** Sends a setpoint (m/s, rad/s; positive turns left), or drops it while an older one still waits. */
    drive(v: number, w: number): void;
}
