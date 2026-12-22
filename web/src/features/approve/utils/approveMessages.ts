import { ApiRequestError } from "@/data/api/planning";
import type { MowerCodeStatus } from "@/data/api/mowerCodes";
import { formatWait } from "@/utils/formatWait";

/** What went wrong, in plain words, with the text of the server for the person who runs it. */
export interface Problem {
    text: string;
    detail?: string;
}

export const isEnded = (err: unknown) => err instanceof ApiRequestError && err.status === 404;

/** Problems that a look-up and an approval share. */
export function codeProblem(err: unknown): Problem {
    if (!(err instanceof ApiRequestError)) return { text: "Something went wrong. Try again.", detail: String(err) };
    switch (err.status) {
        case 0:
        case 502:
            return { text: "The server does not answer. Check the internet connection of this device, then try again." };
        case 400:
            return { text: "This is not a code of a mower. A code has 8 letters, for example WDJB-MJHT." };
        case 404:
            return { text: "This code is wrong, or it is too old. Compare it with the page of the mower. If they are the same, open the page of the mower again to get a new code." };
        case 429:
            return { text: `There were too many wrong codes. Try again ${err.retryAfter ? `in ${formatWait(err.retryAfter)}` : "later"}.` };
    }
    return { text: "The server could not do this. Try again later.", detail: err.message };
}

/** Why an approval was refused (409) while the code still waits: `now` is the look-up after it. */
export function refusedProblem(err: ApiRequestError, name: string, now: MowerCodeStatus): Problem {
    const text = now.names.some((n) => n.name === name)
        ? "The server cannot give access to a mower now. The person who runs the server must prepare it first. After that, try again with the code that the mower shows."
        : `The name ${name} is not ready on the server. Choose another name, or ask the person who runs the server to add ${name}.`;
    return { text, detail: err.message };
}

/** The names that the server allows: 1-32 small letters, digits and "-" (wiki Mower-Protocol §2). */
export function nameProblem(name: string): string | undefined {
    if (/^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$/.test(name) && !["app", "events", "status"].includes(name)) return undefined;
    return 'Use 1 to 32 small letters, digits and "-", for example mower-02. The words app, events and status are not allowed.';
}
