/** The installed Chrome, driven by Bun.WebView: fingers, mouse, keys and screenshots. */

export interface Size {
    name: string;
    width: number;
    height: number;
    touch: boolean;
}

interface Found {
    x: number;
    y: number;
    width: number;
    height: number;
    /** Nothing covers its middle, and it is inside the window. */
    onTop: boolean;
    disabled: boolean;
    value: string | null;
}

export const sleep = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms));

export async function until<T>(what: string, get: () => Promise<T | false | null | undefined>, ms = 10_000): Promise<T> {
    const end = Date.now() + ms;
    for (;;) {
        const value = await get();
        if (value) return value;
        if (Date.now() > end) throw new Error(`not in ${ms} ms: ${what}`);
        await sleep(50);
    }
}

export class Browser {
    private readonly view: Bun.WebView;
    private readonly fingers = new Map<number, { x: number; y: number }>();

    constructor(readonly size: Size) {
        // url false: always an own Chrome, never the one the user has open.
        this.view = new Bun.WebView({ backend: { type: "chrome", url: false }, width: size.width, height: size.height });
    }

    /** Opens the DevTools session; nothing else works before. */
    async open(): Promise<void> {
        await this.view.navigate("about:blank");
    }

    async goto(url: string): Promise<void> {
        const { width, height, touch } = this.size;
        await this.view.cdp("Emulation.setDeviceMetricsOverride", { width, height, deviceScaleFactor: touch ? 2 : 1, mobile: touch });
        await this.view.cdp("Emulation.setTouchEmulationEnabled", { enabled: touch, maxTouchPoints: 5 });
        // A person taps "Allow" for these once.
        await this.view.cdp("Browser.grantPermissions", {
            origin: new URL(url).origin,
            permissions: ["localNetworkAccess", "localNetwork", "loopbackNetwork", "wakeLockScreen"],
        });
        await this.view.navigate(url);
    }

    evaluate<T>(js: string): Promise<T> {
        return this.view.evaluate(js) as Promise<T>;
    }

    text(): Promise<string> {
        return this.evaluate<string>("document.body.innerText");
    }

    /** A control by its accessible name (label or text), null when it is not there. */
    find(name: string): Promise<Found | null> {
        return this.evaluate(`(() => {
            const name = ${JSON.stringify(name)};
            const named = (el) => (el.getAttribute("aria-label") ?? el.labels?.[0]?.textContent ?? el.textContent).trim();
            const el = [...document.querySelectorAll("button, input, textarea, [role=radio], [role=group]")].find((el) => named(el) === name || named(el).startsWith(name + "."));
            if (!el) return null;
            const r = el.getBoundingClientRect();
            const x = r.x + r.width / 2, y = r.y + r.height / 2;
            const at = document.elementFromPoint(x, y);
            return { x, y, width: r.width, height: r.height, onTop: at !== null && el.contains(at), disabled: el.disabled === true || el.ariaDisabled === "true", value: el.value ?? null };
        })()`);
    }

    /** Waits until a person could press the control, and returns where it is. */
    async ready(name: string, ms?: number): Promise<Found> {
        return until(`"${name}" can be pressed`, async () => {
            const el = await this.find(name);
            return el?.onTop && !el.disabled ? el : null;
        }, ms);
    }

    async tap(name: string, holdMs = 0): Promise<void> {
        const { x, y } = await this.ready(name);
        await this.down(x, y, 9);
        await sleep(holdMs);
        await this.up(9);
    }

    // With touch, each id is a finger. Without, there is one mouse.

    async down(x: number, y: number, id = 1): Promise<void> {
        this.fingers.set(id, { x, y });
        if (this.size.touch) return this.touch("touchStart");
        await this.mouse("mouseMoved", x, y);
        await this.mouse("mousePressed", x, y);
    }

    async move(x: number, y: number, id = 1): Promise<void> {
        this.fingers.set(id, { x, y });
        await (this.size.touch ? this.touch("touchMove") : this.mouse("mouseMoved", x, y));
    }

    async up(id = 1): Promise<void> {
        const { x, y } = this.fingers.get(id)!;
        this.fingers.delete(id);
        await (this.size.touch ? this.touch("touchEnd") : this.mouse("mouseReleased", x, y));
    }

    async releaseAll(): Promise<void> {
        for (const id of [...this.fingers.keys()]) await this.up(id);
    }

    private async touch(type: string): Promise<void> {
        await this.view.cdp("Input.dispatchTouchEvent", { type, touchPoints: [...this.fingers].map(([id, p]) => ({ id, ...p })) });
    }

    private async mouse(type: string, x: number, y: number): Promise<void> {
        await this.view.cdp("Input.dispatchMouseEvent", { type, x, y, button: type === "mouseMoved" ? "none" : "left", buttons: this.fingers.size > 0 ? 1 : 0, clickCount: 1 });
    }

    /** Drags the thumb of a slider to a value. */
    async slide(name: string, to: number, max: number): Promise<void> {
        const THUMB = 32;
        const s = await this.ready(name);
        const at = (value: number) => s.x - s.width / 2 + THUMB / 2 + (value / max) * (s.width - THUMB);
        const from = at(Number(s.value));
        await this.down(from, s.y);
        for (let i = 1; i <= 10; i++) {
            await this.move(from + ((at(to) - from) * i) / 10, s.y);
            await sleep(20);
        }
        await this.up();
    }

    async key(type: "keyDown" | "keyUp", code: string, key: string): Promise<void> {
        const windowsVirtualKeyCode = { ArrowUp: 38, ArrowDown: 40, ArrowLeft: 37, Space: 32, Enter: 13, Tab: 9 }[code] ?? code.charCodeAt(3);
        await this.view.cdp("Input.dispatchKeyEvent", { type, code, key, windowsVirtualKeyCode });
    }

    /** Presses and releases a key that does something in a page without a mouse. */
    async press(code: "Tab" | "Enter" | "Space" | "ArrowDown"): Promise<void> {
        const text = { Enter: "\r", Space: " ", Tab: undefined, ArrowDown: undefined }[code];
        await this.view.cdp("Input.dispatchKeyEvent", { type: "keyDown", code, key: code === "Space" ? " " : code, text, windowsVirtualKeyCode: { Enter: 13, Space: 32, Tab: 9, ArrowDown: 40 }[code] });
        await this.key("keyUp", code, code === "Space" ? " " : code);
    }

    async type(text: string): Promise<void> {
        await this.view.cdp("Input.insertText", { text });
    }

    async fill(name: string, text: string): Promise<void> {
        await this.tap(name);
        await this.type(text);
    }

    /** Chooses a file in the only file field of the page. */
    async choose(path: string): Promise<void> {
        const { root } = (await this.view.cdp("DOM.getDocument")) as { root: { nodeId: number } };
        const { nodeId } = (await this.view.cdp("DOM.querySelector", { nodeId: root.nodeId, selector: "input[type=file]" })) as { nodeId: number };
        await this.view.cdp("DOM.setFileInputFiles", { nodeId, files: [path] });
    }

    async screenshot(path: string): Promise<void> {
        await Bun.write(path, await this.view.screenshot());
    }

    close(): void {
        this.view.close();
    }
}
