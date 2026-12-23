import { useRef, useState } from "react";
import Button from "@/components/ui/Button";
import { ProblemBox, type Problem } from "@/components/ui/Step";
import { MAX_FIRMWARE_BYTES, uploadVersion } from "@/data/api/firmware";
import { ApiRequestError } from "@/data/api/planning";
import { formatSize, serverProblem } from "@/features/update/utils/updateMessages";

const field = "w-full rounded-xl border border-line-strong bg-surface px-3 py-2.5 text-base text-fg outline-none focus:border-accent disabled:opacity-60";

interface Props {
    onUploaded: () => void;
    onNoSession: () => void;
}

/** A person adds a version by hand. Normally the build of the firmware does it. */
export default function UploadVersion({ onUploaded, onNoSession }: Props) {
    const input = useRef<HTMLInputElement>(null);
    const [file, setFile] = useState<File>();
    const [notes, setNotes] = useState("");
    const [busy, setBusy] = useState(false);
    const [problem, setProblem] = useState<Problem>();
    const [done, setDone] = useState("");

    async function upload(chosen: File) {
        setProblem(undefined);
        setDone("");
        if (chosen.size > MAX_FIRMWARE_BYTES) return setProblem({ text: `The file is too large. The mower has room for ${formatSize(MAX_FIRMWARE_BYTES)}.` });
        setBusy(true);
        try {
            const v = await uploadVersion(chosen, notes);
            setDone(`Version ${v.version} is on the server.`);
            setNotes("");
            setFile(undefined);
            if (input.current) input.current.value = "";
            onUploaded();
        } catch (err) {
            if (err instanceof ApiRequestError && err.status === 401) onNoSession();
            else setProblem(serverProblem(err));
        } finally {
            setBusy(false);
        }
    }

    return (
        <section aria-labelledby="upload">
            <form
                className="flex flex-col gap-3"
                onSubmit={(e) => {
                    e.preventDefault();
                    if (file) void upload(file);
                }}
            >
                <h2 id="upload" className="text-base font-semibold">
                    Upload a version
                </h2>
                <label className="flex flex-col gap-2 text-sm font-medium">
                    Firmware file (.bin)
                    <input
                        ref={input}
                        type="file"
                        accept=".bin"
                        className={`${field} file:mr-3 file:cursor-pointer file:rounded-lg file:border-0 file:bg-hover file:px-3 file:py-1.5 file:text-sm file:text-fg`}
                        disabled={busy}
                        onChange={(e) => {
                            setFile(e.target.files?.[0]);
                            setProblem(undefined);
                            setDone("");
                        }}
                    />
                </label>
                <label className="flex flex-col gap-2 text-sm font-medium">
                    What is new (optional)
                    <textarea className={field} rows={2} maxLength={2000} value={notes} disabled={busy} onChange={(e) => setNotes(e.target.value)} />
                </label>
                {problem && <ProblemBox problem={problem} />}
                <p role="status" className="text-sm text-ok empty:hidden">
                    {done}
                </p>
                <Button type="submit" className="min-h-12 rounded-xl" disabled={busy || !file}>
                    {busy ? "Uploading…" : "Upload"}
                </Button>
            </form>
        </section>
    );
}
