import ConfirmationModal from "@/components/modals/confirmation-modal/ConfirmationModal";
import { checkSession } from "@/features/auth/data/session";
import UpdateMower from "@/features/update/components/UpdateMower";
import PageWindow from "@/layouts/PageWindow";
import { usePageStore } from "@/model/pageStore";

const checkLogin = () => void checkSession();
const leave = () => usePageStore.getState().setPage("home");

/** The page that updates a mower. Its button is on Home. */
export default function UpdateWindow() {
    return (
        <PageWindow>
            <UpdateMower onLeave={leave} onNoSession={checkLogin} />
            <ConfirmationModal />
        </PageWindow>
    );
}
