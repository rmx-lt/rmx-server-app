import { CommandError, type ChannelHandlers, type MowerChannel, type MowerCommand, type MowerEvent, type MowerMetrics, type MowerState } from "./channel";

const RETRY_MS = 1000;
/** The simulated server says every 0.5 s that it is there. */
const SILENCE_MS = 2000;
/** The server sends a command again up to 3 times, 5 s apart (§5.1), before it gives up. */
const ACK_MS = 20_000;

type Waiting = { resolve: (result: Record<string, unknown>) => void; reject: (err: CommandError) => void };

/**
 * A second connection for the tests and the local development, never in the
 * production build: the mower through a simulated server
 * (src/testing/simServer.ts). It has nothing of the Wi-Fi: no certificate, no
 * device that takes the link away. The real one is rmx-server-app#226.
 */
export class SimServerChannel implements MowerChannel {
    readonly otherSide = "A phone on the mower's Wi-Fi";
    private socket: WebSocket | null = null;
    private wanted = false;
    private visible = true;
    private timer?: ReturnType<typeof setTimeout>;
    private readonly waiting = new Map<string, Waiting>();

    constructor(
        private readonly url: string,
        private readonly handlers: ChannelHandlers,
    ) {}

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
        if (visible && this.wanted && this.socket?.readyState !== WebSocket.OPEN) this.connect();
    }

    send(command: MowerCommand): Promise<Record<string, unknown>> {
        if (this.socket?.readyState !== WebSocket.OPEN) return Promise.reject(new CommandError("disconnected", "Not connected to the server"));
        const id = crypto.randomUUID();
        this.socket.send(JSON.stringify({ type: "cmd", data: { id, ...command } }));
        return new Promise((resolve, reject) => {
            this.waiting.set(id, { resolve, reject });
            setTimeout(() => this.waiting.delete(id) && reject(new CommandError("no_answer", "The mower did not answer")), ACK_MS);
        });
    }

    drive(v: number, w: number): void {
        if (this.socket?.readyState === WebSocket.OPEN && this.socket.bufferedAmount === 0) this.socket.send(JSON.stringify({ type: "drive", data: { v, w } }));
    }

    private connect(): void {
        this.drop();
        this.handlers.onLink("connecting");
        const socket = (this.socket = new WebSocket(this.url));
        const current = (then: () => void) => () => this.socket === socket && then();
        const heard = () => {
            clearTimeout(this.timer);
            this.timer = setTimeout(() => this.lost(), SILENCE_MS);
        };
        heard();
        socket.onopen = current(() => this.handlers.onLink("open"));
        socket.onclose = current(() => this.lost());
        socket.onmessage = (e) =>
            current(() => {
                heard();
                this.receive(JSON.parse(String(e.data)) as { type: string; data: unknown });
            })();
    }

    private lost(): void {
        this.drop();
        this.handlers.onLink("connecting");
        if (this.wanted && this.visible) this.timer = setTimeout(() => this.connect(), RETRY_MS);
    }

    private drop(): void {
        clearTimeout(this.timer);
        const socket = this.socket;
        this.socket = null;
        socket?.close();
        for (const w of this.waiting.values()) w.reject(new CommandError("disconnected", "The connection to the server was lost"));
        this.waiting.clear();
    }

    private receive({ type, data }: { type: string; data: unknown }): void {
        if (type === "state") {
            const { mode, control, fault, speed_limit } = data as Omit<MowerState, "control"> & { control: "server" | "link" | null };
            this.handlers.onState({ mode, control: control && (control === "server" ? "this" : "other"), fault, speed_limit });
        } else if (type === "telemetry") this.handlers.onMetrics((data as { metrics: MowerMetrics }).metrics);
        else if (type === "event") this.handlers.onEvent(data as MowerEvent);
        else if (type === "cmd/ack") {
            const ack = data as { id: string; ok: boolean; result?: Record<string, unknown>; error?: string; message?: string };
            const w = this.waiting.get(ack.id);
            this.waiting.delete(ack.id);
            if (ack.ok) w?.resolve(ack.result ?? {});
            else w?.reject(new CommandError(ack.error ?? "failed", ack.message ?? ""));
        }
    }
}
