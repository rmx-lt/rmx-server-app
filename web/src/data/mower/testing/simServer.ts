/**
 * A simulated rmx-server between browsers and the simulated mower, only for
 * the driving screen: the WebSocket requests and pushes that it uses (the
 * types are the server's own), with the delay of a mobile network. Only
 * dev/server.ts and the tests import it. (The real server has its own tests in
 * internal/integration, which also run the browser test against it.)
 */

import type { Command } from "@/data/api/generated/Command";
import type { DeviceDetail } from "@/data/api/generated/DeviceDetail";
import type { MetricValue } from "@/data/api/generated/MetricValue";
import type { Request } from "@/data/api/generated/Request";
import type { RequestEnvelope } from "@/data/api/generated/RequestEnvelope";
import type { RpcData } from "@/data/api/generated/RpcData";
import type { ServerMessage } from "@/data/api/generated/ServerMessage";
import type { SimMower, SimSocket } from "@/testing/simMower";

/** One way, between the server and the mower. */
const DELAY_MS = 60;
const DEVICE = "mower-01";

type Json = Record<string, unknown>;

export class SimServer {
    /** The browsers can't reach the server. */
    down = false;
    /** The server can't reach the mower. */
    mowerOffline = false;
    private readonly browsers = new Set<SimSocket>();
    private readonly commands = new Map<string, { command: Command; from: SimSocket }>();
    private readonly latest: Json = {};
    private state: Json | null = null;
    private driver: { socket: SimSocket; command: string } | null = null;
    private seq = 0;
    private readonly mqtt: SimSocket = {
        send: (text) => setTimeout(() => this.reported(JSON.parse(text) as { type: string; data: Json }), DELAY_MS),
        ping() {},
        close() {},
        terminate() {},
    };

    constructor(private readonly mower: SimMower) {
        mower.serverConnected(this.mqtt);
    }

    stop(): void {
        for (const b of this.browsers) b.terminate();
    }

    /** The open sockets, the oldest first. */
    sockets(): SimSocket[] {
        return [...this.browsers];
    }

    connected(browser: SimSocket): void {
        this.browsers.add(browser);
    }

    disconnected(browser: SimSocket): void {
        this.browsers.delete(browser);
    }

    received(browser: SimSocket, text: string): void {
        if (this.down) return;
        const { request_id, request } = JSON.parse(text) as RequestEnvelope;
        const answer = (data: RpcData) => this.send(browser, { type: "response", response: { request_id, result: { status: "ok", data } } });
        switch (request.op) {
            case "mower_link":
                return answer({ kind: "mower_link", reachable: !this.mowerOffline, driver: this.driver?.command ?? null });
            case "device":
                return answer({ kind: "device", ...this.device() });
            case "command":
                return answer({ kind: "command", command: this.command(browser, request) });
            case "drive":
                if (this.driver?.socket === browser) this.toMower("drive", { v: request.v, w: request.w, seq: ++this.seq, time: Date.now() / 1000 });
        }
    }

    /** The browsers lose the server: with `silent` nothing tells them, else the connection breaks. */
    goDown(silent = false): void {
        this.down = true;
        if (!silent) for (const b of this.browsers) b.terminate();
    }

    goUp(): void {
        this.down = false;
    }

    private command(from: SimSocket, { cmd, params }: Extract<Request, { op: "command" }>): Command {
        const at = new Date().toISOString();
        const command: Command = {
            id: `c-${crypto.randomUUID()}`,
            device: DEVICE,
            cmd,
            params,
            state: "sent",
            error: null,
            message: null,
            result: null,
            attempts: 1,
            requested_by: "dev",
            created_at: at,
            updated_at: at,
            finished_at: null,
        };
        this.commands.set(command.id, { command, from });
        if (cmd === "stop") this.driver = null;
        this.toMower("cmd", { id: command.id, cmd, ...(params as Json) });
        return command;
    }

    private toMower(type: string, data: Json): void {
        if (!this.mowerOffline) setTimeout(() => this.mower.received(this.mqtt, JSON.stringify({ type, data })), DELAY_MS);
    }

    private device(): DeviceDetail {
        const at = new Date().toISOString();
        return {
            name: DEVICE,
            first_seen_at: at,
            last_seen_at: at,
            status: "online",
            boot: 1,
            boot_seen_at: at,
            state: this.state,
            state_received_at: at,
            protocol_supported: true,
            catalogue: { revision: null, parts: [], pending_revision: null, missing_parts: [] },
            keys: [],
            latest: this.values(this.latest).map((v) => ({ ...v, time: at, boot: 1 })),
        };
    }

    /** As the real server: a bool is 0 or 1. */
    private values(metrics: Json): MetricValue[] {
        return Object.entries(metrics).map(([metric, value]) => ({ metric, value: Number(value) }));
    }

    private reported({ type, data }: { type: string; data: Json }): void {
        if (this.mowerOffline) return;
        const time = new Date().toISOString();
        if (type === "state") {
            this.state = data;
            this.push({ type: "mower_state", device: DEVICE, state: data });
        } else if (type === "telemetry") {
            Object.assign(this.latest, data.metrics);
            this.push({ type: "telemetry", device: DEVICE, time, boot: 1, values: this.values(data.metrics as Json) });
        } else if (type === "event") {
            const { event, seq, ...rest } = data;
            this.push({ type: "mower_event", device: DEVICE, event: { boot: 1, seq: Number(seq), time, event: String(event), data: rest, received_at: time } });
        } else if (type === "cmd/ack") {
            const sent = this.commands.get(String(data.id));
            if (!sent) return;
            const { command, from } = sent;
            Object.assign(command, { state: data.state, result: data.result ?? null, error: data.error ?? null, message: data.message ?? null, finished_at: time } satisfies Partial<Record<keyof Command, unknown>>);
            if (command.cmd === "manual_start" && command.state === "done") this.driver = { socket: from, command: command.id };
            this.push({ type: "command", command });
        }
    }

    private push(message: ServerMessage): void {
        for (const b of this.browsers) this.send(b, message);
    }

    private send(browser: SimSocket, message: ServerMessage): void {
        if (!this.down) browser.send(JSON.stringify(message));
    }
}

export function serveSimServer(sim: SimServer) {
    return Bun.serve({
        port: 0,
        fetch: (req, server) => (!sim.down && server.upgrade(req) ? undefined : new Response(null, { status: 503 })),
        websocket: {
            open: (ws) => sim.connected(ws),
            message: (ws, text) => sim.received(ws, String(text)),
            close: (ws) => sim.disconnected(ws),
        },
    });
}
