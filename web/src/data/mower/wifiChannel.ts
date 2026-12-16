import { CommandError, type ChannelHandlers, type MowerChannel, type MowerCommand, type MowerEvent, type MowerMetrics, type MowerState } from "./channel";

/** Wait before the next attempt. */
const RETRY_MS = 1500;
/** An attempt ends after this time. */
const ATTEMPT_MS = 8000;
/** The mower sends telemetry 5 times per second, so this much silence means that the Wi-Fi is gone. */
const SILENCE_MS = 2000;
const ACK_MS = 5000;
/** The mower closes the older link with this code when another device connects. */
const CLOSE_REPLACED = 4001;

/** The address of the mower's link. Development uses the simulated mower of dev/server.ts; the production build has no such branch. */
export function linkUrl(mower: string): string {
    if (process.env.NODE_ENV === "development") return `${location.protocol === "https:" ? "wss" : "ws"}://${location.host}/link`;
    return `wss://${mower}.direct.rmx.lt/link`;
}

interface Ack {
    id: string;
    state: "accepted" | "done" | "failed";
    result?: Record<string, unknown>;
    error?: string;
    message?: string;
}

interface Pending {
    resolve: (result: Record<string, unknown>) => void;
    reject: (err: CommandError) => void;
    timer: ReturnType<typeof setTimeout>;
}

/** The direct link over the mower's Wi-Fi (wiki Mower-Protocol §17). */
export class WifiChannel implements MowerChannel {
    /** The current socket. One that was given up is not here any more, and its late events are ignored. */
    private socket: WebSocket | null = null;
    private wanted = false;
    private visible = true;
    private replaced = false;
    private seq = 0;
    private lastMessage = 0;
    /** The next attempt, the end of this one, or the end of the silence: only one of them waits at a time. */
    private timer?: ReturnType<typeof setTimeout>;
    private readonly pending = new Map<string, Pending>();

    constructor(
        private readonly url: string,
        private readonly handlers: ChannelHandlers,
    ) {}

    open(): void {
        this.wanted = true;
        this.replaced = false;
        this.connect();
    }

    close(): void {
        this.wanted = false;
        this.drop();
    }

    setVisible(visible: boolean): void {
        this.visible = visible;
        if (!visible || !this.wanted || this.replaced) return;
        // After a sleep the old socket can look open and be dead.
        if (this.socket?.readyState === WebSocket.OPEN && Date.now() - this.lastMessage < SILENCE_MS) return;
        this.connect();
    }

    send(command: MowerCommand): Promise<Record<string, unknown>> {
        const socket = this.socket;
        if (socket?.readyState !== WebSocket.OPEN) return Promise.reject(new CommandError("disconnected", "Not connected to the mower"));
        const id = crypto.randomUUID();
        return new Promise((resolve, reject) => {
            const timer = setTimeout(() => {
                this.pending.delete(id);
                reject(new CommandError("no_answer", "The mower did not answer"));
            }, ACK_MS);
            this.pending.set(id, { resolve, reject, timer });
            socket.send(JSON.stringify({ type: "cmd", data: { id, ...command } }));
        });
    }

    drive(v: number, w: number): void {
        if (this.socket?.readyState !== WebSocket.OPEN || this.socket.bufferedAmount > 0) return;
        this.socket.send(JSON.stringify({ type: "drive", data: { seq: ++this.seq, v, w } }));
    }

    private connect(): void {
        this.drop();
        this.handlers.onLink("connecting");
        const socket = new WebSocket(this.url);
        this.socket = socket;
        this.timer = setTimeout(() => this.lost(), ATTEMPT_MS);
        socket.onopen = () => {
            if (this.socket !== socket) return;
            this.heard();
            this.handlers.onLink("open");
        };
        socket.onmessage = (e) => {
            if (this.socket !== socket) return;
            this.heard();
            this.receive(String(e.data));
        };
        socket.onclose = (e) => {
            if (this.socket !== socket) return;
            this.replaced = e.code === CLOSE_REPLACED;
            this.lost();
        };
    }

    /** Something arrived: the silence starts again. */
    private heard(): void {
        this.lastMessage = Date.now();
        clearTimeout(this.timer);
        this.timer = setTimeout(() => this.lost(), SILENCE_MS);
    }

    /** The link is gone, or the attempt failed. */
    private lost(): void {
        this.drop();
        this.handlers.onLink(this.replaced ? "replaced" : "connecting");
        if (this.wanted && this.visible && !this.replaced) this.timer = setTimeout(() => this.connect(), RETRY_MS);
    }

    /** Gives up the current socket at once: without the Wi-Fi its close event comes much later. */
    private drop(): void {
        clearTimeout(this.timer);
        const socket = this.socket;
        this.socket = null;
        socket?.close();
        for (const p of this.pending.values()) {
            clearTimeout(p.timer);
            p.reject(new CommandError("disconnected", "The connection to the mower was lost"));
        }
        this.pending.clear();
    }

    private receive(text: string): void {
        let frame: { type?: string; data?: unknown } | null;
        try {
            frame = JSON.parse(text) as typeof frame;
        } catch {
            return;
        }
        if (typeof frame?.data !== "object" || frame.data === null) return;
        switch (frame.type) {
            case "state":
                return this.handlers.onState(frame.data as MowerState);
            case "telemetry":
                return this.handlers.onMetrics((frame.data as { metrics?: MowerMetrics }).metrics ?? {});
            case "event":
                return this.handlers.onEvent(frame.data as MowerEvent);
            case "cmd/ack":
                return this.settle(frame.data as Ack);
        }
    }

    private settle(ack: Ack): void {
        const p = this.pending.get(ack.id);
        if (!p || ack.state === "accepted") return;
        this.pending.delete(ack.id);
        clearTimeout(p.timer);
        if (ack.state === "done") p.resolve(ack.result ?? {});
        else p.reject(new CommandError(ack.error ?? "failed", ack.message ?? ""));
    }
}
