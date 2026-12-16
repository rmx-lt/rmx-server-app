import { describe, expect, test } from "bun:test";
import { steer, wheelSpeeds } from "@/data/mower/steering";

describe("steer", () => {
    test("no wheel is faster than the maximum, anywhere on the joystick", () => {
        for (const max of [0, 0.3, 1.5]) {
            for (let x = -1; x <= 1; x += 0.1) {
                for (let y = -1; y <= 1; y += 0.1) {
                    const { left, right } = wheelSpeeds(steer(x, y, max));
                    expect(Math.max(Math.abs(left), Math.abs(right))).toBeLessThanOrEqual(max + 1e-9);
                }
            }
        }
    });

    test("forward, backward, and turns on the spot", () => {
        expect(steer(0, 1, 1.5)).toEqual({ v: 1.5, w: 0 });
        expect(steer(0, -0.5, 1)).toEqual({ v: -0.5, w: 0 });
        expect(steer(0, 0, 1)).toEqual({ v: 0, w: 0 });
        const right = wheelSpeeds(steer(1, 0, 0.5));
        expect(right.left).toBeCloseTo(0.5);
        expect(right.right).toBeCloseTo(-0.5);
        expect(steer(-1, 0, 0.5).w).toBeGreaterThan(0); // positive turns left
    });

    test("at the limit, speed and turn shrink together", () => {
        const full = steer(0.8, 0.8, 1);
        const half = steer(0.4, 0.4, 1);
        expect(full.w / full.v).toBeCloseTo(half.w / half.v);
        expect(wheelSpeeds(full).left).toBeCloseTo(1);
    });
});
