import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { serveSimMower, SimMower, type SimSocket } from "@/testing/simMower";
import { makeCert } from "@/testing/testCert";

// The simulated mower against wiki Mower-Protocol 0.4, §17 and the sections it names.

type Frame = { type: string; data: Record<string, unknown> };

class Client implements SimSocket {
    frames: Frame[] = [];
    closed: (number | undefined)[] = [];
    pings = 0;
    private ids = 0;
    private seq = 0;
    constructor(private readonly mower: SimMower) {
        mower.connected(this);
    }
    send = (text: string) => this.frames.push(JSON.parse(text) as Frame);
    ping = () => this.pings++;
    close = (code?: number) => this.closed.push(code);
    terminate = () => this.closed.push(undefined);

    raw = (text: string) => this.mower.received(this, text);
    /** Sends a command and returns its ack. */
    cmd(data: Record<string, unknown>) {
        this.raw(JSON.stringify({ type: "cmd", data: { id: `t-${++this.ids}`, ...data } }));
        return this.frames.findLast((f) => f.type === "cmd/ack")!.data;
    }
    drive(v: number, w = 0, seq = ++this.seq) {
        this.raw(JSON.stringify({ type: "drive", data: { seq, v, w } }));
    }
    of = (type: string) => this.frames.filter((f) => f.type === type).map((f) => f.data);
    get state() {
        return this.of("state").at(-1)!;
    }
}

const sleep = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms));

let mower: SimMower;
let client: Client;
beforeEach(() => {
    mower = new SimMower();
    client = new Client(mower);
});
afterEach(() => mower.stop());

describe("commands", () => {
    test("the state comes first, with the fields of the link", () => {
        expect(client.frames[0]).toMatchObject({ type: "state", data: { protocol: "0.7", mode: "idle", control: null, speed_limit: { max: 1, manual: 0.8 } } });
    });

    test("errors", () => {
        expect(client.cmd({ cmd: "ota" }).error).toBe("unknown_cmd");
        expect(client.cmd({ cmd: "stop", expires_at: 1 }).error).toBe("no_clock");
        expect(client.cmd({ cmd: "stop", id: "no spaces" })).toMatchObject({ id: "", error: "bad_request" });
        expect(client.cmd({ cmd: "manual_stop" }).error).toBe("wrong_mode");
        expect(client.cmd({ cmd: "blade", on: true, rpm: 100 }).error).toBe("wrong_mode");
        expect(client.cmd({ cmd: "clear_fault" }).error).toBe("wrong_mode");
        for (const limits of [undefined, {}, { max: -1 }, { top: 1 }]) expect(client.cmd({ cmd: "speed_limit", limits }).error).toBe("bad_request");
        expect(client.cmd({ cmd: "speed_limit", limits: { max: 0, manual: null } }).result).toMatchObject({ max: 0, manual: 0.8 });
    });

    test("the same id runs once and gets the same ack", () => {
        expect(client.cmd({ cmd: "manual_start", id: "x" }).state).toBe("done");
        expect(client.cmd({ cmd: "manual_start", id: "x" }).state).toBe("done");
        expect(mower.commands).toHaveLength(1);
    });

    test("frames that are no messages are ignored, and one that is too long closes the link", () => {
        for (const text of ["", "[]", "null", '{"type":"hello","data":{}}']) client.raw(text);
        expect(client.frames).toHaveLength(1);
        client.raw(" ".repeat(4097));
        expect(client.closed).toEqual([undefined]);
    });
});

describe("driving and the blade", () => {
    test("the blade needs an rpm and setpoints, and takes time", async () => {
        client.cmd({ cmd: "manual_start" });
        expect(client.cmd({ cmd: "blade", on: true, rpm: 500 }).error).toBe("failed");
        client.drive(0);
        for (const rpm of [undefined, -1, 3001, "fast"]) expect(client.cmd({ cmd: "blade", on: true, rpm }).error).toBe("bad_request");
        expect(client.cmd({ cmd: "blade", on: true, rpm: 3000 }).state).toBe("done");
        await sleep(200);
        expect(mower.bladeRpm).toBeWithin(100, 1000);
        expect(client.cmd({ cmd: "blade", on: false }).state).toBe("done");
    });

    test("0.4 s without a setpoint stops everything once, and the mode stays", async () => {
        client.cmd({ cmd: "manual_start" });
        client.drive(5);
        client.cmd({ cmd: "blade", on: true, rpm: 1000 });
        await sleep(300);
        expect(mower.left).toBeGreaterThan(0.3);
        expect(mower.left).toBeLessThanOrEqual(0.8);
        await sleep(900);
        expect(mower.snapshot()).toMatchObject({ mode: "manual", left: 0, bladeOn: false });
        expect(client.of("event").filter((e) => e.event === "drive_timeout")).toHaveLength(1);
        client.drive(0.1, 0, 1); // a lower seq counts after a timeout
        await sleep(100);
        expect(mower.left).toBeCloseTo(0.1);
        client.drive(0.5, 0, 1); // now it is an old one
        await sleep(100);
        expect(mower.left).toBeCloseTo(0.1);
    });

    test("telemetry 5 times per second, also in idle", async () => {
        await sleep(1050);
        expect(client.of("telemetry").length).toBeWithin(4, 7);
        const { metrics } = client.of("telemetry")[0]!;
        for (const name of ["battery.v", "battery.pct", "drive.left.speed", "drive.right.speed", "blade.on", "blade.rpm"]) expect(metrics).toHaveProperty([name]);
    });

    test("a fault stops, and is cleared when its cause is gone", () => {
        client.cmd({ cmd: "manual_start" });
        mower.detectFault("blade_stall", true);
        expect(client.state).toMatchObject({ mode: "fault", control: null, fault: { code: "blade_stall" } });
        expect(client.cmd({ cmd: "manual_start" }).error).toBe("wrong_mode");
        client.cmd({ cmd: "stop" });
        expect(mower.mode).toBe("fault");
        expect(client.cmd({ cmd: "clear_fault" }).error).toBe("blade_stall");
        mower.faultStays = false;
        expect(client.cmd({ cmd: "clear_fault" }).state).toBe("done");
        expect(client.state).toMatchObject({ mode: "idle", fault: null });
    });
});

describe("who is in control", () => {
    test("the server: only stop, clear_fault and speed_limit work", () => {
        mower.takenBy("server");
        for (const cmd of ["manual_start", "manual_stop", "blade"]) expect(client.cmd({ cmd, on: false }).error).toBe("not_in_control");
        client.drive(0.5);
        expect(mower.setpoints).toBe(0);
        expect(client.cmd({ cmd: "speed_limit", limits: { max: 1 } }).state).toBe("done");
        expect(client.cmd({ cmd: "stop" }).state).toBe("done");
        expect(client.state).toMatchObject({ mode: "idle", control: null });
    });

    test("a second client replaces the first, and the mower stops", () => {
        client.cmd({ cmd: "manual_start" });
        const second = new Client(mower);
        expect(client.closed).toEqual([4001]);
        expect(second.state).toMatchObject({ mode: "idle" });
        mower.disconnected(client); // its close event comes late
        expect(second.cmd({ cmd: "manual_start" }).state).toBe("done");
    });

    test("5 s without a sign of the client is a lost link", async () => {
        client.cmd({ cmd: "manual_start" });
        await sleep(4500);
        expect(mower.mode).toBe("manual");
        expect(client.pings).toBeGreaterThanOrEqual(4);
        await sleep(700);
        expect(mower.mode).toBe("idle");
        expect(client.closed).toEqual([undefined]);
    }, 8000);
});

test("the server's side: its own command ids and acks, no certificate, and no setpoints of an unknown age", () => {
    const frames: Frame[] = [];
    const server: SimSocket = { send: (text) => frames.push(JSON.parse(text) as Frame), ping() {}, close() {}, terminate() {} };
    const send = (type: string, data: Record<string, unknown>) => mower.received(server, JSON.stringify({ type, data }));
    const acks = () => frames.filter((f) => f.type === "cmd/ack").map((f) => f.data);
    mower.serverConnected(server);
    expect(frames[0]).toMatchObject({ type: "state", data: { mode: "idle" } });

    client.cmd({ id: "same", cmd: "speed_limit", limits: { max: 1 } });
    expect(acks()).toHaveLength(0);
    send("cmd", { id: "same", cmd: "manual_start" });
    expect(acks()).toMatchObject([{ id: "same", cmd: "manual_start", state: "done" }]);
    expect(client.state).toMatchObject({ mode: "manual", control: "server" });
    expect(client.cmd({ cmd: "manual_stop" }).error).toBe("not_in_control");
    send("cmd", { id: "c", cmd: "cert", part: 1, parts: 1, data: "x" });
    expect(acks().at(-1)).toMatchObject({ error: "unknown_cmd" });

    const now = Date.now() / 1000;
    for (const time of [now - 1.5, now + 1.5, null, undefined]) send("drive", { seq: 1, time, v: 0.5, w: 0 });
    expect(mower.setpoints).toBe(0);
    send("drive", { seq: 1, time: now, v: 0.5, w: 0 });
    expect(mower.setpoints).toBe(1);

    mower.disconnected(client); // the side that is not in control
    expect(mower.mode).toBe("manual");
});

test("only /link, and only for the app's origin", async () => {
    const server = serveSimMower(mower);
    const get = (path: string, headers = {}) => fetch(`http://127.0.0.1:${server.port}${path}`, { headers }).then((r) => r.status);
    expect(await get("/")).toBe(404);
    expect(await get("/link", { origin: "https://evil.example" })).toBe(403);
    await server.stop(true);
});

test("a certificate comes in order, whole, for this mower, and not while it drives", async () => {
    const { pem, cert_until } = await makeCert(30);
    const other = await makeCert(30);
    const cert = (part: unknown, parts: unknown, data: unknown) => client.cmd({ cmd: "cert", part, parts, data });
    for (const [part, parts, data] of [[0, 1, "x"], [1, 9, "x"], [2, 1, "x"], [1, 1, ""], [1, 1, "x".repeat(2049)], [1, 1, "ą"], [2, 2, "x"]]) expect(cert(part, parts, data).error).toBe("bad_request");
    expect(cert(1, 1, "no certificate").error).toBe("bad_cert");
    const key = other.pem.slice(0, other.pem.indexOf("-----BEGIN CERTIFICATE"));
    expect(cert(1, 1, key + pem.slice(pem.indexOf("-----BEGIN CERTIFICATE")))).toMatchObject({ error: "bad_cert", message: "The key does not fit the certificate" });

    const half = pem.length >> 1;
    expect(cert(1, 2, pem.slice(0, half)).result).toEqual({ part: 1 });
    client.cmd({ cmd: "manual_start" });
    expect(cert(2, 2, pem.slice(half)).error).toBe("wrong_mode");
    client.cmd({ cmd: "stop" });
    expect(cert(1, 2, pem.slice(0, half)).result).toEqual({ part: 1 });
    expect(cert(2, 2, pem.slice(half)).result).toEqual({ cert_until });
    expect(client.state.cert_until).toBe(cert_until);

    // Parts do not outlive the link.
    cert(1, 2, pem.slice(0, half));
    const second = new Client(mower);
    expect(second.cmd({ cmd: "cert", part: 2, parts: 2, data: pem.slice(half) }).error).toBe("bad_request");
});
