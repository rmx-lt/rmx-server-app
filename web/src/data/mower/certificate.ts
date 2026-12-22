import { CommandError } from "./channel";

/** §17.6: one part of a new certificate. Only the direct link takes it. */
export interface CertCommand {
    cmd: "cert";
    part: number;
    parts: number;
    data: string;
}

/** The server's certificate for a mower, when it ends later than `after`. */
export type FetchNewerCert = (after: number) => Promise<{ cert_until: number; pem: string } | null>;

/** A message to the mower holds at most this much of the text. */
const PART_LENGTH = 2048;
const WARN_BEFORE_S = 14 * 86400;

/**
 * Brings the mower a newer certificate, when the server has one (wiki
 * Mower-Protocol §17.6). The text has the private key: it stays in this
 * function, and no error or log names it.
 *
 * `free` says whether the mower still takes it; when not, the result is
 * `interrupted`, and the mower keeps the one it has.
 */
export async function renewCertificate(
    until: number,
    fetchNewer: FetchNewerCert,
    send: (part: CertCommand) => Promise<unknown>,
    free: () => boolean,
): Promise<"renewed" | "none" | "failed" | "interrupted"> {
    try {
        const cert = await fetchNewer(until);
        if (cert === null || cert.cert_until <= until) return "none";
        const parts = Math.ceil(cert.pem.length / PART_LENGTH);
        for (let part = 1; part <= parts; part++) {
            if (!free()) return "interrupted";
            await send({ cmd: "cert", part, parts, data: cert.pem.slice((part - 1) * PART_LENGTH, part * PART_LENGTH) });
        }
        return "renewed";
    } catch (err) {
        return err instanceof CommandError && err.code === "wrong_mode" ? "interrupted" : "failed";
    }
}

/** A certificate that ends at `until` (Unix time) has less than 14 days left. */
export function warnsOfEnd(until: number): boolean {
    return until - Date.now() / 1000 < WARN_BEFORE_S;
}
