import { useEffect, useState } from "react";
import Button from "@/components/ui/Button";
import { ProblemBox, Step, type Problem } from "@/components/ui/Step";
import { fetchDeviceNames } from "@/data/api/devices";
import { ApiRequestError } from "@/data/api/planning";
import MowerVersions from "@/features/update/components/MowerVersions";
import UploadVersion from "@/features/update/components/UploadVersion";
import { serverProblem } from "@/features/update/utils/updateMessages";

interface Props {
    onLeave: () => void;
    /** The server does not know the session (401). */
    onNoSession: () => void;
}

/**
 * A person gives a mower another firmware version: which mower, what it runs,
 * the update that runs, the versions, and the earlier updates (wiki Server-App,
 * "The update page").
 */
export default function UpdateMower({ onLeave, onNoSession }: Props) {
    const [names, setNames] = useState<string[]>();
    const [name, setName] = useState("");
    const [problem, setProblem] = useState<Problem>();
    /** Counts the uploads: each one loads the versions again. */
    const [uploads, setUploads] = useState(0);
    const [tries, setTries] = useState(0);

    useEffect(() => {
        let stopped = false;
        fetchDeviceNames().then(
            (all) => {
                if (stopped) return;
                setProblem(undefined);
                setNames(all);
                setName(all[0] ?? "");
            },
            (err: unknown) => {
                if (stopped) return;
                if (err instanceof ApiRequestError && err.status === 401) onNoSession();
                else setProblem(serverProblem(err));
            },
        );
        return () => {
            stopped = true;
        };
    }, [tries, onNoSession]);

    return (
        <Step title="Update a mower">
            {problem && (
                <>
                    <ProblemBox problem={problem} />
                    <Button className="min-h-12 rounded-xl" onClick={() => setTries((n) => n + 1)}>
                        Try again
                    </Button>
                </>
            )}
            {names?.length === 0 && <p className="text-sm text-muted">The server does not know a mower yet. Connect a mower first.</p>}
            {names && names.length > 1 && (
                <label className="flex flex-col gap-2 text-sm font-medium">
                    Mower
                    <select className="min-h-12 w-full rounded-xl border border-line-strong bg-surface px-3 text-base text-fg outline-none focus:border-accent" value={name} onChange={(e) => setName(e.target.value)}>
                        {names.map((n) => (
                            <option key={n}>{n}</option>
                        ))}
                    </select>
                </label>
            )}
            {name && <MowerVersions key={name} name={name} uploads={uploads} onNoSession={onNoSession} />}
            {names && <UploadVersion onUploaded={() => setUploads((n) => n + 1)} onNoSession={onNoSession} />}
            <Button className="min-h-12 rounded-xl" onClick={onLeave}>
                Go to Home
            </Button>
        </Step>
    );
}
