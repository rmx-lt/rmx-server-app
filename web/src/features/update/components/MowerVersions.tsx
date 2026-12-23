import { CircleCheck, CircleHelp, CircleX, LoaderCircle } from "lucide-react";
import { useEffect, useState } from "react";
import { useConfirmationModalStore } from "@/components/modals/confirmation-modal/confirmationModalStore";
import Button from "@/components/ui/Button";
import { ProblemBox, type Problem } from "@/components/ui/Step";
import { fetchDownload, fetchMowerFirmware, fetchUpdates, fetchVersions, startUpdate, type Command, type FirmwareDownload, type FirmwareVersion, type MowerFirmware } from "@/data/api/firmware";
import { ApiRequestError } from "@/data/api/planning";
import { downloadTime, formatSize, isOpen, notNow, serverProblem, shortResult, updateStatus, versionOf, type UpdateStatus } from "@/features/update/utils/updateMessages";

const FAST_MS = 2000;
const SLOW_MS = 10_000;
const time = new Intl.DateTimeFormat(undefined, { dateStyle: "medium", timeStyle: "short" });
const when = (t: string) => time.format(new Date(t));

interface View {
    mower: MowerFirmware;
    versions: FirmwareVersion[];
    /** Newest first. */
    updates: Command[];
    download: FirmwareDownload | null;
}

interface Props {
    name: string;
    uploads: number;
    onNoSession: () => void;
}

/** One mower: what it runs, its newest update, the versions with their buttons, and the earlier updates. */
export default function MowerVersions({ name, uploads, onNoSession }: Props) {
    const [view, setView] = useState<View>();
    const [problem, setProblem] = useState<Problem>();
    /** The server did not answer the last time. */
    const [lost, setLost] = useState<Problem>();
    const [starting, setStarting] = useState(false);
    const [starts, setStarts] = useState(0);

    useEffect(() => {
        let stopped = false;
        let timer: ReturnType<typeof setTimeout>;
        let rest: Pick<View, "mower" | "versions"> | undefined;
        let wait = SLOW_MS;
        const poll = async () => {
            try {
                const [updates, download] = await Promise.all([fetchUpdates(name), fetchDownload(name)]);
                const open = isOpen(updates[0]);
                // These are larger, and they do not change while an update runs.
                if (!rest || !open) {
                    const [mower, versions] = await Promise.all([fetchMowerFirmware(name), fetchVersions()]);
                    rest = { mower, versions };
                }
                if (stopped) return;
                setView({ ...rest, updates, download });
                setLost(undefined);
                // One more fast turn after the end: the state of the mower can come after its answer.
                const next = open ? FAST_MS : SLOW_MS;
                timer = setTimeout(poll, Math.min(wait, next));
                wait = next;
            } catch (err) {
                if (stopped) return;
                if (err instanceof ApiRequestError && err.status === 401) return onNoSession();
                setLost(serverProblem(err));
                timer = setTimeout(poll, SLOW_MS);
            }
        };
        void poll();
        return () => {
            stopped = true;
            clearTimeout(timer);
        };
    }, [name, uploads, starts, onNoSession]);

    async function start(v: FirmwareVersion) {
        setStarting(true);
        setProblem(undefined);
        try {
            const c = await startUpdate(name, v);
            setView((now) => now && { ...now, updates: [c, ...now.updates] });
            setStarts((n) => n + 1);
        } catch (err) {
            if (err instanceof ApiRequestError && err.status === 401) onNoSession();
            else setProblem(serverProblem(err));
        } finally {
            setStarting(false);
        }
    }

    const ask = (v: FirmwareVersion, now: string | null) =>
        useConfirmationModalStore.getState().requestConfirmation({
            title: `Update ${name} to ${v.version}?`,
            message: `${now ? `${name} runs version ${now} now.\n\n` : ""}The mower downloads ${formatSize(v.size)}. Over its mobile connection, this takes ${downloadTime(v)}. Then it restarts. It does no other work during the update.\n\nIf the new version does not work, the mower starts its old version again by itself.`,
            confirmLabel: "Update",
            confirmAction: () => start(v),
        });

    if (!view) return lost ? <ProblemBox problem={lost} /> : <p className="text-sm text-muted">Loading…</p>;
    const { mower, versions, updates, download } = view;
    const newest = updates[0];
    const open = isOpen(newest);
    const reason = open ? undefined : notNow(name, mower);
    return (
        <>
            <div className="rounded-xl border border-line bg-surface px-4 py-3">
                <p className="text-sm break-all text-muted">{open ? `${name} ran before this update` : `${name} runs`}</p>
                <p className="text-xl font-semibold break-all">{mower.version ?? "Unknown version"}</p>
            </div>
            {lost && <ProblemBox problem={lost} />}
            {newest && <Status status={updateStatus(name, newest, download)} at={newest.finished_at ?? newest.created_at} by={newest.requested_by} />}

            <section aria-labelledby="versions" className="flex flex-col gap-3">
                <h2 id="versions" className="text-base font-semibold">
                    Versions
                </h2>
                {reason && <p className="text-sm text-warn">{reason}</p>}
                {problem && <ProblemBox problem={problem} />}
                {versions.length === 0 && <p className="text-sm text-muted">The server has no version yet. Upload one below.</p>}
                <ul className="flex flex-col gap-2">
                    {versions.map((v) => (
                        <li key={v.version} className="flex items-center gap-3 rounded-xl border border-line bg-surface px-4 py-3">
                            <div className="min-w-0 flex-1">
                                <p className="font-semibold break-all">{v.version}</p>
                                <p className="mt-0.5 text-xs text-muted">
                                    {when(v.uploaded_at)}, {formatSize(v.size)}, from {v.uploaded_by}
                                </p>
                                {v.notes && <p className="mt-1.5 text-sm break-words whitespace-pre-line">{v.notes}</p>}
                            </div>
                            {v.version === mower.version ? (
                                <span className="shrink-0 text-sm font-medium text-ok">On the mower</span>
                            ) : (
                                <Button variant="primary" className="min-h-12 shrink-0 rounded-xl" aria-label={`Update to ${v.version}`} disabled={open || starting || reason !== undefined} onClick={() => ask(v, mower.version)}>
                                    Update
                                </Button>
                            )}
                        </li>
                    ))}
                </ul>
            </section>

            {updates.length > 1 && (
                <section aria-labelledby="earlier" className="flex flex-col gap-3">
                    <h2 id="earlier" className="text-base font-semibold">
                        Earlier updates of {name}
                    </h2>
                    <ul className="divide-y divide-line rounded-xl border border-line bg-surface px-4">
                        {updates.slice(1).map((c) => (
                            <li key={c.id} className="flex items-baseline gap-3 py-2.5 text-sm">
                                <span className="min-w-0 flex-1">
                                    <span className="font-medium break-all">{versionOf(c)}</span>
                                    <span className="block text-xs text-muted">
                                        {when(c.created_at)}
                                        {c.requested_by && `, ${c.requested_by}`}
                                    </span>
                                </span>
                                <span className={`shrink-0 ${c.state === "done" ? "text-ok" : c.state === "failed" ? "text-danger" : "text-muted"}`}>{shortResult(c)}</span>
                            </li>
                        ))}
                    </ul>
                </section>
            )}
        </>
    );
}

const ICONS = {
    busy: [LoaderCircle, "animate-spin text-accent motion-reduce:animate-none"],
    ok: [CircleCheck, "text-ok"],
    bad: [CircleX, "text-danger"],
    unknown: [CircleHelp, "text-warn"],
} as const;

function Status({ status, at, by }: { status: UpdateStatus; at: string; by: string | null }) {
    const [Icon, colour] = ICONS[status.tone];
    const percent = status.progress === undefined ? undefined : Math.floor(status.progress * 100);
    return (
        <div className="flex gap-3 rounded-xl border border-line bg-surface px-4 py-4">
            <Icon size={24} strokeWidth={1.75} aria-hidden className={`shrink-0 ${colour}`} />
            <div className="min-w-0 flex-1">
                {/* Only the title is read aloud: the text changes every two seconds. */}
                <p role="status" className="font-semibold break-words">
                    {status.title}
                </p>
                {percent !== undefined && (
                    <div className="mt-2 flex items-center gap-3">
                        <div role="progressbar" aria-label="Download" aria-valuenow={percent} aria-valuemin={0} aria-valuemax={100} className="h-2 flex-1 overflow-hidden rounded-full bg-hover">
                            <div className="h-full rounded-full bg-accent transition-[width] duration-500" style={{ width: `${percent}%` }} />
                        </div>
                        <span className="w-10 text-right text-sm tabular-nums">{percent} %</span>
                    </div>
                )}
                <p className="mt-1 text-sm break-words text-muted">{status.text}</p>
                <p className="mt-2 text-xs text-muted">
                    {when(at)}
                    {by && `, ${by}`}
                </p>
            </div>
        </div>
    );
}
