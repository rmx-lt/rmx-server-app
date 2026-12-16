import { useSyncExternalStore } from "react";

/** Whether a media query matches, also after the window or the phone turns. */
export function useMediaQuery(query: string): boolean {
    return useSyncExternalStore(
        (changed) => {
            const list = matchMedia(query);
            list.addEventListener("change", changed);
            return () => list.removeEventListener("change", changed);
        },
        () => matchMedia(query).matches,
    );
}
