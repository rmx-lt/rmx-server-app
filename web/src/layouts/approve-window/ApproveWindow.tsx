import ApproveMower from "@/features/approve/components/ApproveMower";
import { useApproveCodeStore } from "@/features/approve/stores/approveCodeStore";
import { checkSession } from "@/features/auth/data/session";
import PageWindow from "@/layouts/PageWindow";
import { usePageStore } from "@/model/pageStore";

const checkLogin = () => void checkSession();

function leave() {
    useApproveCodeStore.setState({ code: "" });
    // The link of a mower ends at /approve; a reload must show Home.
    history.replaceState(null, "", "/");
    usePageStore.getState().setPage("home");
}

/** The page that a mower links to. */
export default function ApproveWindow() {
    return (
        <PageWindow>
            <ApproveMower onLeave={leave} onNoSession={checkLogin} />
        </PageWindow>
    );
}
