import type { ComponentType } from "react";
import { fetchNewerCert } from "@/data/api/devices";
import type { ChannelHandlers, MowerChannel } from "@/data/mower/channel";
import { SimServerChannel } from "@/data/mower/simServerChannel";
import { linkUrl, WifiChannel } from "@/data/mower/wifiChannel";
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

/** The Wi-Fi of the mower. In development, `/?connection=server` takes the simulated server; the production build has no such branch. */
export function chooseConnection(): Connection {
    if (process.env.NODE_ENV === "development" && new URLSearchParams(location.search).get("connection") === "server") {
        return {
            connect: (_, handlers) => new SimServerChannel(`${location.origin.replace(/^http/, "ws")}/sim-server`, handlers),
            Steps: () => "The app connects to the simulated server by itself.",
        };
    }
    return wifi;
}
