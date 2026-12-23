/**
 * The driving screen in a real browser: a phone upright and on its side, and
 * a laptop, over the direct link and through the server. `bun run e2e` uses the
 * dev server with its simulated mower and simulated rmx-server. With E2E_SERVER
 * it uses the real rmx-server with cmd/devsim (internal/integration starts it
 * so). With E2E_URL it uses a real app and the REAL mower, which must be lifted: the
 * wheels and the blade run (wiki Server-App, "Browser test").
 */

import { afterAll, beforeAll, beforeEach, describe, expect, test } from "bun:test";
import { makeCert } from "../src/testing/testCert";
import { serveBackend } from "./backend";
import { Browser, sleep, until, type Size } from "./browser";

const SIZES: Size[] = [
    { name: "phone", width: 390, height: 664, touch: true },
    // A large phone, without its safe areas and the bars of the browser.
    { name: "phone-side", width: 832, height: 322, touch: true },
    { name: "laptop", width: 1280, height: 720, touch: false },
];

const REAL = process.env.E2E_URL;
/** The address of a real rmx-server, and of the control endpoint of its devsim. */
const SERVER = process.env.E2E_SERVER;
const DEVSIM = process.env.E2E_DEVSIM;

/** What differs between the connections. The steps of the user are the same. */
const CONNECTIONS = [
    { name: "", query: "?connection=wifi", param: "wifi", help: "Turn on mobile data", other: "server", otherSide: "The server", sizes: SIZES },
    // Nothing of the layout depends on the connection, so one screen with touch and one without are enough.
    { name: " through the server", query: "?connection=server", param: "internet", help: "This device needs the internet", other: "link", otherSide: "A phone on the mower's Wi-Fi", sizes: SIZES.filter((s) => s.name !== "phone-side") },
] as const;
const USER = process.env.E2E_USER ?? "dev";
const PASSWORD = process.env.E2E_PASSWORD ?? "123";
/** The mower of a real run can need a while to open the link. */
const CONNECT_MS = REAL ? 60_000 : 5000;
const MAX_SPEED = 0.6;

const backend = REAL || SERVER ? null : serveBackend();
let devServer: Bun.Subprocess | null = null;
let url = REAL ?? "";

interface Sim {
    mode: string;
    left: number;
    right: number;
    certUntil: number;
    linkCertUntil: number;
}

/** The same for cmd/devsim. */
async function devsim(change = ""): Promise<Sim> {
    const now = async () => (await (await fetch(`http://${DEVSIM}/now`)).json()) as Sim;
    const flip = (name: string, value: string) => fetch(`http://${DEVSIM}/switch`, { method: "POST", body: new URLSearchParams({ name, value }) });
    const [name, value] = change.split("=") as [string, string];
    if (name === "fault") {
        await flip("fault", value);
        await until("the fault", async () => (await now()).mode === "fault");
        await flip("fault", "none"); // its cause is gone again
    } else if (name === "link") await flip("direct-link", "on");
    return now();
}

/** A setting of the simulated mower, or what it does now. */
async function sim(change?: string): Promise<Sim> {
    if (DEVSIM && !change?.startsWith("internet=")) return devsim(change);
    const res = await fetch(`${url}/sim${change ? `?${change}` : ""}`, { method: change ? "POST" : "GET" });
    return (await res.json()) as Awaited<ReturnType<typeof sim>>;
}

/** Leaves or joins the mower's Wi-Fi (or loses the server): the simulated one, or with the command in E2E_WIFI_DOWN / E2E_WIFI_UP. */
async function network(param: string, to: "down" | "up"): Promise<void> {
    if (!REAL) return void (await sim(`${param}=${to}`));
    const command = process.env[`E2E_WIFI_${to.toUpperCase()}`];
    if (!command) return;
    const shell = process.platform === "win32" ? ["pwsh", "-NoProfile", "-Command", command] : ["sh", "-c", command];
    if ((await Bun.spawn(shell, { stdout: "inherit", stderr: "inherit" }).exited) !== 0) throw new Error(`E2E_WIFI_${to.toUpperCase()} failed`);
}
const canLoseWifi = !REAL || (process.env.E2E_WIFI_DOWN && process.env.E2E_WIFI_UP);

beforeAll(async () => {
    if (REAL) return;
    const free = Bun.serve({ port: 0, fetch: () => new Response() });
    const port = process.env.E2E_PORT ?? free.port;
    await free.stop(true);
    url = `http://localhost:${port}`;
    devServer = Bun.spawn([process.execPath, "dev/server.ts"], {
        env: { ...process.env, NODE_ENV: "development", PORT: String(port), BACKEND_URL: SERVER ?? `http://127.0.0.1:${backend!.port}`, SIM_SERVER: SERVER ? "" : "1" },
        stdout: "ignore",
        stderr: "inherit",
    });
    await until("the dev server", () => fetch(url).then((r) => r.ok, () => false));
});

afterAll(async () => {
    devServer?.kill();
    await backend?.stop();
});

const RUNS = CONNECTIONS.filter((c) => (REAL ? c.param === "wifi" : !SERVER || c.param === "internet")).flatMap((connection) => connection.sizes.map((size) => ({ connection, size })));

for (const { connection, size } of RUNS) {
    describe(size.name + connection.name, () => {
        let page: Browser;

        const wifi = (to: "down" | "up") => network(connection.param, to);
        const shot = (name: string) => page.screenshot(`e2e/screenshots/${size.name}${connection.name.replaceAll(" ", "-")}-${name}.png`);

        /** The tiles with what the mower reports. */
        async function reports(): Promise<{ left: number; right: number; blade: number; battery: number }> {
            const v = await page.evaluate<number[]>(`[...document.querySelectorAll("[aria-label=Drive] dd")].map((d) => parseFloat(d.textContent))`);
            return { left: v[0]!, right: v[1]!, blade: v[2]!, battery: v[3]! };
        }
        const reported = (what: string, ok: (r: Awaited<ReturnType<typeof reports>>) => boolean, ms?: number) => until(what, async () => ok(await reports()), ms);
        /** After a stop the tiles can show "–" (NaN) for a while: nothing is known, so nothing may show a speed. */
        const still = (v: number) => Number.isNaN(v) || Math.abs(v) < 0.02;
        const stands = async () => {
            await reported("the wheels stand", (r) => still(r.left) && still(r.right));
            if (!REAL) await until("the wheels of the mower stand", async () => (await sim()).left === 0 && (await sim()).right === 0);
        };
        const says = (text: string) => until(text, async () => (await page.text()).includes(text));

        /** Opens the app like a person, up to the Drive mode. The page needs the internet, so the mower's Wi-Fi comes after it. */
        async function load(query: string = connection.query): Promise<void> {
            await wifi("down");
            // Chrome can notice the change of the network late, and then it ends the load.
            await until("the page", () => page.goto(url + query).then(() => true, () => false), CONNECT_MS);
            const on = async (text: string) => (await page.text()).includes(text);
            await until("the login or the app", async () => (await page.find("Password")) !== null || (await on("Server:")));
            if (await page.find("Password")) {
                await page.fill("Username", USER);
                await page.fill("Password", PASSWORD);
                await page.tap("Log in");
            }
            await until("the app", () => on("Server:"));
            await sleep(1000); // the last map opens by itself
            if (await on("Your maps")) {
                // Any map will do: the first one, or a new one when there is none.
                await until("the maps", () => page.evaluate<boolean>(`document.querySelector("[aria-label=Maps] button") !== null || document.body.innerText.includes("No maps yet")`));
                await page.evaluate(`(document.querySelector("[aria-label=Maps] button") ?? [...document.querySelectorAll("button")].find((b) => b.textContent.startsWith("New map"))).click()`);
            }
            await until("the workbench", async () => (await page.find("Open right panel")) ?? (await page.find("Close right panel")));
            if (await page.find("Open side panel")) await page.tap("Open side panel");
            await page.tap("Drive");
            await wifi("up");
        }

        const connected = () => until("connected", async () => (await page.text()).includes("Connected to"), CONNECT_MS);

        async function startDriving(): Promise<void> {
            await page.tap("Start");
            await until("driving", async () => (await page.find("Joystick"))?.disabled === false);
        }

        /** Puts the stick at x (right) and y (forward), -1 to 1, and leaves the finger there. */
        async function stick(x: number, y: number): Promise<void> {
            const j = await page.ready("Joystick");
            const reach = (j.width / 2) * 0.64;
            await page.down(j.x, j.y);
            await page.move(j.x + x * reach, j.y - y * reach);
        }

        /** As when the user changes to another app and comes back. */
        const hide = (hidden: boolean) =>
            page.evaluate(`[Object.defineProperty(document, "hidden", { value: ${hidden}, configurable: true }), document.dispatchEvent(new Event("visibilitychange"))].length`);

        beforeAll(async () => {
            page = new Browser(size);
            await page.open();
        });
        // Whatever the test before left behind: no finger on the screen, and the mower stands.
        beforeEach(async () => {
            await page.releaseAll();
            if ((await page.find("Start"))?.disabled && (await page.find("Stop"))?.onTop) await page.tap("Stop");
        });
        afterAll(async () => {
            await shot("last").catch(() => {});
            page.close();
        });

        test("connects by itself, and shows the steps until then", async () => {
            await load();
            if (!REAL) {
                await wifi("down");
                await until("the steps", async () => (await page.text()).includes(connection.help));
                expect(await page.text()).toContain("Not connected to mower-01");
                expect((await page.find("Start"))?.disabled).toBe(true);
                await page.ready("Stop");
                await shot("not-connected");
                await wifi("up");
            }
            await connected();
            await reported("the battery", (r) => r.battery > 0);
            await shot("connected");
        }, 120_000);

        test("every control is on the screen and large enough", async () => {
            for (const name of ["Start", "Stop", "Joystick", "Max speed", "Blade speed", "Hold to start the blade"]) {
                const el = await page.find(name);
                expect(el, name).toMatchObject({ onTop: true });
                expect(Math.min(el!.width, el!.height), name).toBeGreaterThanOrEqual(44);
            }
        });

        test("the joystick drives in each direction, below the slider, and letting go stops", async () => {
            await page.slide("Max speed", MAX_SPEED, 1.5);
            expect(await page.text()).toContain(`${MAX_SPEED.toFixed(2)} m/s`);
            await startDriving();
            const directions: [string, number, number, (l: number, r: number) => boolean][] = [
                ["forward", 0, 1, (l, r) => l > 0.2 && r > 0.2],
                ["backward", 0, -1, (l, r) => l < -0.2 && r < -0.2],
                ["right", 1, 0, (l, r) => l > 0.2 && r < -0.2],
                ["left", -1, 0, (l, r) => l < -0.2 && r > 0.2],
                ["a curve to the left", -0.3, 0.9, (l, r) => r > 0.2 && l < r - 0.05],
            ];
            for (const [name, x, y, moves] of directions) {
                await stick(x, y);
                await reported(name, (r) => moves(r.left, r.right));
                await sleep(500);
                const { left, right } = await reports();
                // A real motor overshoots a little.
                expect(Math.max(Math.abs(left), Math.abs(right)), name).toBeLessThanOrEqual(MAX_SPEED * (REAL ? 1.15 : 1.001));
                if (name === "forward") await shot("driving");
                await page.up();
                await stands();
            }
            // The drag did not move or zoom the page.
            expect(await page.evaluate<number[]>("[scrollX, scrollY, visualViewport.scale]")).toEqual([0, 0, 1]);
        }, 60_000);

        test("the speed slider works while driving", async () => {
            await page.slide("Max speed", 0.3, 1.5);
            await stick(0, 1);
            await reported("slow", (r) => r.left > 0.15);
            await sleep(500);
            expect((await reports()).left).toBeLessThanOrEqual(0.3 * (REAL ? 1.2 : 1.001));
            await page.up();
            await stands();
        }, 30_000);

        test("the stick stays with the hand that holds it, when the page changes under it", async () => {
            const j = await page.ready("Joystick");
            await page.down(j.x, j.y);
            // Chrome ends the capture of a mouse when the page changes under it before the first move.
            await page.evaluate(`document.querySelector("[aria-label^=Joystick]").style.marginTop = "1px"`);
            await sleep(300);
            await page.move(j.x, j.y - (j.width / 2) * 0.64);
            await reported("moving", (r) => r.left > 0.15);
            await page.up();
            await stands();
            await page.evaluate(`document.querySelector("[aria-label^=Joystick]").style.marginTop = ""`);
            // A mouse that was pressed elsewhere holds nothing.
            if (!size.touch) {
                await page.move(j.x, j.y - 40);
                await page.releaseAll();
                await stands();
            }
        }, 30_000);

        test("the blade starts after a hold, changes its speed, and stops with one tap", async () => {
            await page.slide("Blade speed", 1000, 3000);
            await page.tap("Hold to start the blade", 400);
            await sleep(700);
            expect(await page.find("Stop the blade")).toBeNull(); // too short
            await page.tap("Hold to start the blade", 1300);
            await page.ready("Stop the blade"); // lifting the finger did not stop it
            // Also not when the button changed between the lift and its click.
            await page.evaluate(`[...document.querySelectorAll("button")].find((b) => b.textContent === "Stop the blade").dispatchEvent(new MouseEvent("click", { bubbles: true, detail: 1 }))`);
            await reported("1000 RPM", (r) => Math.abs(r.blade - 1000) < 100);
            await stick(0, 1);
            await reported("moving", (r) => r.left > 0.15);
            await page.up();
            await stands();
            await page.slide("Blade speed", 2000, 3000);
            await reported("2000 RPM", (r) => Math.abs(r.blade - 2000) < 150);
            await shot("blade");
            await page.tap("Stop the blade");
            await page.ready("Hold to start the blade");
            await reported("the blade stands", (r) => r.blade < 50);
        }, 60_000);

        test("stop works at once, while the joystick is held", async () => {
            await page.tap("Hold to start the blade", 1300);
            await page.ready("Stop the blade");
            await stick(0, 1);
            await reported("moving", (r) => r.left > 0.15);
            if (size.touch) await page.tap("Stop"); // a second finger
            else await page.key("keyDown", "Space", " ");
            await until("not driving", async () => (await page.find("Start"))?.disabled === false);
            await stands();
            const j = (await page.find("Joystick"))!;
            await page.move(j.x + 10, j.y - 40); // the first finger is still there
            await sleep(300);
            await stands();
            await page.up();
            if (!size.touch) await page.key("keyUp", "Space", " ");
            await says("Idle");
            await reported("the blade stands", (r) => still(r.blade) || r.blade < 50);
        }, 30_000);

        if (!size.touch) {
            test("the keyboard drives", async () => {
                await startDriving();
                await page.key("keyDown", "KeyW", "w");
                await reported("forward", (r) => r.left > 0.15 && r.right > 0.15);
                await page.key("keyDown", "ArrowLeft", "ArrowLeft");
                await reported("a curve to the left", (r) => r.right > r.left + 0.05);
                await page.key("keyUp", "ArrowLeft", "ArrowLeft");
                await page.key("keyUp", "KeyW", "w");
                await stands();
                await page.tap("Stop");
            }, 30_000);
        }

        test("the screen of the phone stays on while driving", async () => {
            await page.evaluate(`(() => {
                const request = navigator.wakeLock.request.bind(navigator.wakeLock);
                navigator.wakeLock.request = async (type) => (window.testLock = await request(type));
            })()`);
            await startDriving();
            await until("the lock", () => page.evaluate<boolean>("window.testLock?.released === false"));
            await page.tap("Stop");
            await until("no lock", () => page.evaluate<boolean>("window.testLock.released"));
        });

        test("a hidden page stops the mower, and it waits for the user", async () => {
            await startDriving();
            await stick(0, 1);
            await reported("moving", (r) => r.left > 0.15);
            await hide(true);
            await stands();
            await hide(false);
            await sleep(500);
            await stands();
            await page.up();
            await says("Idle");
            await page.ready("Start");
        }, 30_000);

        test("a panel that covers the screen stops the mower", async () => {
            await startDriving();
            const closed = await page.find("Open side panel");
            if (closed) await page.tap("Open side panel");
            await page.tap("Settings");
            await until("idle", async () => (await page.text()).includes("Idle"));
            await page.tap("Close settings");
            if (closed) await page.tap("Close side panel");
            await page.ready("Start");
        }, 30_000);

        test.skipIf(!canLoseWifi)("a lost Wi-Fi comes back, and the mower waits for the user", async () => {
            await startDriving();
            await stick(0, 1);
            await reported("moving", (r) => r.left > 0.15);
            await wifi("down");
            await until("not connected", async () => (await page.text()).includes("Not connected"), CONNECT_MS);
            await page.up();
            await wifi("up");
            await connected();
            await page.ready("Start");
            await sleep(500);
            await stands();
            await startDriving();
            await page.tap("Stop");
        }, 150_000);

        test.skipIf(!!REAL)("a fault, and the other side in control", async () => {
            await startDriving();
            await sim("fault=motor_stall");
            await page.ready("Clear fault");
            await shot("fault");
            await page.tap("Clear fault");
            await page.ready("Start");
            await sim(`${connection.other}=start`);
            await says(`${connection.otherSide} drives the mower`);
            expect((await page.find("Start"))?.disabled).toBe(true);
            await page.tap("Stop");
            await page.ready("Start");
        });

        test.skipIf(!!REAL || connection.param !== "wifi")("the mower gets its new certificate without a word", async () => {
            const reconnect = async () => {
                await wifi("down");
                await until("lost", async () => (await page.text()).includes("Not connected"));
                await wifi("up");
                await connected();
            };
            await sim("certDays=5");
            await reconnect(); // the server has none
            await until("the warning", async () => (await page.text()).includes("The certificate of the mower ends on"));
            await page.ready("Stop");
            await shot("certificate");

            const fresh = (backend!.direct.cert = await makeCert(60));
            await reconnect();
            await until("the new one", async () => (await sim()).certUntil === fresh.cert_until);
            expect(await page.text()).not.toContain("certificate");
            await reconnect();
            expect((await sim()).linkCertUntil).toBe(fresh.cert_until);
            // The key stays nowhere in the browser.
            expect(await page.evaluate<string>("JSON.stringify([{ ...localStorage }, { ...sessionStorage }])")).not.toContain("KEY");
            backend!.direct.cert = null;
        }, 60_000);

        test("the condition of the mower", async () => {
            await page.tap("Condition");
            await until("the answer", async () => /uptime|too old/.test(await page.text()));
            await shot("condition");
            if (!REAL) {
                await page.tap("Network");
                await says("lte up");
            }
            await page.tap("Close");
            await page.ready("Start");
        }, 30_000);

        test.skipIf(!!REAL || connection.param !== "internet")("a second browser takes over with Stop, and back", async () => {
            const first = page;
            const second = new Browser(SIZES[2]!);
            const on = (browser: Browser) => void (page = browser);
            // With the simulated mower, the second one is on its Wi-Fi.
            const [query, name] = SERVER ? [connection.query, "Another screen"] : ["?connection=wifi", "The server"];
            try {
                on(second);
                await page.open();
                await load(query);
                await connected();
                on(first);
                await connected();
                await startDriving();
                await stick(0, 1);
                await reported("the first one drives", (r) => r.left > 0.15);
                on(second);
                await says(`${name} drives the mower. Press Stop to take over.`);
                expect((await page.find("Start"))?.disabled).toBe(true);
                await shot("other-drives");
                await page.tap("Stop");
                await stands();
                on(first); // its finger is still on the joystick
                await page.ready("Start");
                await stands();
                on(second);
                await startDriving();
                await stick(0, -1);
                await reported("the second one drives", (r) => r.left < -0.15);
                on(first);
                await page.up();
                await says("drives the mower. Press Stop to take over.");
                await page.tap("Stop");
                await stands();
                on(second);
                await page.ready("Start");
                await page.up();
            } finally {
                on(first);
                second.close();
            }
        }, 60_000);

        test.skipIf(!!REAL || connection.param !== "wifi" || size.name === "phone-side")("without a choice: the Wi-Fi when it is there, else the server", async () => {
            // A new browser: after a touch with two fingers, the emulated touch of Chrome does not reach the next page that it loads.
            const before = page;
            await before.evaluate(`void (location.href = "about:blank")`); // it would take the link back
            page = new Browser(size);
            try {
                await page.open();
                await load("");
                await says("Connected to mower-01 over its Wi-Fi");
                await startDriving();
                await stick(0, 1);
                await reported("moving", (r) => r.left > 0.15);
                await wifi("down");
                await says("Connected to mower-01 over the server");
                await stands();
                await page.up();
                await startDriving();
                await stick(0, 1);
                await reported("moving", (r) => r.left > 0.15);
                await shot("over-the-server");
                // The page goes away while it drives.
                await page.evaluate(`void (location.href = "about:blank")`);
                await until("the wheels of the mower stand", async () => (await sim()).left === 0, 2000);
                await page.releaseAll();
                await wifi("up");
            } finally {
                page.close();
                page = before;
            }
        }, 60_000);

        test("the sliders keep their values after a reload", async () => {
            await load();
            await connected();
            const text = await page.text();
            expect(text).toContain("0.30 m/s");
            expect(text).toContain("2000 RPM");
        }, 120_000);
    });
}
