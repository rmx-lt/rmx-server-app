import { useState } from "react";
import { useDriveSettingsStore } from "@/features/drive/stores/driveSettingsStore";

/** The steps to connect over the Wi-Fi of the mower. */
export default function WifiSteps() {
    const [certOld] = useState(() => {
        const { mower, certUntil } = useDriveSettingsStore.getState();
        // Never connected from here: it can be too old as well.
        return (certUntil[mower] ?? 0) * 1000 < Date.now();
    });
    return (
        <>
            <ol className="list-decimal space-y-1 pl-4">
                <li>Turn on mobile data.</li>
                <li>In the settings of the phone, join the Wi-Fi “mower” and stay on it without internet.</li>
                <li>Allow the local network for Chrome: Settings, Apps, Chrome, Local Network.</li>
            </ol>
            <p className="mt-2 text-muted">The app connects by itself.</p>
            {certOld && (
                <p className="mt-2 text-muted">
                    If it still does not connect, the certificate of the mower can be too old. Store a new one over USB, with the command <code>cert</code>.
                </p>
            )}
        </>
    );
}
