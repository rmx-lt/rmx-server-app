/**
 * The page that gives a mower its access, in a real browser on a phone and on
 * a laptop: a first setup and one after the access ended, without a mouse, and
 * what can go wrong. With the real server, database and broker, and the
 * simulated mower (`devsim enroll`). `bun run e2e:approve` needs Go and the
 * compose stack (wiki Server-App, "Browser test").
 */

import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, test } from "bun:test";
import { SQL } from "bun";
import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { Browser, until, type Size } from "./browser";

const SIZES: Size[] = [
    { name: "phone", width: 390, height: 664, touch: true },
    { name: "laptop", width: 1280, height: 720, touch: false },
];
const ROOT = join(import.meta.dir, "../..");
const EXE = process.platform === "win32" ? ".exe" : "";
const PASSWORD = "e2e-password-123";
const run = crypto.randomUUID().slice(0, 8);
// The broker knows a device by its name, and other tests can run now.
const FIRST = `e2e-${run}-1`;
const SECOND = `e2e-${run}-2`;

let dir = "";
let sql: SQL;
let admin: SQL;
const running: Bun.Subprocess[] = [];

/** The settings of the server from .env, as the Go programs read them. */
async function settings(): Promise<Record<string, string>> {
    const file = Bun.file(join(ROOT, ".env"));
    const text = await ((await file.exists()) ? file : Bun.file(join(ROOT, ".env.example"))).text();
    const own = Object.fromEntries([...text.matchAll(/^([A-Z_]+)=(.*)$/gm)].map((m) => [m[1]!, m[2]!.trim()]));
    return { ...own, ...(process.env as Record<string, string>) };
}

function start(cmd: string[], env: Record<string, string>, cwd = ROOT): Bun.Subprocess {
    const p = Bun.spawn(cmd, { cwd, env, stdout: Bun.file(join(dir, `${running.length}.log`)), stderr: "inherit" });
    running.push(p);
    return p;
}

async function finish(cmd: string[], env: Record<string, string>, stdin = ""): Promise<void> {
    const p = Bun.spawn(cmd, { cwd: ROOT, env, stdin: new Blob([stdin]), stdout: "ignore", stderr: "pipe" });
    if ((await p.exited) !== 0) throw new Error(`${cmd.join(" ")}: ${await new Response(p.stderr).text()}`);
}

async function freePort(): Promise<number> {
    const s = Bun.serve({ port: 0, fetch: () => new Response() });
    const port = s.port!;
    await s.stop(true);
    return port;
}

const answers = (url: string) => () => fetch(url).then((r) => r.ok, () => false);

interface Site {
    /** The address of the app. */
    url: string;
    server: string;
    env: Record<string, string>;
}
let site: Site;
/** The same server without a signing certificate. */
let unsigned: Site;

/** A server with its own dev web server. The cookies of two hosts are apart. */
async function startSite(host: string, base: Record<string, string>, more: Record<string, string>): Promise<Site> {
    const [web, api] = [await freePort(), await freePort()];
    const url = `http://${host}:${web}`;
    const server = `http://127.0.0.1:${api}`;
    const prefix = `mower/e2e-${run}-${api}`;
    const env = { ...base, BIND_ADDR: `127.0.0.1:${api}`, ALLOWED_ORIGINS: url, MQTT_TOPIC_PREFIX: prefix, MQTT_CLIENT_ID: prefix.replaceAll("/", "-"), LOG_LEVEL: "warn", ...more };
    start([join(dir, `rmx-server${EXE}`)], env);
    start([process.execPath, "dev/server.ts"], { ...env, NODE_ENV: "development", PORT: String(web), BACKEND_URL: server }, join(ROOT, "web"));
    await until("the server", answers(`${server}/health`), 30_000);
    await until("the dev web server", answers(url), 30_000);
    return { url, server, env };
}

/** A simulated mower. Its page is open all the time, as in front of a person. */
class Mower {
    private constructor(
        readonly page: string,
        private readonly process: Bun.Subprocess,
        private readonly timer: ReturnType<typeof setInterval>,
    ) {}

    static async start(at: Site): Promise<Mower> {
        const address = `127.0.0.1:${await freePort()}`;
        const p = start([join(dir, `devsim${EXE}`), "enroll", "-server", at.server, "-origin", at.url, "-page", address, "-certs", "-"], at.env, dir);
        const page = `http://${address}/`;
        await until("the page of the mower", answers(page));
        return new Mower(page, p, setInterval(() => void fetch(page).catch(() => {}), 2000));
    }

    private html = () => fetch(this.page).then((r) => r.text());

    async state(): Promise<string> {
        return (await this.html()).match(/data-state="([^"]+)"/)![1]!;
    }

    waitFor(state: string): Promise<true> {
        return until(`the page of the mower says ${state}`, async () => (await this.state()) === state, 20_000);
    }

    /** The code and the link that the page shows. */
    async shows(): Promise<{ code: string; link: string }> {
        await this.waitFor("waiting");
        const html = await this.html();
        return { code: html.match(/id="code"[^>]*>([^<]+)</)![1]!, link: html.match(/href="([^"]+)"/)![1]! };
    }

    async expire(): Promise<void> {
        await fetch(`${this.page}expire`, { method: "POST" });
    }

    stop(): void {
        clearInterval(this.timer);
        this.process.kill();
    }
}

beforeAll(async () => {
    dir = await mkdtemp(join(tmpdir(), "rmx-approve-"));
    const base = await settings();
    await finish(["go", "build", "-o", dir, "./cmd/rmx-server", "./cmd/devsim"], base);
    await finish([join(dir, `devsim${EXE}`), "ca", "-dir", join(dir, "ca"), "-names", `${FIRST},${SECOND}`], base);

    const db = `app_e2e_${run}`;
    admin = new SQL(base.DATABASE_URL!, { max: 1 });
    await admin.unsafe(`CREATE DATABASE ${db}`);
    const url = new URL(base.DATABASE_URL!);
    url.pathname = `/${db}`;
    sql = new SQL(url.href, { max: 1 });
    const env = { ...base, DATABASE_URL: url.href, FIRMWARE_DIR: "", DIRECT_CERT_DIR: join(dir, "ca/direct-certs"), DEVICE_CA_DIR: "", DEVICE_ROOT_CERT: "" };
    await finish([join(dir, `rmx-server${EXE}`), "create-user", "dev"], env, PASSWORD); // runs the migrations too

    [site, unsigned] = await Promise.all([
        startSite("localhost", env, { DEVICE_CA_DIR: join(dir, "ca/device-ca"), DEVICE_ROOT_CERT: join(dir, "ca/root.pem") }),
        startSite("127.0.0.1", env, {}),
    ]);
}, 180_000);

afterAll(async () => {
    for (const p of running) p.kill();
    await Promise.all(running.map((p) => p.exited));
    await sql?.end();
    await admin?.unsafe(`DROP DATABASE IF EXISTS app_e2e_${run} WITH (FORCE)`);
    await admin?.end();
    await rm(dir, { recursive: true, force: true });
}, 60_000);

/** The database, not the page, says if somebody approved the code. */
const approved = async (code: string) => ((await sql`SELECT cert FROM mower_codes WHERE user_code = ${code.replace("-", "")}`) as { cert: unknown }[])[0]!.cert !== null;

for (const size of SIZES) {
    describe(size.name, () => {
        let page: Browser;
        let mowers: Mower[] = [];

        const shot = (name: string) => page.screenshot(`e2e/screenshots/approve-${size.name}-${name}.png`);
        const says = (text: string, ms?: number) => until(`the page says "${text}"`, async () => (await page.text()).includes(text), ms);
        const newMower = async (at = site) => {
            const m = await Mower.start(at);
            mowers.push(m);
            return m;
        };
        /** Scrolls to a control, as a person does, and presses it. */
        const press = async (name: string) => {
            await until(`"${name}" is on the page`, () => page.find(name));
            await page.evaluate(`[...document.querySelectorAll("button, input")].find((el) => (el.labels?.[0]?.textContent ?? el.textContent).trim().split(".")[0] === ${JSON.stringify(name)})?.scrollIntoView({ block: "center" })`);
            await page.tap(name);
        };
        const login = async () => {
            await until("the app", async () => /Log in to continue|Connect a mower|Home/.test(await page.text()));
            if (!(await page.text()).includes("Log in to continue")) return;
            await page.fill("Username", "dev");
            await page.fill("Password", PASSWORD);
            await page.tap("Log in");
        };
        const open = async (url: string) => {
            await page.goto(url);
            await login();
            await says("Code of the mower");
        };
        /** Another link in the same tab: the browser loads nothing. */
        const follow = (code: string) => page.evaluate(`location.hash = ${JSON.stringify(code)}`);
        const enter = async (code: string) => {
            await page.fill("Code of the mower", code);
            await press("Continue");
        };
        const confirm = async (button = "Give access") => {
            expect((await page.find(button))!.disabled).toBe(true);
            await press("I see this code on the page of my mower");
            await press(button);
        };
        /** Nothing is wider than the screen. */
        const fits = async () => expect(await page.evaluate<number>("document.documentElement.scrollWidth - innerWidth")).toBeLessThanOrEqual(0);

        beforeEach(async () => {
            page = new Browser(size);
            await page.open();
        });

        afterEach(() => {
            page.close();
            for (const m of mowers) m.stop();
            mowers = [];
        });

        test("a first setup with the link, then a new access after the end of the old one", async () => {
            const mower = await newMower();
            const first = await mower.shows();
            await page.goto(first.link);
            await login();
            await says("Code of the mower");
            // The link fills in the code, and nothing more.
            expect((await page.find("Code of the mower"))!.value).toBe(first.code);
            expect(await page.evaluate<string>("location.href")).toBe(`${site.url}/approve`);
            await shot("1-code");
            await press("Continue");
            await says("Which mower is this?");
            expect(await approved(first.code)).toBe(false);
            const name = size.name === "phone" ? FIRST : SECOND;
            await press(name);
            await shot("2-name");
            await fits();
            await press("Continue");
            await says(`Give access to ${name}?`);
            await says(first.code);
            await says("A stranger can also ask for a code");
            expect(await page.text()).not.toContain("is in use");
            await shot("3-confirm");
            await fits();
            expect(await approved(first.code)).toBe(false);
            await confirm();
            await says(`Waiting for ${name}`);
            await shot("4-waiting");
            await says(`${name} is connected`, 30_000);
            await shot("5-done");
            await mower.waitFor("done");

            await mower.expire();
            const second = await mower.shows();
            expect(second.code).not.toBe(first.code);
            await press("Connect another mower");
            // Typed by hand: small letters, no "-".
            await enter(second.code.replace("-", "").toLowerCase());
            await says("In use");
            await press(name);
            await shot("6-name-in-use");
            await press("Continue");
            await says(`The name ${name} is in use`);
            await says("it can lose its connection at once");
            await says(second.code);
            await shot("7-confirm-in-use");
            await confirm("Replace the access");
            await says(`${name} is connected`, 30_000);
            await mower.waitFor("done");
            await press("Go to Home");
            await says("Your maps");
            expect(await page.evaluate<string>("location.pathname")).toBe("/");
        });

        test("wrong, old and used codes", async () => {
            const mower = await newMower();
            const { code } = await mower.shows();
            await open(site.url + "/approve");
            await enter("BBBB-BBBB");
            await says("This code is wrong, or it is too old");
            await shot("wrong-code");

            await follow("hello");
            await until("the code of the link", async () => (await page.find("Code of the mower"))?.value === "hello");
            await press("Continue");
            await says("This is not a code of a mower");

            // The mower goes away, and another person approves the code.
            mower.stop();
            await follow(code);
            await until("the code of the link", async () => (await page.find("Code of the mower"))?.value === code);
            await press("Continue");
            await press(FIRST);
            await press("Continue");
            await says(`Give access to ${FIRST}?`);
            const status = await page.evaluate<number>(`fetch("/api/mower-codes/approve", { method: "POST", headers: { "content-type": "application/json" }, body: JSON.stringify({ code: "${code}", name: "${SECOND}" }) }).then((r) => r.status)`);
            expect(status).toBe(200);
            await press("I see this code on the page of my mower");
            await press((await page.find("Give access")) ? "Give access" : "Replace the access");
            await says(`This code was used before, for the name ${SECOND}`);
            await says(`Waiting for ${SECOND}`);
            await shot("used-code");

            // The mower does not ask in time.
            await sql`UPDATE mower_codes SET ends_at = now() - interval '1 second' WHERE user_code = ${code.replace("-", "")}`;
            await says(`${SECOND} did not get its access`);
            await shot("not-collected");
            await press("Start again");
            await enter(code);
            await says("This code is wrong, or it is too old");
        });

        test("a code that ends before the approval", async () => {
            const mower = await newMower();
            const { code, link } = await mower.shows();
            mower.stop();
            await open(link);
            await press("Continue");
            await press(FIRST);
            await press("Continue");
            await says(`Give access to ${FIRST}?`);
            await sql`UPDATE mower_codes SET ends_at = now() - interval '1 second' WHERE user_code = ${code.replace("-", "")}`;
            await press("I see this code on the page of my mower");
            await press((await page.find("Give access")) ? "Give access" : "Replace the access");
            await says("This code is wrong, or it is too old");
            await says("Code of the mower");
        });

        test("a name that the server does not have", async () => {
            const { code, link } = await (await newMower()).shows();
            await open(link);
            await press("Continue");
            await press("Another name");
            await page.fill("New name", "My Mower");
            await press("Continue");
            await says("Use 1 to 32 small letters");
            await press(FIRST);
            await press("Another name");
            await page.fill("New name", "e2e-new-mower");
            await press("Continue");
            await confirm();
            await says("The name e2e-new-mower is not ready on the server");
            await says("Which mower is this?");
            await shot("name-not-ready");
            await fits();
            expect(await approved(code)).toBe(false);
        });

        test("a server without a signing certificate", async () => {
            const { code, link } = await (await newMower(unsigned)).shows();
            await open(link);
            await press("Continue");
            await press(FIRST);
            await press("Continue");
            await says(`Give access to ${FIRST}?`);
            await press("I see this code on the page of my mower");
            await press((await page.find("Give access")) ? "Give access" : "Replace the access");
            await says("The server cannot give access to a mower now");
            await shot("no-signing-certificate");
            expect(await approved(code)).toBe(false);
        });
    });
}

describe("laptop without a mouse", () => {
    let page: Browser;
    let mower: Mower;
    const says = (text: string, ms?: number) => until(`the page says "${text}"`, async () => (await page.text()).includes(text), ms);
    /** Presses Tab until the control has the focus. */
    const tabTo = async (name: string) => {
        const seen: string[] = [];
        for (let i = 0; i < 12; i++) {
            await page.press("Tab");
            const now = await page.evaluate<string>(`(() => { const el = document.activeElement; return (el.getAttribute("aria-label") ?? el.labels?.[0]?.textContent ?? el.textContent).trim(); })()`);
            if (now.split(".")[0] === name) return;
            seen.push(now);
        }
        throw new Error(`Tab does not reach "${name}", only ${seen.join(" | ")}`);
    };

    beforeAll(async () => {
        page = new Browser(SIZES[1]!);
        await page.open();
        mower = await Mower.start(site);
    }, 30_000);
    afterAll(() => {
        page.close();
        mower.stop();
    });

    test("the whole setup", async () => {
        const { code } = await mower.shows();
        await page.goto(site.url);
        await until("the app", async () => /Log in to continue|Your maps/.test(await page.text()));
        if ((await page.text()).includes("Log in to continue")) {
            await tabTo("Username");
            await page.type("dev");
            await tabTo("Password");
            await page.type(PASSWORD);
            await page.press("Enter");
        }
        await says("Your maps");
        await tabTo("Connect a mower");
        await page.press("Enter");
        await says("Code of the mower");
        await tabTo("Code of the mower");
        await page.type(code);
        await page.press("Enter");
        await says("Which mower is this?");
        // One Tab goes to the first name, and the arrow keys choose.
        await page.press("Tab");
        await page.press("Space");
        await page.press("ArrowDown");
        await tabTo("Continue");
        await page.press("Enter");
        await says(`Give access to ${SECOND}?`);
        await tabTo("I see this code on the page of my mower");
        await page.press("Space");
        await page.press("Enter");
        await says(`${SECOND} is connected`, 30_000);
    });

    test("too many wrong codes", async () => {
        await page.goto(`${unsigned.url}/approve`);
        await until("the app", async () => /Log in to continue|Code of the mower/.test(await page.text()));
        if ((await page.text()).includes("Log in to continue")) {
            await page.fill("Username", "dev");
            await page.fill("Password", PASSWORD);
            await page.tap("Log in");
        }
        await says("Code of the mower");
        await page.evaluate(`(async () => { for (let i = 0; i < 14; i++) await fetch("/api/mower-codes/lookup", { method: "POST", headers: { "content-type": "application/json" }, body: '{"code":"BBBB-BBBB"}' }); })()`);
        await page.fill("Code of the mower", "BBBB-BBBB");
        await page.tap("Continue");
        await says("There were too many wrong codes. Try again in");
    });
});
