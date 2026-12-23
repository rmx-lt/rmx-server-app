import { afterEach, beforeEach, expect, test } from "bun:test";
import { readLastMapId, usePageStore } from "@/model/pageStore";
import { openStartMap } from "../mapBridge";

const realFetch = globalThis.fetch;
const realStorage = globalThis.localStorage;
const kept = new Map<string, string>();

beforeEach(() => {
    kept.clear();
    kept.set("rmx:last-map", "1");
    globalThis.localStorage = {
        getItem: (key: string) => kept.get(key) ?? null,
        setItem: (key: string, value: string) => void kept.set(key, value),
        removeItem: (key: string) => void kept.delete(key),
    } as unknown as Storage;
    usePageStore.setState({ page: "workbench" });
});

afterEach(() => {
    globalThis.fetch = realFetch;
    globalThis.localStorage = realStorage;
});

/** The server lists map 1, and opening it gives this answer. */
function serve(openMap: () => Response): void {
    const summary = { id: 1, name: "Garden", revision: 1, updated_at: "", mowing_area_count: 0, no_go_area_count: 0, navigation_area_count: 0 };
    globalThis.fetch = (async (url: string) => (url.endsWith("/maps") ? Response.json({ maps: [summary] }) : openMap())) as unknown as typeof fetch;
}

// The user is already in Drive and changes to the mower's Wi-Fi.
test("a network that goes away while the last map loads leaves the user where they are", async () => {
    serve(() => {
        throw new TypeError("network changed");
    });
    await openStartMap().catch(() => {});
    expect(usePageStore.getState().page).toBe("workbench");
    expect(readLastMapId()).toBe(1);
});

test("a last map that the server can't open shows Home and is forgotten", async () => {
    serve(() => Response.json({ code: "internal", message: "broken" }, { status: 500 }));
    await openStartMap();
    expect(usePageStore.getState().page).toBe("home");
    expect(readLastMapId()).toBeNull();
});

test("a page that the user opens while the maps load stays", async () => {
    kept.clear();
    usePageStore.setState({ page: "home" });
    serve(() => Response.json({}));
    const opening = openStartMap();
    usePageStore.setState({ page: "update" });
    await opening;
    expect(usePageStore.getState().page).toBe("update");
});
