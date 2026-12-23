import ServerSteps from "@/features/drive/components/ServerSteps";
import WifiSteps from "@/features/drive/components/WifiSteps";

/** The steps for both ways: the server from any place, the Wi-Fi next to the mower. */
export default function AutoSteps() {
    return (
        <>
            <h3 className="mb-1 font-medium">From any place, over the server</h3>
            <ServerSteps />
            <h3 className="mt-3 mb-1 font-medium">Next to the mower, over its Wi-Fi</h3>
            <WifiSteps />
        </>
    );
}
