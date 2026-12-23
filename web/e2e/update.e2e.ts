/**
 * The page that updates a mower, in a real browser on a phone and on a laptop:
 * a person uploads a version, updates the mower, and sees one that works and
 * one that rolls back. With the real server, database and broker, and the
 * simulated mower. `bun run e2e:update` needs Go and the compose stack (wiki
 * Server-App, "Browser test").
 */

import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, test } from "bun:test";
import { join } from "node:path";
import { Browser, until } from "./browser";
import { freePort, PASSWORD, Rig, SIZES, type Site } from "./site";

const rig = new Rig();
let site: Site;
const image = (name: string) => join(rig.dir, "firmware", name);

beforeAll(async () => {
    await rig.open();
    const devsim = rig.program("devsim");
    const key = await rig.finish([devsim, "firmware", "-dir", join(rig.dir, "firmware"), "1.1.0", "1.2.0", "2.1.0", "2.2.0"]);
    await Bun.write(image("bad.bin"), "this is not firmware");
    await Bun.write(image("large.bin"), new Uint8Array(0x3f0001));
    site = await rig.startSite("localhost", { FIRMWARE_KEY_SHA256: key });
}, 180_000);

afterAll(() => rig.close(), 60_000);

for (const [i, size] of SIZES.entries()) {
    describe(size.name, () => {
        const name = `e2e-${rig.run}-${size.name}`;
        const [good, bad] = [`${i + 1}.1.0`, `${i + 1}.2.0`];
        let page: Browser;
        let control = "";

        const shot = (n: string) => page.screenshot(`e2e/screenshots/update-${size.name}-${n}.png`);
        const says = (text: string, ms?: number) => until(`the page says "${text}"`, async () => (await page.text()).includes(text), ms);
        /** Flips a switch of the simulated mower. */
        const set = async (key: string, value: string) => {
            const r = await fetch(`http://${control}/switch`, { method: "POST", body: new URLSearchParams({ name: key, value }) });
            if (!r.ok) throw new Error(`${key}=${value}: ${await r.text()}`);
        };
        const show = (what: string) => page.evaluate(`[...document.querySelectorAll("button, input, textarea, h1, h2")].find((el) => (el.getAttribute("aria-label") ?? el.labels?.[0]?.textContent ?? el.textContent).trim() === ${JSON.stringify(what)})?.scrollIntoView({ block: "center" })`);
        const press = async (what: string) => {
            await until(`"${what}" is on the page`, () => page.find(what));
            await show(what);
            await page.tap(what);
        };
        const fits = async () => expect(await page.evaluate<number>("document.documentElement.scrollWidth - innerWidth")).toBeLessThanOrEqual(0);
        const open = async () => {
            await page.goto(site.url);
            await until("the app", async () => /Log in to continue|Your maps/.test(await page.text()));
            if ((await page.text()).includes("Log in to continue")) {
                await page.fill("Username", "dev");
                await page.fill("Password", PASSWORD);
                await page.tap("Log in");
            }
            await press("Update a mower");
        };
        /** Chooses the mower. With only one mower there is no choice. */
        const choose = async () => {
            await until("the mower", async () => / runs|ran before/.test(await page.text()));
            await page.evaluate(`(() => { const s = document.querySelector("select"); if (!s) return; s.value = ${JSON.stringify(name)}; s.dispatchEvent(new Event("change", { bubbles: true })); })()`);
        };
        const upload = async (file: string, notes = "") => {
            await page.choose(image(file));
            if (notes) {
                await show("What is new (optional)");
                await page.fill("What is new (optional)", notes);
            }
            await press("Upload");
        };
        /** What the page says that the mower runs. */
        const runs = (version: string) => until(`the mower runs ${version}`, async () => new RegExp(`${name} runs\\s+${version.replaceAll(".", "\\.")}\\s`).test(await page.text()), 30_000);

        beforeAll(async () => {
            control = `127.0.0.1:${await freePort()}`;
            rig.start([rig.program("devsim"), "-name", name, "-state", "-", "-control", control], site.env, rig.dir);
            await until("the server knows the mower", async () => ((await rig.sql`SELECT 1 FROM devices WHERE name = ${name} AND state IS NOT NULL`) as unknown[]).length > 0, 30_000);
        }, 60_000);
        beforeEach(async () => {
            page = new Browser(size);
            await page.open();
        });
        afterEach(() => page.close());

        test("an update that works, and one that rolls back", async () => {
            await open();
            await choose();
            await runs("0.0.0-sim");

            // Files that are not a version.
            await upload("bad.bin");
            await says("The server refused this");
            await shot("1-bad-file");
            await upload("large.bin");
            await says("The file is too large");

            await upload(`${good}.bin`, "Quieter blade\nBetter turns");
            await says(`Version ${good} is on the server.`);
            // The list grows and moves the form down.
            await until("the version in the list", () => page.find(`Update to ${good}`));
            await says("Better turns");
            await upload(`${bad}.bin`);
            await says(`Version ${bad} is on the server.`);
            await until("the version in the list", () => page.find(`Update to ${bad}`));
            await show("Update a mower");
            await shot("2-versions");
            await fits();
            // The same version again.
            await upload(`${good}.bin`);
            await says("exists already");

            await set("download-delay", "100");
            await press(`Update to ${good}`);
            await says(`Update ${name} to ${good}?`);
            await says("starts its old version again by itself");
            await Bun.sleep(300); // the dialog fades in
            await shot("3-question");
            // Nothing starts before the person confirms.
            await page.tap("Cancel");
            expect(await rig.sql`SELECT 1 FROM commands WHERE device = ${name} AND cmd = 'ota'`).toHaveLength(0);
            await press(`Update to ${good}`);
            await page.tap("Update");
            await says(`Downloading ${good}`);
            await until("some percent", async () => /([1-9]\d) %/.test(await page.text()), 20_000);
            await show("Update a mower");
            await shot("4-download");
            await fits();
            expect((await page.find(`Update to ${bad}`))!.disabled).toBe(true);
            // A person closes the page. The update goes on, and the page shows it again.
            await open();
            await choose();
            await says(`Update to ${good} worked`, 40_000);
            await says("Before, it ran version 0.0.0-sim.");
            await runs(good);
            await says("On the mower");
            await show("Update a mower");
            await shot("5-worked");

            await set("download-delay", "0");
            await set("ota-rollback", "on");
            await press(`Update to ${bad}`);
            await page.tap("Update");
            await says(`Update to ${bad} was rolled back`, 40_000);
            await says("The mower then started its old version again by itself");
            await runs(good);
            await show("Update a mower");
            await shot("6-rolled-back");
            await says(`Earlier updates of ${name}`);
            await show(`Earlier updates of ${name}`);
            await shot("7-earlier");
            await fits();
            // The person can try again.
            await set("ota-rollback", "off");
            await press(`Update to ${bad}`);
            await page.tap("Update");
            await says(`Update to ${bad} worked`, 40_000);
            await runs(bad);
            await says("Rolled back");
        });

        test("a mower that cannot update now", async () => {
            await open();
            await choose();
            await until("the versions", () => page.find(`Update to ${good}`));
            // The battery is never a reason.
            await set("battery", "1");
            await set("signal", "-120");
            await press(`Update to ${good}`);
            await page.tap("Update");
            await says("The mobile signal of the mower is too weak");
            await set("signal", "-80");
            await set("fault", "motor_stall");
            await says("clear the fault first", 30_000);
            expect((await page.find(`Update to ${good}`))!.disabled).toBe(true);
            await show("Versions");
            await shot("not-now");
            await press("Go to Home");
            await says("Your maps");
        });
    });
}
