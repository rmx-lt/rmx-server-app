import { DialogTitle } from "@headlessui/react";
import { useEffect, useState } from "react";
import Button from "@/components/ui/Button";
import Modal from "@/components/ui/Modal";
import type { ConditionCommand } from "@/data/mower/channel";
import type { MowerControl } from "@/data/mower/control";
import { rowsOf, type Row } from "@/features/drive/utils/condition";

const PAGES: { cmd: ConditionCommand; label: string }[] = [
    { cmd: "status", label: "Status" },
    { cmd: "network", label: "Network" },
    { cmd: "memory", label: "Memory" },
    { cmd: "tasks", label: "Tasks" },
    { cmd: "geometry", label: "Geometry" },
];

type Answer = { cmd: ConditionCommand; rows: Row[] } | { cmd: ConditionCommand; error: string };

const messageOf = (err: unknown) => (err instanceof Error ? err.message : String(err));

function Condition({ control, canRestart }: { control: MowerControl; canRestart: boolean }) {
    const [cmd, setCmd] = useState<ConditionCommand>("status");
    const [asked, setAsked] = useState(0);
    const [answer, setAnswer] = useState<Answer | null>(null);
    const [restart, setRestart] = useState<"no" | "sure?" | string>("no");

    useEffect(() => {
        let current = true;
        control.ask(cmd).then(
            (result) => current && setAnswer({ cmd, rows: rowsOf(result) }),
            (err: unknown) => current && setAnswer({ cmd, error: messageOf(err) }),
        );
        return () => {
            current = false;
        };
    }, [control, cmd, asked]);

    const shown = answer?.cmd === cmd ? answer : null;
    return (
        <>
            <div role="group" aria-label="What to read" className="flex flex-wrap gap-2 px-6">
                {PAGES.map((p) => (
                    <Button key={p.cmd} variant={p.cmd === cmd ? "primary" : "default"} aria-pressed={p.cmd === cmd} onClick={() => setCmd(p.cmd)}>
                        {p.label}
                    </Button>
                ))}
            </div>
            <div className="min-h-40 overflow-y-auto px-6 py-4 text-sm">
                {!shown && <p className="text-muted">The app asks the mower…</p>}
                {shown && "error" in shown && (
                    <p role="alert" className="text-danger">
                        {shown.error}
                    </p>
                )}
                {shown && "rows" in shown && (
                    <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1">
                        {shown.rows.map(([label, text], i) => (
                            <div key={i} className="contents">
                                <dt className="text-muted">{label}</dt>
                                <dd className="min-w-0 break-words tabular-nums">{text}</dd>
                            </div>
                        ))}
                    </dl>
                )}
            </div>
            <div className="flex flex-wrap items-center gap-2 border-t border-line px-6 py-4">
                <Button onClick={() => setAsked((n) => n + 1)}>Read again</Button>
                {restart === "sure?" ? (
                    <Button
                        variant="danger"
                        disabled={!canRestart}
                        onClick={() => {
                            setRestart("The mower restarts. The app connects again by itself.");
                            control.ask("restart").catch((err: unknown) => setRestart(messageOf(err)));
                        }}
                    >
                        Restart now
                    </Button>
                ) : (
                    <Button disabled={!canRestart} onClick={() => setRestart("sure?")}>
                        Restart the mower
                    </Button>
                )}
                {restart !== "no" && restart !== "sure?" && (
                    <p role="status" className="text-sm text-muted">
                        {restart}
                    </p>
                )}
            </div>
        </>
    );
}

/** The condition of the mower (wiki Mower-Protocol §8.1), and the restart. It covers the stop button, so the mower must stand. */
export default function ConditionModal({ open, onClose, ...rest }: { open: boolean; onClose: () => void; control: MowerControl; canRestart: boolean }) {
    return (
        <Modal open={open} onClose={onClose} token="mower-condition" className="w-full max-w-lg">
            <div className="flex items-center justify-between px-6 pt-5 pb-3">
                <DialogTitle className="text-base font-semibold">Condition of the mower</DialogTitle>
                <Button onClick={onClose}>Close</Button>
            </div>
            <Condition {...rest} />
        </Modal>
    );
}
