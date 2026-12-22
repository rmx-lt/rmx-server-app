import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import type { FetchNewerCert } from "@/data/mower/certificate";
import { MowerControl } from "@/data/mower/control";
import { linkUrl, WifiChannel } from "@/data/mower/wifiChannel";
import { serveSimMower, SimMower } from "@/testing/simMower";
import { makeCert } from "@/testing/testCert";

// What only the direct link has: its address and its certificate. The driving is in control.test.ts.

let mower: SimMower;
let http: ReturnType<typeof serveSimMower>;
let control: MowerControl | undefined;
/** Every end date that the mower reported. */
let ends: number[];

const now = () => control!.store.getState();
const sleep = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms));

async function until(what: string, done: () => boolean, ms = 4000): Promise<void> {
    const end = Date.now() + ms;
    while (!done()) {
        if (Date.now() > end) throw new Error(`not in ${ms} ms: ${what}`);
        await sleep(10);
    }
}

beforeEach(() => {
    mower = new SimMower();
    http = serveSimMower(mower);
    ends = [];
});

afterEach(async () => {
    control?.close();
    control = undefined;
    mower.stop();
    await http.stop(true);
});

test("the address is the mower's public name", () => {
    expect(linkUrl("mower-01")).toBe("wss://mower-01.direct.rmx.lt/link");
});

describe("the certificate of the link", () => {
    const DAY = 86400;
    const inDays = (days: number) => Math.floor(Date.now() / 1000) + days * DAY;
    const certCommands = () => mower.commands.filter((c) => c.cmd === "cert");

    /** Connects anew, to a mower whose certificate ends in `days`, with a server that answers with `answer`. Returns that end. */
    async function meet(days: number, fetchNewer: FetchNewerCert): Promise<number> {
        control?.close();
        await until("the old one left", () => !mower.snapshot().connected);
        const end = (mower.cert.until = inDays(days));
        control = new MowerControl((handlers) => new WifiChannel(`ws://127.0.0.1:${http.port}/link`, handlers, { fetchNewer, onUntil: (until) => ends.push(until) }));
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
        await until("the new one", () => ends.at(-1) === fresh.cert_until);
        expect(mower.cert.pem).toBe(fresh.pem);
        expect(now()).toMatchObject({ message: null, notice: null, link: "open" });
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
        await control!.start();
        await until("driving", () => now().driving);
        answer();
        await sleep(300);
        expect(certCommands()).toHaveLength(0);
        expect(now().driving).toBe(true);
        control!.stop();
        await until("asked again", () => {
            answer();
            return mower.cert.until === fresh.cert_until;
        });
    });

    test("a failure shows only when less than 14 days are left", async () => {
        const broken: FetchNewerCert = () => Promise.reject(new Error("no internet"));
        await meet(20, broken);
        await sleep(200);
        expect(now()).toMatchObject({ notice: null, message: null });
        await meet(13, broken);
        await until("the warning", () => now().notice?.includes(`ends on ${new Date(mower.cert.until! * 1000).toLocaleDateString()}`) ?? false);
        expect(now().message).toBeNull();
    });

    test("the mower keeps its own when the new one is for another name", async () => {
        const wrong = await makeCert(60, "mower-02.direct.rmx.lt");
        const old = await meet(5, async () => wrong);
        await until("the warning", () => now().notice !== null);
        expect(mower.cert).toMatchObject({ until: old, pem: null });
    });
});
