import { create } from "zustand";

/** Which page shows: Home (the maps), the workbench (the open map), the page that approves the code of a mower or the page that updates one. No router: this is the whole navigation. */
export type Page = "home" | "workbench" | "approve" | "update";

/** The page of a mower links here, with its code after the "#" (wiki Mower-Protocol §18). */
export const APPROVE_PATH = "/approve";

const LAST_MAP_KEY = "rmx:last-map";

/** The id of the map opened last in this browser, or null. */
export function readLastMapId(): number | null {
    try {
        const id = Number(localStorage.getItem(LAST_MAP_KEY));
        return Number.isInteger(id) && id > 0 ? id : null;
    } catch {
        return null;
    }
}

/** Remembers the map opened last (null forgets it). Storage may be blocked; then nothing is kept. */
export function rememberLastMapId(id: number | null): void {
    try {
        if (id === null || id <= 0) localStorage.removeItem(LAST_MAP_KEY);
        else localStorage.setItem(LAST_MAP_KEY, String(id));
    } catch {
        // Not remembered; the next start shows Home.
    }
}

/** The page at the start. */
export function startPage(path: string): Page {
    if (path === APPROVE_PATH) return "approve";
    // Home right away for a first visit, so the workbench does not flash.
    return readLastMapId() === null ? "home" : "workbench";
}

export const usePageStore = create<{ page: Page; setPage: (page: Page) => void }>()((set) => ({
    page: startPage(globalThis.location?.pathname ?? "/"),
    setPage: (page) => set({ page }),
}));
