import { useEffect } from "react";

/** Keeps the screen on while active. The browser ends it itself when the page is hidden, which also ends the driving. */
export function useWakeLock(active: boolean): void {
    useEffect(() => {
        if (!active || !("wakeLock" in navigator)) return;
        // Refused, for example with a low battery: the screen goes off as usual.
        const lock = navigator.wakeLock.request("screen").catch(() => null);
        return () => void lock.then((l) => l?.release());
    }, [active]);
}
