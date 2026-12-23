import type { Command } from "@/data/api/generated/Command";
import type { Request } from "@/data/api/generated/Request";
import type { RequestEnvelope } from "@/data/api/generated/RequestEnvelope";
import type { RpcData } from "@/data/api/generated/RpcData";
import type { ServerMessage } from "@/data/api/generated/ServerMessage";
import { PendingRequests, RpcError } from "@/data/api/rpc";
import { CommandError, stands, withoutMotion, type ChannelHandlers, type MowerChannel, type MowerCommand, type MowerMetrics, type MowerState } from "./channel";

const RETRY_MS = 1500;
const ATTEMPT_MS = 8000;
/** How often the app asks whether the server reaches the mower. */
const BEAT_MS = 1000;
/** The server answers each question, so this much silence means that it is gone. */
const SILENCE_MS = 2500;
/** While the mower does not stand, it reports every second (§16.5). Its modem can pause for up to 3 s. */
const MOWER_SILENCE_MS = 5000;
/** The server sends a command again up to 3 times, 5 s apart (§5), and then says that no ack came. */
const ACK_MS = 25_000;
/** The request id of every setpoint: only a failed one is answered. */
const DRIVE = "drive";

/** §7.1, as it is on the wire. */
interface WireState extends Omit<MowerState, "control"> {
    control: "server" | "link" | null;
}

type Data<K extends RpcData["kind"]> = Extract<RpcData, { kind: K }>;
type Waiting = { resolve: (result: Record<string, unknown>) => void; reject: (err: CommandError) => void; timer: ReturnType<typeof setTimeout> };

/**
 * The mower through the server (wiki Server-App, "Live driving"). It has a
 * WebSocket of its own: the server lets only the socket drive whose
 * manual_start the mower did, so closing it ends the driving.
 */
export class ServerChannel implements MowerChannel {
    private socket: WebSocket | null = null;
    private wanted = false;
    private visible = true;
    private retry?: ReturnType<typeof setTimeout>;
    private beat?: ReturnType<typeof setInterval>;
    private began = 0;
    private lastMessage = 0;
    /** The last report of the mower itself. */
    private lastReport = 0;
    private rpc = new PendingRequests();
    private readonly waiting = new Map<string, Waiting>();
    /** `open` was reported. */
    private up = false;
    private loading = false;
    /** The mower fell silent; its next report ends that. */
    private silent = false;
    private detail?: string;
    private wire: WireState | null = null;
    /** The command that began the driving, and which of them came from here. */
    private driver: string | null = null;
    private readonly own = new Set<string>();
    /** The server sends these as 0 and 1. */
    private bools = new Set(["blade.on"]);

    constructor(
        private readonly url: string,
        private readonly mower: string,
        private readonly handlers: ChannelHandlers,
    ) {}

    get otherSide(): string {
        return this.wire?.control === "link" ? "A phone on the mower's Wi-Fi" : "Another screen";
    }

    open(): void {
        this.wanted = true;
        this.connect();
    }

    close(): void {
        this.wanted = false;
        this.drop();
    }

    setVisible(visible: boolean): void {
        this.visible = visible;
        if (!visible || !this.wanted) return;
        // After a sleep the old socket can look open and be dead.
        if (this.socket?.readyState === WebSocket.OPEN && Date.now() - this.lastMessage < SILENCE_MS) return;
        this.connect();
    }

    async send(command: MowerCommand): Promise<Record<string, unknown>> {
        const { cmd, ...params } = command;
        let sent: Command;
        try {
            sent = (await this.request<"command">({ op: "command", device: this.mower, cmd, params })).command;
        } catch (err) {
            if (!(err instanceof RpcError)) throw err;
            if (err.code === "disconnected") throw new CommandError("disconnected", err.message);
            throw err.code === "timeout" ? new CommandError("no_answer", err.message) : new CommandError("server", err.message);
        }
        if (cmd === "manual_start") this.own.add(sent.id);
        return new Promise((resolve, reject) => {
            const timer = setTimeout(() => {
                this.waiting.delete(sent.id);
                reject(new CommandError("no_answer", "The mower did not answer"));
            }, ACK_MS);
            this.waiting.set(sent.id, { resolve, reject, timer });
        });
    }

    drive(v: number, w: number): void {
        if (!this.up || this.socket?.readyState !== WebSocket.OPEN || this.socket.bufferedAmount > 0) return;
        this.post(DRIVE, { op: "drive", device: this.mower, v, w, at: performance.now() });
    }

    // ---- The connection ------------------------------------------------------

    private connect(): void {
        this.drop();
        this.handlers.onLink("connecting");
        const socket = (this.socket = new WebSocket(this.url));
        this.began = Date.now();
        this.beat = setInterval(() => this.check(), BEAT_MS);
        socket.onopen = () => {
            if (this.socket !== socket) return;
            this.lastMessage = Date.now();
            this.check();
        };
        socket.onmessage = (e) => {
            if (this.socket !== socket) return;
            this.lastMessage = Date.now();
            this.receive(JSON.parse(String(e.data)) as ServerMessage);
        };
        socket.onclose = () => this.socket === socket && this.lost();
    }

    private lost(): void {
        this.drop();
        this.handlers.onLink("connecting");
        if (this.wanted && this.visible) this.retry = setTimeout(() => this.connect(), RETRY_MS);
    }

    /** Gives up the current socket at once: without a network its close event comes much later. */
    private drop(): void {
        clearTimeout(this.retry);
        clearInterval(this.beat);
        const socket = this.socket;
        this.socket = null;
        this.up = this.loading = this.silent = false;
        this.detail = undefined;
        this.wire = null;
        socket?.close();
        this.rpc.failAll("The connection to the server was lost");
        for (const w of this.waiting.values()) {
            clearTimeout(w.timer);
            w.reject(new CommandError("disconnected", "The connection to the server was lost"));
        }
        this.waiting.clear();
    }

    /** Every second: is the server there, and does it reach the mower? */
    private check(): void {
        const now = Date.now();
        if (this.socket?.readyState !== WebSocket.OPEN) {
            if (now - this.began > ATTEMPT_MS) this.lost();
            return;
        }
        if (now - this.lastMessage > SILENCE_MS) return this.lost();
        if (this.up && this.wire && !stands(this.wire.mode) && now - this.lastReport > MOWER_SILENCE_MS) {
            this.silent = true;
            this.down("The mower does not answer");
        }
        const socket = this.socket;
        this.request<"mower_link">({ op: "mower_link", device: this.mower }).then(
            ({ reachable, driver }) => {
                if (this.socket !== socket) return;
                this.drivenBy(driver);
                if (!reachable) this.down("The server can't reach the mower now");
                else if (!this.up && !this.silent) void this.load();
            },
            (err: unknown) => this.socket === socket && err instanceof RpcError && err.code === "not_found" && this.down("The server does not know this mower"),
        );
    }

    /** Asks for all that the server knows of the mower, and is open then. */
    private async load(): Promise<void> {
        if (this.loading) return;
        const socket = this.socket;
        this.loading = true;
        const device = await this.request<"device">({ op: "device", name: this.mower }).catch(() => null);
        if (this.socket !== socket) return;
        this.loading = false;
        const state = device?.state as WireState | null | undefined;
        if (!device || !state) return;
        this.bools = new Set(["blade.on", ...device.catalogue.parts.flatMap((p) => p.metrics.filter((m) => m.type === "bool").map((m) => m.name))]);
        this.up = true;
        this.detail = undefined;
        this.lastReport = Date.now();
        this.handlers.onLink("open");
        this.reported(state);
        const latest = this.values(device.latest);
        this.handlers.onMetrics(stands(state.mode) ? withoutMotion(latest) : latest);
    }

    /** The server is there, but not the mower. */
    private down(detail: string): void {
        if (!this.up && this.detail === detail) return;
        this.up = false;
        this.detail = detail;
        this.wire = null;
        this.handlers.onLink("connecting", detail);
    }

    // ---- Messages ----------------------------------------------------------------

    private request<K extends RpcData["kind"]>(request: Request): Promise<Data<K>> {
        if (this.socket?.readyState !== WebSocket.OPEN) return Promise.reject(new RpcError("disconnected", "Not connected to the server"));
        const { requestId, promise } = this.rpc.start();
        this.post(requestId, request);
        return promise as Promise<Data<K>>;
    }

    private post(request_id: string, request: Request): void {
        this.socket?.send(JSON.stringify({ request_id, request } satisfies RequestEnvelope));
    }

    private receive(msg: ServerMessage): void {
        switch (msg.type) {
            case "response":
                if (msg.response.request_id !== DRIVE) this.rpc.settle(msg.response);
                else if (msg.response.result.status === "error") this.down("The server can't reach the mower now");
                return;
            case "command":
                return this.settle(msg.command);
            case "mower_state":
                return this.heard(msg.device, () => this.reported(msg.state as WireState));
            case "telemetry":
                return this.heard(msg.device, () => this.handlers.onMetrics(this.values(msg.values)));
            case "mower_event":
                return this.heard(msg.device, () => this.handlers.onEvent({ ...(msg.event.data as object), event: msg.event.event }));
        }
    }

    /** The mower reported something. Until the channel is open, load() brings it. */
    private heard(device: string, report: () => void): void {
        if (device !== this.mower) return;
        this.lastReport = Date.now();
        this.silent = false;
        if (this.up) report();
    }

    private reported(state: WireState): void {
        this.wire = state;
        const { mode, control, fault, speed_limit } = state;
        const here = control === "server" && (this.driver === null || this.own.has(this.driver));
        this.handlers.onState({ mode, control: control && (here ? "this" : "other"), fault, speed_limit });
    }

    private drivenBy(driver: string | null): void {
        if (driver === this.driver) return;
        this.driver = driver;
        if (this.up && this.wire) this.reported(this.wire);
    }

    private values(values: { metric: string; value: number | null }[]): MowerMetrics {
        return Object.fromEntries(values.map(({ metric, value }) => [metric, value !== null && this.bools.has(metric) ? value !== 0 : value]));
    }

    private settle(c: Command): void {
        if (c.device !== this.mower || c.state === "sent" || c.state === "accepted") return;
        if (c.cmd === "manual_start" && c.state === "done") this.drivenBy(c.id);
        const w = this.waiting.get(c.id);
        if (!w) return;
        this.waiting.delete(c.id);
        clearTimeout(w.timer);
        if (c.state === "done") w.resolve((c.result as Record<string, unknown> | null) ?? {});
        else if (c.state === "unknown") w.reject(new CommandError("no_answer", "The mower did not answer"));
        else w.reject(new CommandError(c.error ?? "failed", c.message ?? ""));
    }
}
