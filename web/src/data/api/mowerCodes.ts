import type { MowerCodeApproval } from "./generated/MowerCodeApproval";
import type { MowerCodeLookup } from "./generated/MowerCodeLookup";
import type { MowerCodeStatus } from "./generated/MowerCodeStatus";
import { request } from "./planning";

// The one-time codes of the mowers (wiki Server-App, "Certificates by one-time
// code"). A code is only in the body: the proxy logs addresses.

export type { MowerCodeStatus };

/** POST /api/mower-codes/lookup: how far the code is, and the names to choose from. It changes nothing. */
export function lookupMowerCode(code: string): Promise<MowerCodeStatus> {
    return request<MowerCodeStatus>("POST", "/mower-codes/lookup", { code } satisfies MowerCodeLookup);
}

/** POST /api/mower-codes/approve: gives the mower with this code the access of `name`. */
export function approveMowerCode(code: string, name: string): Promise<MowerCodeStatus> {
    return request<MowerCodeStatus>("POST", "/mower-codes/approve", { code, name } satisfies MowerCodeApproval);
}
