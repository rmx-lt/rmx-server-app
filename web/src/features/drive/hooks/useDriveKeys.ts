import { useEffect, useEffectEvent } from "react";

/** Keys held down to a joystick position. Turning while moving is half as strong, or a curve would stop one wheel. */
export function stickOfKeys(held: ReadonlySet<string>): { x: number; y: number } {
    const on = (...codes: string[]) => (codes.some((c) => held.has(c)) ? 1 : 0);
    const y = on("KeyW", "ArrowUp") - on("KeyS", "ArrowDown");
    const x = on("KeyD", "ArrowRight") - on("KeyA", "ArrowLeft");
    return { x: y === 0 ? x : x / 2, y };
}

const DRIVE_KEYS = new Set(["KeyW", "KeyA", "KeyS", "KeyD", "ArrowUp", "ArrowLeft", "ArrowDown", "ArrowRight"]);

const typing = (el: EventTarget | null) => el instanceof HTMLElement && el.matches("input:not([type=range]), textarea");
const onSlider = (el: EventTarget | null) => el instanceof HTMLElement && el.matches("input[type=range]");

/** Arrow keys or WASD steer, Space stops. Off while something covers the screen. */
export function useDriveKeys(enabled: boolean, onStick: (x: number, y: number) => void, onStop: () => void): void {
    const steer = useEffectEvent(onStick);
    const stop = useEffectEvent(onStop);
    useEffect(() => {
        if (!enabled) return;
        const held = new Set<string>();
        const update = () => {
            const { x, y } = stickOfKeys(held);
            steer(x, y);
        };
        const down = (e: KeyboardEvent) => {
            if (typing(e.target) || e.ctrlKey || e.altKey || e.metaKey) return;
            if (e.code === "Space") {
                e.preventDefault(); // it would also press the focused button
                if (!e.repeat) stop();
            } else if (DRIVE_KEYS.has(e.code) && !(onSlider(e.target) && e.code.startsWith("Arrow"))) {
                e.preventDefault();
                if (e.repeat) return;
                held.add(e.code);
                update();
            }
        };
        const up = (e: KeyboardEvent) => {
            if (held.delete(e.code)) update();
        };
        const blur = () => {
            if (held.size === 0) return;
            held.clear();
            update();
        };
        window.addEventListener("keydown", down, true);
        window.addEventListener("keyup", up, true);
        window.addEventListener("blur", blur);
        return () => {
            window.removeEventListener("keydown", down, true);
            window.removeEventListener("keyup", up, true);
            window.removeEventListener("blur", blur);
            blur();
        };
    }, [enabled]);
}
