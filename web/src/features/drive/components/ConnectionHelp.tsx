import { useEffect, useState } from "react";
import SettingsPanelSelect from "@/components/settings-panel/SettingsPanelRowSelect";
import { fetchDeviceNames } from "@/data/api/devices";
import { DEFAULT_MOWER, useDriveSettingsStore } from "@/features/drive/stores/driveSettingsStore";

/** A connection that works opens in less than this, so the steps do not flash. */
const SHOW_AFTER_MS = 2500;

/** The steps to connect, and the mower to connect to. Shown while there is no connection. */
export default function ConnectionHelp() {
    const mower = useDriveSettingsStore((s) => s.mower);
    const [late, setLate] = useState(false);
    const [certOld, setCertOld] = useState(false);
    const [known, setKnown] = useState<string[]>([]);

    useEffect(() => {
        const timer = setTimeout(() => {
            const { mower, certUntil } = useDriveSettingsStore.getState();
            // Never connected from here: it can be too old as well.
            setCertOld((certUntil[mower] ?? 0) * 1000 < Date.now());
            setLate(true);
        }, SHOW_AFTER_MS);
        // Without the server, the mower chosen last and the usual one stay.
        fetchDeviceNames().then(setKnown, () => {});
        return () => clearTimeout(timer);
    }, []);

    if (!late) return null;
    const names = [...new Set([mower, DEFAULT_MOWER, ...known])].sort();
    return (
        <div className="rounded-xl border border-line bg-raised px-4 py-3 text-sm text-fg">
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
            {names.length > 1 && (
                <SettingsPanelSelect
                    label="Mower"
                    value={mower}
                    onChange={(name) => useDriveSettingsStore.setState({ mower: name })}
                    options={names.map((name) => ({ value: name, label: name }))}
                />
            )}
        </div>
    );
}
