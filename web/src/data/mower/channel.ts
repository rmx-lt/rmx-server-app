// What a connection to the mower can do, whatever carries it: the Wi-Fi of the
// mower (wifiChannel.ts), the server (serverChannel.ts), or the best of the
// two (autoChannel.ts). The messages are those of wiki Mower-Protocol 0.7; what
// differs between the connections (§5.1) stays inside the channel.

/** `waiting`: the channel does not try again by itself; the user does, with open(). */
export type LinkState = "connecting" | "open" | "waiting";

/** §7.1; only the fields the app reads. */
export interface MowerState {
    mode: "idle" | "manual" | "recording" | "path" | "fault";
    /**
     * Who controls the mower: a client of this connection, somebody else, or
     * nobody. Through the server, `this` can still be another screen when the
     * server does not know who started.
     */
    control: "this" | "other" | null;
    fault: { code: string; message: string } | null;
    speed_limit: { max: number; manual: number };
}

/** §7.2: the latest value of each metric, by name. */
export type MowerMetrics = Record<string, number | boolean | string | null>;

/** §7.3. */
export interface MowerEvent {
    event: string;
    [field: string]: unknown;
}

/** §8, §8.1: they read the condition of the mower, in every mode. */
export type ConditionCommand = "status" | "tasks" | "memory" | "network" | "geometry";

/** §8: a command without its id, which the channel adds. */
export type MowerCommand =
    | { cmd: "stop" | "manual_start" | "clear_fault" | "restart" }
    | { cmd: ConditionCommand }
    | { cmd: "blade"; on: false }
    | { cmd: "blade"; on: true; rpm: number }
    | { cmd: "speed_limit"; limits: { max?: number; manual?: number } };

/** §7.1: in these modes the motors and the blade are off. */
export const stands = (mode: MowerState["mode"]) => mode === "idle" || mode === "fault";

/** Without the speeds and the blade: of a mower that stands, the last ones can be from before, and the next telemetry can be 10 s away. */
export const withoutMotion = (metrics: MowerMetrics): MowerMetrics => Object.fromEntries(Object.entries(metrics).filter(([name]) => !/^(drive|blade)\./.test(name)));

/** Why a command failed: an error code of §5, or `disconnected`, `no_answer` or `server` (the server refused it). */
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
    /** `detail`, for people: why it is not open, or how it is connected ("over the server"). */
    onLink(link: LinkState, detail?: string): void;
    onState(state: MowerState): void;
    /** Can be 10 s apart while the mower is in `idle` (§5.1). */
    onMetrics(metrics: MowerMetrics): void;
    onEvent(event: MowerEvent): void;
    /** What the user must know about the open connection itself, or null when that is over. */
    onNotice(notice: string | null): void;
}

export interface MowerChannel {
    /** Who has control while it is `other`, for people: the start of a sentence. */
    readonly otherSide: string;
    /** Connects, and keeps the connection until close(). Also the user's "connect again" after `waiting`. */
    open(): void;
    close(): void;
    /** The page is hidden: no new attempts. Visible again: connects at once. */
    setVisible(visible: boolean): void;
    /** Sends a command; resolves with the result of its final ack, rejects with a CommandError. The mower gets the commands in the order of the calls. */
    send(command: MowerCommand): Promise<Record<string, unknown>>;
    /** Sends a setpoint (m/s, rad/s; positive turns left), or drops it while an older one still waits. */
    drive(v: number, w: number): void;
}
