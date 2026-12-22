/**
 * A simulated server between browsers and the simulated mower, only for the
 * driving screen: it passes commands, setpoints and reports on, with the
 * delay of a mobile network (wiki Mower-Protocol 0.7, §5.1). Only
 * dev/server.ts and the tests import it. (The real server has its own tests in
 * internal/integration.)
 */

import type { SimMower, SimSocket } from "./simMower";

/** One way, between the server and the mower. */
const DELAY_MS = 60;
const ALIVE_MS = 500;

export class SimServer {
    /** The browsers can't reach the server. */
    down = false;
    private readonly browsers = new Set<SimSocket>();
    /** Who gets the ack of a command. */
    private readonly askedBy = new Map<string, SimSocket>();
    /** The last state and values, for a browser that comes later. */
    private readonly last: { state?: string; metrics: Record<string, unknown> } = { metrics: {} };
    private seq = 0;
    private readonly timer = setInterval(() => this.toAll(JSON.stringify({ type: "alive" })), ALIVE_MS);
    private readonly mqtt: SimSocket = {
        send: (text) => setTimeout(() => this.reported(text), DELAY_MS),
        ping() {},
        close() {},
        terminate() {},
    };

    constructor(private readonly mower: SimMower) {
        mower.serverConnected(this.mqtt);
    }

    stop(): void {
        clearInterval(this.timer);
        for (const b of this.browsers) b.terminate();
    }

    connected(browser: SimSocket): void {
        this.browsers.add(browser);
        if (this.last.state) browser.send(this.last.state);
        browser.send(JSON.stringify({ type: "telemetry", data: { metrics: this.last.metrics } }));
    }

    disconnected(browser: SimSocket): void {
        this.browsers.delete(browser);
    }

    received(browser: SimSocket, text: string): void {
        if (this.down) return;
        const frame = JSON.parse(text) as { type: string; data: Record<string, unknown> };
        if (frame.type === "cmd") this.askedBy.set(String(frame.data.id), browser);
        else frame.data = { ...frame.data, seq: ++this.seq, time: Date.now() / 1000 };
        setTimeout(() => this.mower.received(this.mqtt, JSON.stringify(frame)), DELAY_MS);
    }

    /** The browsers lose the server: with `silent` nothing tells them, else the connection breaks. */
    goDown(silent = false): void {
        this.down = true;
        if (!silent) for (const b of this.browsers) b.terminate();
    }

    goUp(): void {
        this.down = false;
    }

    private reported(text: string): void {
        const frame = JSON.parse(text) as { type: string; data: Record<string, unknown> };
        if (frame.type === "cmd/ack") {
            const id = String(frame.data.id);
            if (!this.down) this.askedBy.get(id)?.send(text);
            this.askedBy.delete(id);
            return;
        }
        if (frame.type === "state") this.last.state = text;
        if (frame.type === "telemetry") Object.assign(this.last.metrics, frame.data.metrics);
        this.toAll(text);
    }

    private toAll(text: string): void {
        if (!this.down) for (const b of this.browsers) b.send(text);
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
