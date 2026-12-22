import { CircleCheck, CircleX, LoaderCircle } from "lucide-react";
import { useEffect, useState } from "react";
import Button from "@/components/ui/Button";
import { lookupMowerCode, type MowerCodeStatus } from "@/data/api/mowerCodes";
import { ApiRequestError } from "@/data/api/planning";
import { Step, Warning } from "@/features/approve/components/Step";
import { isEnded } from "@/features/approve/utils/approveMessages";

const POLL_MS = 3000;
const date = new Intl.DateTimeFormat(undefined, { dateStyle: "long" });

interface Props {
    code: string;
    first: MowerCodeStatus;
    /** The code was approved before this visit. */
    before: boolean;
    onRestart: () => void;
    onLeave: () => void;
    onNoSession: () => void;
}

/** What the mower does with its access: it waits, it is done, or why it failed. */
export default function ApproveResult({ code, first, before, onRestart, onLeave, onNoSession }: Props) {
    const [status, setStatus] = useState(first);
    const [ended, setEnded] = useState(false);
    const [offline, setOffline] = useState(false);
    const over = ended || status.state === "in_use";

    useEffect(() => {
        if (over) return;
        let stopped = false;
        let timer: ReturnType<typeof setTimeout>;
        const poll = async () => {
            let wait = POLL_MS;
            try {
                const now = await lookupMowerCode(code);
                if (stopped) return;
                setStatus(now);
                setOffline(false);
            } catch (err) {
                if (stopped) return;
                // After its end the server does not know the code. Asking again would count as a wrong code.
                if (isEnded(err)) return setEnded(true);
                if (err instanceof ApiRequestError && err.status === 401) onNoSession();
                else setOffline(true);
                if (err instanceof ApiRequestError && err.retryAfter) wait = err.retryAfter * 1000;
            }
            timer = setTimeout(poll, wait);
        };
        timer = setTimeout(poll, POLL_MS);
        return () => {
            stopped = true;
            clearTimeout(timer);
        };
    }, [code, over, onNoSession]);

    const name = status.name ?? "The mower";
    const collected = status.state === "collected";
    const [Icon, colour, title, text] =
        status.state === "in_use"
            ? ([CircleCheck, "text-ok", `${name} is connected`, `The mower has its access, and it is connected to the server.${status.cert_until ? ` The access ends on ${date.format(new Date(status.cert_until))}. After that, the mower shows a new code.` : ""}`] as const)
            : ended
              ? ([
                    CircleX,
                    "text-danger",
                    collected ? `${name} did not connect` : `${name} did not get its access`,
                    collected
                        ? "The mower has its access, but it did not connect to the server in time. Check that the mower is on and has internet. It connects by itself when it can. If its page shows a new code, start again with that code."
                        : "The mower did not ask for its access in time. Open the page of the mower again. It shows a new code. Then start again with that code.",
                ] as const)
              : collected
                ? ([LoaderCircle, "animate-spin text-accent motion-reduce:animate-none", `${name} has its access`, "Now the mower connects to the server. This can take a minute."] as const)
                : ([LoaderCircle, "animate-spin text-accent motion-reduce:animate-none", `Waiting for ${name}`, "Keep the page of the mower open. The mower gets its access in a few seconds."] as const);

    return (
        <Step title="Result">
            {before && (
                <Warning title={`This code was used before, for the name ${name}`}>
                    A code works only one time. If you or a person you know did not do this, tell the person who runs the server now.
                </Warning>
            )}
            <div role="status" className="flex gap-3 rounded-xl border border-line bg-surface px-4 py-4">
                <Icon size={24} strokeWidth={1.75} aria-hidden className={`shrink-0 ${colour}`} />
                <div className="min-w-0">
                    <p className="font-semibold break-words">{title}</p>
                    <p className="mt-1 text-sm text-muted">{text}</p>
                    {offline && !over && <p className="mt-2 text-sm text-warn">The server does not answer now. This page tries again by itself.</p>}
                </div>
            </div>
            <div className="flex gap-3">
                <Button variant={ended ? "primary" : "default"} className="min-h-12 flex-1 rounded-xl" onClick={onRestart}>
                    {ended ? "Start again" : "Connect another mower"}
                </Button>
                <Button variant={status.state === "in_use" ? "primary" : "default"} className="min-h-12 flex-1 rounded-xl" onClick={onLeave}>
                    Go to Home
                </Button>
            </div>
        </Step>
    );
}
