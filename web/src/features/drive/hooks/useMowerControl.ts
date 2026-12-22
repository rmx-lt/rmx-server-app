import { useEffect, useState } from "react";
import { MowerControl } from "@/data/mower/control";
import type { Connection } from "@/features/drive/data/connection";

/** The control of a mower, connected while the component is there. Another mower or connection needs a new component (key). */
export function useMowerControl(connection: Connection, mower: string): MowerControl {
    const [control] = useState(() => new MowerControl((handlers) => connection.connect(mower, handlers)));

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
