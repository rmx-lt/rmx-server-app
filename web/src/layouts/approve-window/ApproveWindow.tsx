import AppHeaderLogoBox from "@/components/app-header/AppHeaderLogoBox";
import ApproveMower from "@/features/approve/components/ApproveMower";
import { useApproveCodeStore } from "@/features/approve/stores/approveCodeStore";
import { checkSession } from "@/features/auth/data/session";
import BottomBar from "@/layouts/bottom-bar/BottomBar";
import { usePageStore } from "@/model/pageStore";

const checkLogin = () => void checkSession();

function leave() {
    useApproveCodeStore.setState({ code: "" });
    // The link of a mower ends at /approve; a reload must show Home.
    history.replaceState(null, "", "/");
    usePageStore.getState().setPage("home");
}

/** The page that a mower links to: one column, the same on a phone and on a PC. */
export default function ApproveWindow() {
    return (
        <div className="flex h-full w-full flex-col overflow-hidden bg-page text-fg">
            <header className="flex shrink-0 items-center gap-2.5 border-b border-line bg-surface px-4 py-2">
                <AppHeaderLogoBox />
                <span className="text-base font-semibold tracking-wide">RMX</span>
            </header>
            <main className="min-h-0 flex-1 overflow-y-auto">
                <div className="mx-auto w-full max-w-lg px-4 py-6 md:py-12">
                    <ApproveMower onLeave={leave} onNoSession={checkLogin} />
                </div>
            </main>
            <BottomBar />
        </div>
    );
}
