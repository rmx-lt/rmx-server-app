import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import type { FetchNewerCert } from "@/data/mower/certificate";
import { MowerControl } from "@/data/mower/control";
import { WifiChannel, linkUrl } from "@/data/mower/wifiChannel";
import { serveSimMower, SimMower } from "@/testing/simMower";
import { makeCert } from "@/testing/testCert";

// The control interface drives the simulated mower over a real WebSocket.

let mower: SimMower;
let server: ReturnType<typeof serveSimMower>;
let control: MowerControl;
const others: MowerControl[] = [];

const connect = (fetchNewerCert: FetchNewerCert = async () => null) =>
    new MowerControl((handlers) => new WifiChannel(`ws://127.0.0.1:${server.port}/link`, handlers), fetchNewerCert);
const now = () => control.store.getState();
const sleep = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms));

async function until(what: string, done: () => boolean, ms = 4000): Promise<void> {
    const end = Date.now() + ms;
    while (!done()) {
        if (Date.now() > end) throw new Error(`not in ${ms} ms: ${what}`);
        await sleep(10);
    }
}

async function drive(maxSpeed = 0.5): Promise<void> {
    control.setMaxSpeed(maxSpeed);
    await until("connected", () => now().state !== null);
    await control.start();
    await until("driving", () => now().driving);
}

const bladeCommands = () => mower.commands.filter((c) => c.cmd === "blade");

beforeEach(() => {
    mower = new SimMower();
    server = serveSimMower(mower);
    control = connect();
    control.open();
});

afterEach(async () => {
    control.close();
    for (const c of others.splice(0)) c.close();
    mower.stop();
    await server.stop(true);
});

describe("driving", () => {
    test("connects, starts, drives and stops", async () => {
        await drive();
        expect(now().state).toMatchObject({ mode: "manual", control: "link" });
        control.steer(0, 1);
        await until("both wheels at the maximum", () => mower.left > 0.49 && mower.right > 0.49);
        await until("telemetry", () => Number(now().metrics["drive.left.speed"]) > 0.49);
        control.steer(0, 0);
        await until("the wheels stand", () => mower.left === 0 && mower.right === 0);
        expect(now().driving).toBe(true);
        control.stop();
        expect(now().driving).toBe(false);
        await until("idle", () => now().state?.mode === "idle");
    });

    test("sends 10 setpoints per second, zeros too", async () => {
        await drive();
        const before = mower.setpoints;
        await sleep(1000);
        expect(mower.setpoints - before).toBeWithin(8, 12);
        expect(mower.snapshot()).toMatchObject({ mode: "manual", left: 0, right: 0 });
    });

    test("a rejected command says why, and the mower stays still", async () => {
        await until("connected", () => now().state !== null);
        mower.detectFault("motor_stall", true);
        await until("fault", () => now().state?.mode === "fault");
        await control.start();
        expect(now().message).toContain("current mode");
        expect(now().driving).toBe(false);
        control.clearFault();
        await until("the reason", () => now().message?.includes("still there") ?? false);
        mower.faultStays = false;
        control.clearFault();
        await until("idle", () => now().state?.mode === "idle");
        expect(now().message).toBeNull();
        await sleep(300);
        expect(mower.setpoints).toBe(0);
    });

    test("the server is in control: no setpoints, and stop takes over", async () => {
        await until("connected", () => now().state !== null);
        mower.serverStarts();
        await until("the server drives", () => now().state?.control === "server");
        await control.start();
        expect(now().message).toContain("server controls");
        control.setVisible(false); // not our mower: a hidden page does not stop it
        control.setVisible(true);
        await sleep(200);
        expect(mower.mode).toBe("manual");
        expect(mower.setpoints).toBe(0);
        control.stop();
        await until("idle", () => now().state?.mode === "idle");
        await control.start();
        await until("driving", () => now().driving);
    });
});

describe("the connection", () => {
    for (const silent of [false, true]) {
        test(`a lost link (${silent ? "silent" : "broken"}) comes back, and the mower waits for the user`, async () => {
            await drive();
            control.steer(0, 1);
            await until("moving", () => mower.left > 0.2);
            mower.wifiDown(silent);
            await until("the app knows", () => now().link === "connecting");
            expect(now()).toMatchObject({ driving: false, state: null });
            await until("the mower stands", () => mower.left === 0);
            mower.wifiUp();
            await until("connected again", () => now().state !== null);
            expect(now().state?.mode).toBe("idle");
            const before = mower.setpoints;
            control.steer(0, 1);
            await sleep(400);
            expect(mower.setpoints).toBe(before);
            expect(mower.left).toBe(0);
            control.steer(0, 0);
            await control.start();
            await until("driving again", () => now().driving);
        }, 15_000);
    }

    test("a hidden page stops the mower; visible again it waits for the user", async () => {
        await drive();
        control.startBlade();
        await until("blade on", () => mower.bladeOn);
        control.steer(0, 1);
        control.setVisible(false);
        await until("idle", () => mower.mode === "idle");
        expect(mower.commands.at(-1)).toMatchObject({ cmd: "stop" });
        expect(mower.bladeOn).toBe(false);
        const before = mower.setpoints;
        await sleep(300);
        expect(mower.setpoints).toBe(before);
        control.setVisible(true);
        await sleep(300);
        expect(mower).toMatchObject({ mode: "idle", setpoints: before });
    });

    test("a hidden page does not connect, and a visible one connects at once", async () => {
        await until("connected", () => now().state !== null);
        control.setVisible(false);
        mower.wifiDown();
        await until("lost", () => now().link === "connecting");
        mower.wifiUp();
        await sleep(1800);
        expect(now().link).toBe("connecting");
        control.setVisible(true);
        await until("connected", () => now().state !== null, 500);
    });

    test("another device takes the link: this one waits for the user", async () => {
        await drive();
        const other = connect();
        others.push(other);
        other.open();
        await until("replaced", () => now().link === "replaced");
        expect(now().driving).toBe(false);
        control.setVisible(false);
        control.setVisible(true);
        await sleep(1800);
        expect(now().link).toBe("replaced");
        expect(other.store.getState()).toMatchObject({ link: "open", state: { mode: "idle" } });
        control.open();
        await until("connected", () => now().state !== null);
        await until("the other one waits", () => other.store.getState().link === "replaced");
    });

    test("leaving the screen stops the mower", async () => {
        await drive();
        control.close();
        await until("stop", () => mower.commands.at(-1)?.cmd === "stop" && mower.mode === "idle");
    });

    test("the address is the mower's public name", () => {
        expect(linkUrl("mower-01")).toBe("wss://mower-01.direct.rmx.lt/link");
    });
});

describe("the blade", () => {
    test("follows the slider, with few commands, and gets the last value", async () => {
        await drive();
        control.setBladeRpm(500);
        await sleep(100);
        expect(bladeCommands()).toHaveLength(0); // the slider alone starts nothing
        control.startBlade();
        await until("blade on", () => now().metrics["blade.on"] === true);
        for (let rpm = 500; rpm <= 2500; rpm += 20) {
            control.setBladeRpm(rpm);
            await sleep(5);
        }
        await until("the last value", () => mower.bladeTarget === 2500);
        expect(bladeCommands().length).toBeLessThan(10);
        await until("the speed", () => now().metrics["blade.rpm"] === 2500);
        control.steer(0, 1);
        control.steer(0, 0);
        expect(mower.bladeOn).toBe(true);
        control.stopBlade();
        control.setBladeRpm(1000);
        await until("blade off", () => now().metrics["blade.on"] === false);
        await sleep(400);
        expect(mower.bladeOn).toBe(false);
        expect(now().driving).toBe(true);
    });

    test("after it went off by itself, the slider does not start it", async () => {
        await drive();
        control.setBladeRpm(800);
        control.startBlade();
        await until("blade on", () => now().metrics["blade.on"] === true);
        mower.bladeOn = false;
        await until("blade off", () => now().metrics["blade.on"] === false);
        control.setBladeRpm(900);
        await sleep(400);
        expect(mower.bladeOn).toBe(false);
    });
});

describe("the limits of the mower", () => {
    const limitCommands = () => mower.commands.filter((c) => c.cmd === "speed_limit");

    test("are raised to the slider once, and never to 0", async () => {
        await drive(0.5);
        expect(limitCommands()).toHaveLength(0);
        for (let v = 0.5; v <= 1.5; v += 0.05) control.setMaxSpeed(v);
        control.setMaxSpeed(1.5);
        await until("raised", () => mower.limits.max === 1.5 && mower.limits.manual === 1.5);
        expect(limitCommands()).toHaveLength(1);
        control.steer(0, 1);
        await until("1.5 m/s", () => mower.left > 1.49);
        control.setMaxSpeed(0);
        await until("still", () => mower.left === 0);
        await sleep(500);
        expect(limitCommands()).toHaveLength(1);
        expect(mower.limits).toMatchObject({ max: 1.5, manual: 1.5, edge: 0.3 });
    });

    test("that are 0 (no limit) stay", async () => {
        mower.limits = { ...mower.limits, max: 0, manual: 0.8 };
        await drive(1.2);
        await until("raised", () => mower.limits.manual === 1.2);
        expect(limitCommands()[0]!.limits).toEqual({ manual: 1.2 });
    });
});

describe("the certificate of the link", () => {
    const DAY = 86400;
    const inDays = (days: number) => Math.floor(Date.now() / 1000) + days * DAY;
    const certCommands = () => mower.commands.filter((c) => c.cmd === "cert");

    /** Connects anew, to a mower whose certificate ends in `days`, with a server that answers with `answer`. Returns that end. */
    async function meet(days: number, answer: FetchNewerCert): Promise<number> {
        control.close();
        await until("the old one left", () => !mower.snapshot().connected);
        const end = (mower.cert.until = inDays(days));
        control = connect(answer);
        control.open();
        await until("connected", () => now().state !== null);
        return end;
    }

    test("an older one is replaced without a word, and the next connection uses the new one", async () => {
        const fresh = await makeCert(60);
        // The server as it is: only what ends later than the mower's.
        const asked: number[] = [];
        const answer: FetchNewerCert = async (after) => {
            asked.push(after);
            return fresh.cert_until > after ? fresh : null;
        };
        const old = await meet(5, answer);
        await until("the new one", () => now().state?.cert_until === fresh.cert_until);
        expect(mower.cert.pem).toBe(fresh.pem);
        expect(now()).toMatchObject({ message: null, certEnds: null, link: "open" });
        expect(mower.linkCertUntil).toBe(old);
        mower.wifiDown();
        await until("lost", () => now().link === "connecting");
        mower.wifiUp();
        await until("connected again", () => now().state !== null);
        expect(mower.linkCertUntil).toBe(fresh.cert_until);
        await sleep(200);
        expect(asked).toEqual([old, fresh.cert_until]);
        expect(certCommands().filter((c) => c.part === 1)).toHaveLength(1);
        expect(JSON.stringify(mower.commands)).not.toContain("KEY");
    });

    test("a long one goes in parts, in order", async () => {
        const fresh = await makeCert(60);
        // As with the intermediate certificates of a real one.
        const cert = fresh.pem.slice(fresh.pem.indexOf("-----BEGIN CERTIFICATE"));
        const long = { ...fresh, pem: fresh.pem + cert.repeat(5) };
        await meet(20, async () => long);
        await until("the new one", () => mower.cert.until === fresh.cert_until);
        const parts = Math.ceil(long.pem.length / 2048);
        expect(parts).toBeGreaterThan(1);
        expect(certCommands().map((c) => [c.part, c.parts])).toEqual(Array.from({ length: parts }, (_, i) => [i + 1, parts]));
        expect(mower.cert.pem).toBe(long.pem);
    });

    test("while the user drives, it waits", async () => {
        const fresh = await makeCert(60);
        let answer = (): void => {};
        await meet(5, () => new Promise((resolve) => (answer = () => resolve(fresh))));
        await control.start();
        await until("driving", () => now().driving);
        answer();
        await sleep(300);
        expect(certCommands()).toHaveLength(0);
        expect(now().driving).toBe(true);
        control.stop();
        await until("asked again", () => {
            answer();
            return mower.cert.until === fresh.cert_until;
        });
    });

    test("a failure shows only when less than 14 days are left", async () => {
        const broken: FetchNewerCert = () => Promise.reject(new Error("no internet"));
        await meet(20, broken);
        await sleep(200);
        expect(now()).toMatchObject({ certEnds: null, message: null });
        await meet(13, broken);
        await until("the warning", () => now().certEnds === mower.cert.until);
        expect(now().message).toBeNull();
    });

    test("the mower keeps its own when the new one is for another name", async () => {
        const wrong = await makeCert(60, "mower-02.direct.rmx.lt");
        const old = await meet(5, async () => wrong);
        await until("the warning", () => now().certEnds === old);
        expect(mower.cert).toMatchObject({ until: old, pem: null });
    });
});
