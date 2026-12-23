/**
 * A simulated mower that speaks the direct link (wiki Mower-Protocol 0.7, §17). For the simulated server (simServer.ts) it takes the
 * same commands on a second side, with the rules of that side (0.7, §5.1). Only dev/server.ts and the tests import it, so it is never
 * in the production build. Written from the contract, not from the app's code.
 * (cmd/devsim is the other simulator: the mower on MQTT.)
 */

import { createPrivateKey, X509Certificate } from "node:crypto";

/** The part of a server-side WebSocket the mower needs. */
export interface SimSocket {
    send(text: string): unknown;
    ping(): unknown;
    close(code?: number, reason?: string): unknown;
    /** Ends the connection without a close frame, as the firmware and a lost Wi-Fi do. */
    terminate(): unknown;
}

export interface SimCert {
    /** The name the certificate is for; a new one must have the same. */
    name: string;
    /** Unix time, null while none is stored. */
    until: number | null;
    /** Key and certificates, once the link brought some. */
    pem: string | null;
}

/** The two connections of the mower. */
export type Side = "link" | "server";
type Mode = "idle" | "manual" | "fault";
type Json = Record<string, unknown>;
type Limits = Record<string, number>;

const TICK_MS = 20;
const TELEMETRY_MS = 200;
/** Through the server, by mode (§7.2). */
const SERVER_TELEMETRY_MS = { idle: 10_000, manual: 250, fault: 250 };
/** Through the server; also the most that it may be in the future. */
const SETPOINT_MAX_AGE_S = 1;
const PING_MS = 1000;
const SETPOINT_TIMEOUT_MS = 400;
const LINK_LOST_MS = 5000;
const REMEMBER_MS = 120_000;
const MAX_MESSAGE = 4096;
const MAX_CERT = 8192;
const RESTART_MS = 200;
/** The examples of §8 and §8.1. */
const CONDITION: Record<"status" | "tasks" | "memory" | "network" | "geometry", Json> = {
    status: {
        uptime: 86412,
        reset: "power_on",
        clock: true,
        temperature: 48.5,
        load: [12.0, 31.5],
        gateway: "rmx-mower-gateway,1.0.0,14d02ee",
        log_level: "warning",
        crash_report: false,
        parts: { motors: true, gnss: true, gateway: true, modem: null, wifi: true },
    },
    tasks: {
        count: 24,
        tasks: [
            { name: "motion", core: 1, priority: 20, cpu: 11.8, stack_free: 1820 },
            { name: "control", core: null, priority: 10, cpu: 2.1, stack_free: 3104 },
        ],
    },
    memory: {
        internal: { total: 524288, free: 201344, min_free: 180224, largest: 114688 },
        psram: { total: 33554432, free: 31457280, min_free: 30408704, largest: 30932992 },
        nvs: { nvs: 62.5, identity: 18.0 },
    },
    network: {
        lte: { up: true, seconds: 5210, rssi: -71, error: null },
        server: { up: true, seconds: 5195, error: null },
        ntrip: { up: false, seconds: 42, error: "The caster refused the login" },
        wifi: { up: true, clients: 1, link: false },
    },
    geometry: {
        outline: [[-0.15, 0.1375], [-0.15, -0.1375], [0.43, -0.1375], [0.43, 0.1375]],
        wheels: { track_width: 0.375, diameter: 0.3, width: 0.05 },
        antenna: [0.18, 0],
        blades: [{ centre: [0.18, 0], diameter: 0.22 }],
        cut_width: 0.22,
    },
};
const DEFAULT_LIMITS: Limits = { max: 1.0, transit: 0.8, edge: 0.3, fill: 0.5, manual: 0.8 };
/** Between the tire centers, wiki Mower-Hardware. */
const WHEEL_DISTANCE_M = 0.375;
const WHEEL_ACCEL = 2; // m/s²
const BLADE_UP = 1800; // RPM per second: about 1.7 s to 3000
const BLADE_DOWN = 1400;

const isObject = (v: unknown): v is Json => typeof v === "object" && v !== null && !Array.isArray(v);
const isNumber = (v: unknown): v is number => typeof v === "number" && Number.isFinite(v);
const towards = (from: number, to: number, step: number) => (from < to ? Math.min(to, from + step) : Math.max(to, from - step));

/** A command that fails; `code` is the `error` of its ack. */
class Refused extends Error {
    constructor(
        readonly code: string,
        message: string,
    ) {
        super(message);
    }
}

export class SimMower {
    mode: Mode = "idle";
    control: Side | null = null;
    fault: { code: string; message: string } | null = null;
    limits: Limits = { ...DEFAULT_LIMITS };
    battery = 78;
    left = 0;
    right = 0;
    bladeOn = false;
    bladeTarget = 0;
    bladeRpm = 0;
    cert: SimCert;
    /** The end of the certificate that the open link used: a new one counts from the next connection. */
    linkCertUntil: number | null = null;
    /** Every command that arrived, without the data of a certificate. */
    commands: Json[] = [];
    setpoints = 0;
    /** The Wi-Fi is gone: nothing is sent or heard, and nobody can connect. */
    down = false;
    /** The fault that clear_fault can't clear, because its cause is still there. */
    faultStays = false;
    /** Firmware from before §8.1: it does not know the commands that read the condition. */
    oldFirmware = false;
    boot = 1;

    private client: SimSocket | null = null;
    private server: SimSocket | null = null;
    private lastServerTelemetry = 0;
    private lastHeard = 0;
    private lastPing = 0;
    private lastTelemetry = 0;
    private lastSetpoint = 0;
    private lastSeq: number | null = null;
    private timedOut = true;
    private target = { left: 0, right: 0 };
    private readonly acks = new Map<string, { ack: Json; at: number }>();
    private certParts: string[] = [];
    private certCount = 0;
    private eventSeq = 0;
    private lastTick = performance.now();
    private readonly timer = setInterval(() => this.tick(), TICK_MS);

    constructor(cert: Partial<SimCert> = {}) {
        this.cert = { name: "mower-01.direct.rmx.lt", until: Math.floor(Date.now() / 1000) + 60 * 86400, pem: null, ...cert };
    }

    stop(): void {
        clearInterval(this.timer);
        this.client?.terminate();
    }

    // ---- The link (§17.4, §17.5) -------------------------------------------

    connected(socket: SimSocket): void {
        const older = this.client;
        if (older) {
            this.client = null;
            this.linkLost();
            older.close(4001, "replaced");
        }
        this.client = socket;
        this.linkCertUntil = this.cert.until;
        this.lastHeard = performance.now();
        this.sendTo("link", "state", this.state());
    }

    /** The server is there from now on. */
    serverConnected(server: SimSocket): void {
        this.server = server;
        this.lastServerTelemetry = -Infinity;
        this.sendTo("server", "state", this.state());
    }

    disconnected(socket: SimSocket): void {
        if (this.client !== socket) return;
        this.client = null;
        this.linkLost();
    }

    heard(socket: SimSocket): void {
        if (this.client === socket && !this.down) this.lastHeard = performance.now();
    }

    received(socket: SimSocket, text: string): void {
        const side = this.server === socket ? "server" : "link";
        if (side === "link") {
            if (this.client !== socket || this.down) return;
            this.lastHeard = performance.now();
        }
        if (text.length > MAX_MESSAGE) {
            socket.terminate();
            this.disconnected(socket);
            return;
        }
        let frame: unknown;
        try {
            frame = JSON.parse(text);
        } catch {
            return;
        }
        if (!isObject(frame)) return;
        if (frame.type === "cmd") this.command(frame.data, side);
        else if (frame.type === "drive") this.drive(frame.data, side);
    }

    private linkLost(): void {
        this.certParts = [];
        if (this.control === "link") this.enter("idle");
    }

    private send(type: string, data: Json): void {
        this.sendTo("link", type, data);
        this.sendTo("server", type, data);
    }

    private sendTo(side: Side, type: string, data: Json): void {
        const socket = side === "server" ? this.server : this.down ? null : this.client;
        socket?.send(JSON.stringify({ type, data }));
    }

    // ---- What the tests and the local development provoke --------------------

    /** The Wi-Fi goes: with `silent` nothing tells the phone, else the connection breaks. */
    wifiDown(silent = false): void {
        this.down = true;
        if (!silent) this.client?.terminate();
    }

    wifiUp(): void {
        this.down = false;
    }

    /** The server, or a phone on the Wi-Fi, takes the mower out of idle. */
    takenBy(side: Side): void {
        this.control = side;
        this.enter("manual");
    }

    detectFault(code: string, stays = false): void {
        this.faultStays = stays;
        this.fault = { code, message: `Simulated fault ${code}` };
        this.enter("fault");
        this.event("fault", this.fault);
    }

    // ---- Commands (§5, §8) ---------------------------------------------------

    private command(data: unknown, side: Side): void {
        const now = performance.now();
        const id = isObject(data) && typeof data.id === "string" && /^[A-Za-z0-9_-]{1,64}$/.test(data.id) ? data.id : "";
        if (!isObject(data) || id === "") {
            this.sendTo(side, "cmd/ack", { id: "", cmd: isObject(data) ? data.cmd : null, ok: false, state: "failed", error: "bad_request", message: "No usable id", time: null });
            return;
        }
        for (const [key, old] of this.acks) if (now - old.at > REMEMBER_MS) this.acks.delete(key);
        const key = `${side} ${id}`;
        const known = this.acks.get(key);
        if (known) {
            this.sendTo(side, "cmd/ack", known.ack);
            return;
        }
        this.commands.push(data.cmd === "cert" ? { ...data, data: "…" } : data);
        let ack: Json;
        try {
            const result = this.run(data, side);
            ack = { id, cmd: data.cmd, ok: true, state: "done", result, time: null };
        } catch (err) {
            if (!(err instanceof Refused)) throw err;
            ack = { id, cmd: data.cmd, ok: false, state: "failed", error: err.code, message: err.message, time: null };
        }
        this.acks.set(key, { ack, at: now });
        this.sendTo(side, "cmd/ack", ack);
    }

    private run(c: Json, side: Side): Json {
        if (c.expires_at !== undefined) throw new Refused("no_clock", "The clock is not set");
        const only = (...modes: Mode[]) => {
            if (!modes.includes(this.mode)) throw new Refused("wrong_mode", `Not allowed in ${this.mode}`);
        };
        const inControl = () => {
            if (this.control !== null && this.control !== side) throw new Refused("not_in_control", `The ${this.control} controls the mower`);
        };
        switch (c.cmd) {
            case "stop":
                this.halt();
                if (this.mode !== "fault") this.enter("idle");
                return {};
            case "manual_start":
                inControl();
                only("idle");
                this.control = side;
                this.enter("manual");
                return {};
            case "manual_stop":
                inControl();
                only("manual");
                this.enter("idle");
                return {};
            case "blade":
                inControl();
                only("manual");
                return this.blade(c);
            case "clear_fault":
                only("fault");
                if (this.faultStays) throw new Refused(this.fault!.code, "The cause is still there");
                this.event("fault_cleared", {});
                this.enter("idle");
                return {};
            case "speed_limit":
                return this.setLimits(c.limits);
            case "restart":
                inControl();
                only("idle", "fault");
                setTimeout(() => this.restart(), RESTART_MS);
                return {};
            case "status":
            case "tasks":
            case "memory":
            case "network":
            case "geometry":
                if (this.oldFirmware) throw new Refused("unknown_cmd", `Unknown command ${c.cmd}`);
                return structuredClone(CONDITION[c.cmd]);
            case "cert":
                if (side === "server") throw new Refused("unknown_cmd", "Only over the direct link");
                only("idle", "fault");
                return this.certPart(c);
            default:
                throw new Refused("unknown_cmd", `Unknown command ${String(c.cmd)}`);
        }
    }

    /** The link breaks, and the mower comes back with a new boot value. */
    private restart(): void {
        const phone = this.client;
        this.client = null;
        phone?.terminate();
        this.boot++;
        this.enter("idle");
    }

    private blade(c: Json): Json {
        if (typeof c.on !== "boolean") throw new Refused("bad_request", "on is missing");
        if (!c.on) {
            this.bladeOn = false;
            return {};
        }
        if (!isNumber(c.rpm) || c.rpm < 0 || c.rpm > 3000) throw new Refused("bad_request", "rpm is not a number from 0 to 3000");
        if (this.timedOut) throw new Refused("failed", "No valid setpoints arrive");
        this.bladeOn = true;
        this.bladeTarget = c.rpm;
        return {};
    }

    setLimits(limits: unknown): Json {
        if (!isObject(limits) || Object.keys(limits).length === 0) throw new Refused("bad_request", "limits is missing");
        const next = { ...this.limits };
        for (const [name, value] of Object.entries(limits)) {
            if (!(name in DEFAULT_LIMITS)) throw new Refused("bad_request", `Unknown limit ${name}`);
            if (value !== null && (!isNumber(value) || value < 0)) throw new Refused("bad_request", `Bad value for ${name}`);
            next[name] = value === null ? DEFAULT_LIMITS[name]! : value;
        }
        this.limits = next;
        this.send("state", this.state());
        return { ...next };
    }

    // ---- The certificate (§17.6) ----------------------------------------------

    private certPart(c: Json): Json {
        const { part, parts, data } = c;
        const whole = (v: unknown): v is number => Number.isInteger(v) && (v as number) >= 1 && (v as number) <= 8;
        const refuse = (code: string, message: string): never => {
            this.certParts = [];
            throw new Refused(code, message);
        };
        if (!whole(part) || !whole(parts) || part > parts) return refuse("bad_request", "Bad part or parts");
        if (typeof data !== "string" || data.length < 1 || data.length > 2048 || !/^[\t\n\r -~]+$/.test(data)) return refuse("bad_request", "Bad data");
        if (part === 1) {
            this.certParts = [];
            this.certCount = parts;
        }
        if (part !== this.certParts.length + 1 || parts !== this.certCount) return refuse("bad_request", "Part out of order");
        this.certParts.push(data);
        if (part < parts) return { part };
        const pem = this.certParts.join("");
        this.certParts = [];
        if (pem.length > MAX_CERT) return refuse("bad_request", "Too long");
        this.cert = { name: this.cert.name, pem, until: this.certUntil(pem) };
        this.send("state", this.state());
        return { cert_until: this.cert.until };
    }

    /** Checks key, certificates, pair and name; returns the end date. */
    private certUntil(pem: string): number {
        const bad = (message: string) => new Refused("bad_cert", message);
        const blocks = pem.match(/-----BEGIN CERTIFICATE-----[^-]+-----END CERTIFICATE-----/g) ?? [];
        if (!/^-----BEGIN [A-Z ]*PRIVATE KEY-----/.test(pem) || blocks.length === 0) throw bad("No key or no certificate");
        let leaf: X509Certificate;
        let fits: boolean;
        try {
            [leaf] = blocks.map((b) => new X509Certificate(b)) as [X509Certificate];
            fits = leaf.checkPrivateKey(createPrivateKey(pem.slice(0, pem.indexOf("-----BEGIN CERTIFICATE"))));
        } catch {
            throw bad("The key or a certificate can't be read");
        }
        if (!fits) throw bad("The key does not fit the certificate");
        if (leaf.checkHost(this.cert.name) === undefined) throw bad("The certificate is for another name");
        return Math.floor(Date.parse(leaf.validTo) / 1000);
    }

    // ---- Driving (§9) ----------------------------------------------------------

    private drive(d: unknown, side: Side): void {
        if (!isObject(d) || !isNumber(d.v) || !isNumber(d.w) || !isNumber(d.seq)) return;
        if (this.mode !== "manual" || this.control !== side) return;
        if (side === "server" && !(isNumber(d.time) && Math.abs(Date.now() / 1000 - d.time) <= SETPOINT_MAX_AGE_S)) return;
        if (this.lastSeq !== null && d.seq <= this.lastSeq) return;
        this.lastSeq = d.seq;
        this.setpoints++;
        this.lastSetpoint = performance.now();
        this.timedOut = false;
        const limit = Math.min(...[this.limits.manual!, this.limits.max!].map((l) => l || Infinity));
        const v = Math.max(-limit, Math.min(limit, d.v));
        const turn = (d.w * WHEEL_DISTANCE_M) / 2;
        const scale = Math.max(1, Math.max(Math.abs(v - turn), Math.abs(v + turn)) / limit);
        this.target = { left: (v - turn) / scale, right: (v + turn) / scale };
    }

    /** Motors and blade off. */
    private halt(): void {
        this.target = { left: 0, right: 0 };
        this.bladeOn = false;
        this.timedOut = true;
        this.lastSeq = null;
    }

    private enter(mode: Mode): void {
        this.halt();
        this.mode = mode;
        if (mode !== "manual") this.control = null;
        if (mode !== "fault") this.fault = null;
        this.send("state", this.state());
    }

    private tick(): void {
        const now = performance.now();
        const dt = (now - this.lastTick) / 1000;
        this.lastTick = now;
        if (this.mode === "manual" && !this.timedOut && now - this.lastSetpoint > SETPOINT_TIMEOUT_MS) {
            this.halt();
            this.event("drive_timeout", {});
        }
        this.left = towards(this.left, this.target.left, WHEEL_ACCEL * dt);
        this.right = towards(this.right, this.target.right, WHEEL_ACCEL * dt);
        const rpm = this.bladeOn ? this.bladeTarget : 0;
        this.bladeRpm = towards(this.bladeRpm, rpm, (rpm > this.bladeRpm ? BLADE_UP : BLADE_DOWN) * dt);

        if (now - this.lastServerTelemetry >= SERVER_TELEMETRY_MS[this.mode]) {
            this.lastServerTelemetry = now;
            this.sendTo("server", "telemetry", { time: Date.now() / 1000, boot: 1, metrics: this.metrics() });
        }
        const client = this.client;
        if (!client) return;
        if (now - this.lastHeard > LINK_LOST_MS) {
            this.disconnected(client);
            client.terminate();
            return;
        }
        if (!this.down && now - this.lastPing >= PING_MS) {
            this.lastPing = now;
            client.ping();
        }
        if (now - this.lastTelemetry >= TELEMETRY_MS) {
            this.lastTelemetry = now;
            this.sendTo("link", "telemetry", { time: null, boot: 1, metrics: this.metrics() });
        }
    }

    // ---- What it reports (§7) ----------------------------------------------------

    state(): Json {
        return {
            protocol: "0.7",
            boot: this.boot,
            firmware: "0.0.0-sim",
            previous: null,
            partition: "ota_0",
            mode: this.mode,
            control: this.control,
            paused: null,
            path: null,
            recording: null,
            fault: this.fault,
            speed_limit: this.limits,
            cert_until: this.cert.until,
            time: null,
        };
    }

    private metrics(): Json {
        return {
            "battery.v": 11.8 + this.battery * 0.009,
            "battery.pct": this.battery,
            "drive.left.speed": this.left,
            "drive.right.speed": this.right,
            "blade.on": this.bladeOn,
            "blade.rpm": Math.round(this.bladeRpm),
        };
    }

    private event(event: string, extra: Json): void {
        this.send("event", { time: null, boot: 1, seq: this.eventSeq++, event, ...extra });
    }

    /** Everything a test wants to look at. */
    snapshot() {
        const { mode, control, left, right, bladeOn, bladeTarget, bladeRpm, limits, commands, setpoints } = this;
        return { mode, control, left, right, bladeOn, bladeTarget, bladeRpm, limits, commands, setpoints, certUntil: this.cert.until, linkCertUntil: this.linkCertUntil, connected: this.client !== null };
    }
}

/** Serves the simulated mower as the real one does: `/link`, and 404 for the rest. */
export function serveSimMower(mower: SimMower) {
    return Bun.serve({
        port: 0,
        fetch(req, server) {
            if (new URL(req.url).pathname !== "/link") return new Response(null, { status: 404 });
            if (mower.down) return new Response(null, { status: 503 });
            // §17.2: another web page may not open the link. A client without Origin may.
            const origin = req.headers.get("origin");
            if (origin !== null && origin !== "https://app.rmx.lt") return new Response(null, { status: 403 });
            return server.upgrade(req) ? undefined : new Response(null, { status: 400 });
        },
        websocket: {
            open: (ws) => mower.connected(ws),
            message: (ws, text) => mower.received(ws, String(text)),
            pong: (ws) => mower.heard(ws),
            close: (ws) => mower.disconnected(ws),
        },
    });
}
