import { create } from "zustand";
import { APPROVE_PATH } from "@/model/pageStore";

/** The code in the field. In a store, so the code of a link is still there after the login. */
export const useApproveCodeStore = create<{ code: string }>()(() => ({ code: "" }));

/** Takes the code of a link (`/approve#WDJB-MJHT`) out of the address, so it is not in the history. False when there is none. */
export function takeCodeFromAddress(): boolean {
    if (location.pathname !== APPROVE_PATH || location.hash.length < 2) return false;
    // At most this much: a link can come from anybody.
    useApproveCodeStore.setState({ code: location.hash.slice(1, 21) });
    history.replaceState(null, "", APPROVE_PATH);
    return true;
}
