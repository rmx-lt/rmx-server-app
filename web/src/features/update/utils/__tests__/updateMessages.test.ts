import { describe, expect, test } from "bun:test";
import type { Command, FirmwareDownload } from "@/data/api/firmware";
import { isOpen, notNow, shortResult, updateStatus } from "@/features/update/utils/updateMessages";

const T0 = "2026-12-23T10:00:00Z";
const at = (s: number) => new Date(Date.parse(T0) + s * 1000).toISOString();
const update = (state: Command["state"], more: Partial<Command> = {}): Command => ({
    id: "a", device: "m1", cmd: "ota", params: { version: "1.2.0", size: 1_000_000 }, state, error: null, message: null, result: null,
    attempts: 1, requested_by: "dev", created_at: T0, updated_at: T0, finished_at: null, ...more,
});
const part = (more: Partial<FirmwareDownload> = {}): FirmwareDownload => ({ version: "1.2.0", sent: 250_000, size: 1_000_000, sent_at: at(60), idle: 0, ...more });

describe("the status of an update", () => {
    test("the download, with the time that is left", () => {
        const s = updateStatus("m1", update("accepted"), part());
        expect(s.progress).toBe(0.25);
        expect(s.text).toBe("250 KB of 1.0 MB. About 3 minutes left.");
        expect(updateStatus("m1", update("accepted"), part({ idle: 45 })).text).toContain("asked for nothing for");
    });
    test("a part of an earlier update or of another version does not count", () => {
        expect(updateStatus("m1", update("accepted"), part({ sent_at: at(-1) })).progress).toBe(0);
        expect(updateStatus("m1", update("accepted"), part({ version: "1.1.0" })).progress).toBe(0);
        expect(updateStatus("m1", update("accepted"), null).progress).toBe(0);
    });
    test("after the last part, the mower installs", () => {
        const s = updateStatus("m1", update("accepted"), part({ sent: 1_000_000 }));
        expect(s.title).toBe("Installing 1.2.0");
        expect(s.progress).toBeUndefined();
    });
    test("the end", () => {
        expect(updateStatus("m1", update("done", { result: { version: "1.2.0", previous: "1.1.0" } }), null)).toMatchObject({ tone: "ok", text: expect.stringContaining("Before, it ran version 1.1.0.") });
        const back = updateStatus("m1", update("failed", { error: "rolled_back" }), part());
        expect(back.title).toBe("Update to 1.2.0 was rolled back");
        expect(back.text).toContain("started its old version again by itself");
        expect(updateStatus("m1", update("failed", { error: "new_code", message: "a reason" }), null).text).toBe("The mower answered: a reason. m1 still runs its old version.");
        expect(updateStatus("m1", update("unknown"), null).tone).toBe("unknown");
    });
    test("in a few words", () => {
        expect(["done", "unknown", "accepted"].map((s) => shortResult(update(s as Command["state"])))).toEqual(["Worked", "No answer", "Running"]);
        expect(["rolled_back", "cancelled", "bad_image"].map((error) => shortResult(update("failed", { error })))).toEqual(["Rolled back", "Stopped", "Did not work"]);
        expect([update("sent"), update("accepted"), update("done"), undefined].map(isOpen)).toEqual([true, true, false, false]);
    });
});

test("when a mower cannot start an update", () => {
    const m = { online: true, version: "1.1.0", mode: "idle" };
    expect(notNow("m1", m)).toBeUndefined();
    // Very old firmware reports no mode; it must be able to update.
    expect(notNow("m1", { ...m, mode: null })).toBeUndefined();
    expect(notNow("m1", { ...m, online: false })).toContain("not connected");
    expect(notNow("m1", { ...m, mode: "path" })).toContain("Stop it first");
    expect(notNow("m1", { ...m, mode: "fault" })).toContain("fault");
});
