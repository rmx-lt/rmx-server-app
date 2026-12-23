import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { AutoChannel } from "@/data/mower/autoChannel";
import type { ChannelHandlers, MowerChannel } from "@/data/mower/channel";
import { MowerControl } from "@/data/mower/control";
import { ServerChannel } from "@/data/mower/serverChannel";
import { serveSimServer, SimServer } from "@/data/mower/testing/simServer";
import { WifiChannel } from "@/data/mower/wifiChannel";
import { serveSimMower, SimMower, type Side } from "@/testing/simMower";

// The control interface drives the simulated mower over a real WebSocket: the
// same steps over the direct link and through the server (a simulated one).

interface Rig {
    connect(handlers: ChannelHandlers): MowerChannel;
    lose(silent: boolean): void;
    restore(): void;
    stop(): Promise<void>;
}

interface Kind {
    name: string;
    side: Side;
    other: Side;
    /** What the user reads about the other side. */
    otherSide: string;
    /** The mode of the mower after the connection was lost while it drove (§5.1). */
    modeAfterLoss: "idle" | "manual";
    serve(mower: SimMower): Rig;
}

const LINK: Kind = {
    name: "the direct link",
    side: "link",
    other: "server",
    otherSide: "The server",
    modeAfterLoss: "idle",
    serve(mower) {
        const http = serveSimMower(mower);
        return {
            connect: (handlers) => new WifiChannel(`ws://127.0.0.1:${http.port}/link`, handlers, { fetchNewer: async () => null, onUntil() {} }),
            lose: (silent) => mower.wifiDown(silent),
            restore: () => mower.wifiUp(),
            stop: () => http.stop(true),
        };
    },
};

const SERVER: Kind = {
    name: "the server",
    side: "server",
    other: "link",
    otherSide: "A phone on the mower's Wi-Fi",
    modeAfterLoss: "manual",
    serve(mower) {
        const sim = (server = new SimServer(mower));
        const http = serveSimServer(sim);
        return {
            connect: (handlers) => new ServerChannel(`ws://127.0.0.1:${http.port}`, "mower-01", handlers),
            lose: (silent) => sim.goDown(silent),
            restore: () => sim.goUp(),
            stop: async () => {
                sim.stop();
                await http.stop(true);
            },
        };
    },
};

let kind: Kind;
let mower: SimMower;
let rig: Rig;
let control: MowerControl;
let server: SimServer;
const others: MowerControl[] = [];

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

const setUp = (k: Kind) => () => {
    kind = k;
    mower = new SimMower();
    rig = kind.serve(mower);
    control = new MowerControl(rig.connect);
    control.open();
};

/** A second screen on the same connection. */
function openOther(): MowerControl {
    const other = new MowerControl(rig.connect);
    others.push(other);
    other.open();
    return other;
}

afterEach(async () => {
    control.close();
    for (const c of others.splice(0)) c.close();
    mower.stop();
    await rig.stop();
});

for (const k of [LINK, SERVER]) {
    describe(`over ${k.name}:`, () => {
        beforeEach(setUp(k));

        describe("driving", () => {
            test("connects, starts, drives and stops", async () => {
                await drive();
                expect(now().state).toMatchObject({ mode: "manual", control: "this" });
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

            test("Start right after Stop drives, also when an old state comes in between", async () => {
                let old = () => {};
                control.close();
                control = new MowerControl((handlers) => {
                    old = () => handlers.onState(now().state!);
                    return rig.connect(handlers);
                });
                control.open();
                await drive();
                control.stop();
                expect(now().canStart).toBe(true);
                const started = control.start();
                old(); // the mower still says `manual`
                expect(now().driving).toBe(false);
                await started;
                await until("driving", () => now().driving);
                await sleep(300);
                expect(now()).toMatchObject({ driving: true, otherDriver: null });
                control.steer(0, 1);
                await until("the wheels turn", () => mower.left > 0.4);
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

            test("the other side is in control: no setpoints, and stop takes over", async () => {
                await until("connected", () => now().state !== null);
                mower.takenBy(kind.other);
                await until("the other side drives", () => now().state?.control === "other");
                expect(now()).toMatchObject({ otherDriver: kind.otherSide, canStart: false });
                await control.start();
                expect(now().message).toBe(`${kind.otherSide} controls the mower. Press Stop to take over.`);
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
                    rig.lose(silent);
                    await until("the app knows", () => now().link === "connecting");
                    expect(now()).toMatchObject({ driving: false, state: null });
                    await until("the mower stands", () => mower.left === 0);
                    rig.restore();
                    await until("connected again", () => now().state !== null);
                    expect(now()).toMatchObject({ state: { mode: kind.modeAfterLoss }, driving: false, canStart: true, otherDriver: null });
                    const before = mower.setpoints;
                    control.steer(0, 1);
                    await sleep(400);
                    expect(mower.setpoints).toBe(before);
                    expect(mower.left).toBe(0);
                    control.steer(0, 0);
                    await control.start();
                    await until("driving again", () => now().driving);
                    control.steer(0, 1);
                    await until("moving again", () => mower.left > 0.2);
                }, 15_000);
            }

            test("a hidden page stops the mower; visible again it waits for the user", async () => {
                await drive();
                control.startBlade();
                await until("blade on", () => mower.bladeOn);
                control.steer(0, 1);
                control.setVisible(false);
                await until("idle", () => mower.mode === "idle");
                expect(mower.commands.map((c) => c.cmd)).toEqual(["manual_start", "blade", "stop"]);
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
                rig.lose(false);
                await until("lost", () => now().link === "connecting");
                rig.restore();
                await sleep(1800);
                expect(now().link).toBe("connecting");
                control.setVisible(true);
                await until("connected", () => now().state !== null, 500);
            });

            test("leaving the screen stops the mower", async () => {
                const calls: string[] = [];
                control.close();
                control = new MowerControl((handlers) => {
                    const channel = rig.connect(handlers);
                    const { send, close } = channel;
                    channel.send = (command) => (calls.push(command.cmd), send.call(channel, command));
                    channel.close = () => (calls.push("close"), close.call(channel));
                    return channel;
                });
                control.open();
                await drive();
                control.steer(0, 1);
                await until("the wheels turn", () => mower.left > 0.4);
                control.close();
                // Not what arrives: the WebSocket of Bun can lose a message just before its close. Chrome does not.
                expect(calls.slice(-2)).toEqual(["stop", "close"]);
                await until("the wheels stand", () => mower.left === 0 && mower.right === 0, 1000);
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
                mower.setLimits({ max: 0, manual: 0.8 });
                await until("no limit", () => now().state?.speed_limit.max === 0);
                await drive(1.2);
                await until("raised", () => mower.limits.manual === 1.2);
                expect(limitCommands()[0]!.limits).toEqual({ manual: 1.2 });
            });
        });

        test("the condition of the mower, also while it drives; an old firmware says so", async () => {
            await until("connected", () => now().state !== null);
            expect(await control.ask("network")).toMatchObject({ lte: { rssi: -71 } });
            await drive();
            for (const cmd of ["status", "tasks", "memory", "geometry"] as const) expect(Object.keys(await control.ask(cmd)).length).toBeGreaterThan(1);
            expect(now().driving).toBe(true);
            await expect(control.ask("restart")).rejects.toThrow("current mode");
            mower.oldFirmware = true;
            await expect(control.ask("status")).rejects.toThrow("The firmware of the mower is too old for this.");
            control.stop();
            await until("idle", () => now().state?.mode === "idle");
            await control.ask("restart");
            await until("it restarted", () => mower.boot === 2);
            await until("connected again", () => now().state?.mode === "idle");
        });

        test("after a stop, the old speeds and the blade are not shown any more", async () => {
            await drive();
            control.startBlade();
            control.steer(0, 1);
            await until("telemetry", () => now().metrics["blade.on"] === true && Number(now().metrics["drive.left.speed"]) > 0.2);
            const values: unknown[] = [];
            const unsubscribe = control.store.subscribe((s) => s.state?.mode === "idle" && values.push(s.metrics["blade.on"]));
            control.stop();
            await until("idle", () => now().state?.mode === "idle");
            unsubscribe();
            expect(values.length).toBeGreaterThan(0);
            expect(values).not.toContain(true);
            expect(now().metrics["battery.v"]).toBeGreaterThan(0);
        });
    });
}

describe("only the direct link", () => {
    beforeEach(setUp(LINK));

    test("another device takes the link: this one waits for the user", async () => {
        await drive();
        const other = openOther();
        await until("replaced", () => now().link === "waiting");
        expect(now()).toMatchObject({ driving: false, detail: "Another device uses the mower" });
        control.setVisible(false);
        control.setVisible(true);
        await sleep(1800);
        expect(now().link).toBe("waiting");
        expect(other.store.getState()).toMatchObject({ link: "open", state: { mode: "idle" } });
        control.open();
        await until("connected", () => now().state !== null);
        await until("the other one waits", () => other.store.getState().link === "waiting");
    });
});

describe("only the server: several screens share the connection", () => {
    beforeEach(setUp(SERVER));

    test("the second screen does not stop the first by itself, and takes over with Stop", async () => {
        const other = openOther();
        await until("both connected", () => other.store.getState().state !== null);
        await drive();
        await until("the other one sees it", () => other.store.getState().otherDriver === "Another screen");
        expect(other.store.getState()).toMatchObject({ driving: false, canStart: false });
        other.setVisible(false);
        other.setVisible(true);
        await sleep(300);
        expect(now().driving).toBe(true);
        expect(mower.mode).toBe("manual");
        other.stop();
        await until("the first one is out", () => !now().driving && now().canStart);
        await other.start();
        await until("the second one drives", () => other.store.getState().driving);
        expect(now().otherDriver).toBe("Another screen");
    });

    test("two screens press Start together: one drives, and the other one does not stop it", async () => {
        const other = openOther();
        await until("both connected", () => now().state !== null && other.store.getState().state !== null);
        const both = [control.start(), other.start()];
        await Promise.all(both);
        await until("the first one drives", () => now().driving);
        expect(other.store.getState()).toMatchObject({ driving: false, canStart: false, otherDriver: "Another screen" });
        other.setVisible(false);
        await sleep(300);
        expect(now().driving).toBe(true);
    });

    test("the drive that another screen took while the connection was lost is not ours any more", async () => {
        await drive();
        const other = openOther();
        await until("the other one is connected", () => other.store.getState().state !== null);
        // Only this screen loses the server.
        control.setVisible(false);
        await until("idle", () => mower.mode === "idle");
        control.setVisible(true);
        await drive();
        for (const socket of server.sockets().slice(0, 1)) socket.terminate();
        await until("lost", () => now().link === "connecting");
        other.stop();
        await other.start();
        await until("connected again", () => now().state !== null);
        await until("the other one drives", () => now().otherDriver === "Another screen");
        expect(now()).toMatchObject({ driving: false, canStart: false });
        control.setVisible(false);
        await sleep(300);
        expect(mower.mode).toBe("manual");
    });

    test("the server is there, but it does not reach the mower", async () => {
        await drive();
        control.steer(0, 1);
        await until("moving", () => mower.left > 0.2);
        server.mowerOffline = true;
        await until("the app knows", () => now().link === "connecting");
        expect(now()).toMatchObject({ detail: "The server can't reach the mower now", driving: false });
        server.mowerOffline = false;
        await until("open again", () => now().state !== null);
        expect(now()).toMatchObject({ driving: false, canStart: true, detail: null });
    });
});

describe("the app chooses the connection", () => {
    let link: Rig;
    let net: Rig;

    beforeEach(() => {
        mower = new SimMower();
        link = LINK.serve(mower);
        net = SERVER.serve(mower);
        rig = {
            connect: (handlers) => new AutoChannel(handlers, link.connect, net.connect),
            lose() {},
            restore() {},
            stop: async () => {
                await link.stop();
                await net.stop();
            },
        };
        control = new MowerControl(rig.connect);
    });

    const via = () => (now().state === null ? null : now().detail);

    test("the Wi-Fi when it is there, else the server, and back when the mower stands", async () => {
        control.open();
        await until("the Wi-Fi", () => via() === "over its Wi-Fi");
        await drive();
        expect(mower.control).toBe("link");
        control.steer(0, 1);
        await until("moving", () => mower.left > 0.2);
        mower.wifiDown();
        await until("the server", () => via() === "over the server");
        expect(now().driving).toBe(false);
        await until("the mower stands", () => mower.left === 0);

        await until("Start works", () => now().canStart);
        await control.start();
        await until("driving over the server", () => now().driving && mower.control === "server");
        mower.wifiUp();
        await sleep(3500);
        expect(now()).toMatchObject({ driving: true, detail: "over the server" }); // never while it drives
        expect(mower.snapshot().connected).toBe(false); // and another phone keeps its link
        control.stop();
        await until("the Wi-Fi again", () => via() === "over its Wi-Fi", 8000);
        await drive();
        expect(mower.control).toBe("link");
    }, 30_000);

    test("another phone takes the link: the app goes on over the server, and does not take the link back", async () => {
        control.open();
        await until("the Wi-Fi", () => via() === "over its Wi-Fi");
        const phone = new MowerControl(link.connect);
        others.push(phone);
        phone.open();
        await until("the server", () => via() === "over the server");
        await phone.start();
        await until("the phone drives", () => phone.store.getState().driving);
        await until("the app sees it", () => now().otherDriver === "A phone on the mower's Wi-Fi");
        await sleep(2000);
        expect(phone.store.getState().driving).toBe(true);
        // Stop works from both sides.
        control.stop();
        await until("the phone is out", () => !phone.store.getState().driving && mower.mode === "idle");
        await control.start();
        await until("the app drives", () => now().driving && mower.control === "server");
        phone.stop();
        await until("the app is out", () => !now().driving && mower.mode === "idle");
    }, 15_000);

    test("neither is there", async () => {
        net.lose(false);
        mower.wifiDown();
        control.open();
        await sleep(300);
        expect(now()).toMatchObject({ link: "connecting", state: null, canStart: false });
        await control.start();
        expect(now().message).toBe("Not connected to the mower.");
        net.restore();
        await until("the server", () => via() === "over the server");
    }, 10_000);
});
