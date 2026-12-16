import { useEffect, useState } from "react";
import { fetchNewerCert } from "@/data/api/devices";
import { MowerControl } from "@/data/mower/control";
import { linkUrl, WifiChannel } from "@/data/mower/wifiChannel";

/** The control of a mower, connected while the component is there. Another mower needs a new component (key). */
export function useMowerControl(mower: string): MowerControl {
    const [control] = useState(() =>
        new MowerControl(
            (handlers) => new WifiChannel(linkUrl(mower), handlers),
            (after) => fetchNewerCert(mower, after),
        ),
    );

    useEffect(() => {
        const update = () => control.setVisible(!document.hidden);
        // iOS can skip visibilitychange when the page goes away.
        const leave = () => control.setVisible(false);
        document.addEventListener("visibilitychange", update);
        window.addEventListener("pagehide", leave);
        window.addEventListener("pageshow", update);
        control.open();
        return () => {
            document.removeEventListener("visibilitychange", update);
            window.removeEventListener("pagehide", leave);
            window.removeEventListener("pageshow", update);
            control.close();
        };
    }, [control]);

    return control;
}
