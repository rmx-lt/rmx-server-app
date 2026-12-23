import type { ComponentType } from "react";
import { fetchNewerCert } from "@/data/api/devices";
import { wsUrl } from "@/data/api/paths";
import { AutoChannel } from "@/data/mower/autoChannel";
import type { ChannelHandlers, MowerChannel } from "@/data/mower/channel";
import { ServerChannel } from "@/data/mower/serverChannel";
import { linkUrl, WifiChannel } from "@/data/mower/wifiChannel";
import AutoSteps from "@/features/drive/components/AutoSteps";
import ServerSteps from "@/features/drive/components/ServerSteps";
import WifiSteps from "@/features/drive/components/WifiSteps";
import { useDriveSettingsStore } from "@/features/drive/stores/driveSettingsStore";

/** A way to the mower, with everything the driving screen needs of it. */
export interface Connection {
    connect(mower: string, handlers: ChannelHandlers): MowerChannel;
    /** What the user can do while it does not connect. */
    Steps: ComponentType;
}

const wifi: Connection = {
    connect: (mower, handlers) =>
        new WifiChannel(linkUrl(mower), handlers, {
            fetchNewer: (after) => fetchNewerCert(mower, after),
            onUntil: (until) => {
                const { certUntil } = useDriveSettingsStore.getState();
                if (certUntil[mower] !== until) useDriveSettingsStore.setState({ certUntil: { ...certUntil, [mower]: until } });
            },
        }),
    Steps: WifiSteps,
};

const server: Connection = {
    connect: (mower, handlers) => new ServerChannel(wsUrl(), mower, handlers),
    Steps: ServerSteps,
};

const auto: Connection = {
    connect: (mower, handlers) =>
        new AutoChannel(
            handlers,
            (h) => wifi.connect(mower, h),
            (h) => server.connect(mower, h),
        ),
    Steps: AutoSteps,
};

/** The Wi-Fi of the mower when it is there, else the server. `/?connection=wifi` and `/?connection=server` allow only the one, for tests. */
export function chooseConnection(): Connection {
    const only = new URLSearchParams(location.search).get("connection");
    return only === "wifi" ? wifi : only === "server" ? server : auto;
}
