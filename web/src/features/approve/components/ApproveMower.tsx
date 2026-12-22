import { useEffect, useId, useState, type FormEvent } from "react";
import Button from "@/components/ui/Button";
import { approveMowerCode, lookupMowerCode, type MowerCodeStatus } from "@/data/api/mowerCodes";
import { ApiRequestError } from "@/data/api/planning";
import ApproveResult from "@/features/approve/components/ApproveResult";
import { ProblemBox, Step, Warning } from "@/features/approve/components/Step";
import { takeCodeFromAddress, useApproveCodeStore } from "@/features/approve/stores/approveCodeStore";
import { codeProblem, isEnded, nameProblem, refusedProblem, type Problem } from "@/features/approve/utils/approveMessages";

const field = "min-h-12 w-full rounded-xl border border-line-strong bg-surface px-3 text-base text-fg outline-none focus:border-accent disabled:opacity-60";
const big = "min-h-12 flex-1 rounded-xl";

type At =
    | { step: "code" }
    | { step: "name"; status: MowerCodeStatus }
    | { step: "confirm"; status: MowerCodeStatus; name: string }
    /** `before`: another approval of the code came first. */
    | { step: "result"; status: MowerCodeStatus; before: boolean };

interface Props {
    onLeave: () => void;
    /** The server does not know the session (401). */
    onNoSession: () => void;
}

/**
 * A person gives a mower its name and its access: the code, the name, a last
 * look, the result (wiki Server-App, "The page for the code"). Nothing is
 * approved before the person confirms, also with the code of a link.
 */
export default function ApproveMower({ onLeave, onNoSession }: Props) {
    const code = useApproveCodeStore((s) => s.code);
    const [at, setAt] = useState<At>({ step: "code" });
    const [name, setName] = useState("");
    const [problem, setProblem] = useState<Problem>();
    const [busy, setBusy] = useState(false);

    const go = (next: At) => {
        setProblem(undefined);
        setAt(next);
    };
    const restart = () => {
        useApproveCodeStore.setState({ code: "" });
        setName("");
        go({ step: "code" });
    };

    useEffect(() => {
        // A second link in the same tab changes only the part after the "#".
        const onLink = () => {
            if (!takeCodeFromAddress()) return;
            setProblem(undefined);
            setName("");
            setAt({ step: "code" });
        };
        window.addEventListener("hashchange", onLink);
        return () => window.removeEventListener("hashchange", onLink);
    }, []);

    /** Runs a request; an error becomes a text, with the session checked first. */
    async function run(work: () => Promise<void>) {
        setBusy(true);
        setProblem(undefined);
        try {
            await work();
        } catch (err) {
            if (err instanceof ApiRequestError && err.status === 401) onNoSession();
            else setProblem(codeProblem(err));
        } finally {
            setBusy(false);
        }
    }

    const lookup = () =>
        run(async () => {
            const status = await lookupMowerCode(code);
            go(status.state === "waiting" ? { step: "name", status } : { step: "result", status, before: true });
        });

    const approve = (chosen: string) =>
        run(async () => {
            try {
                go({ step: "result", status: await approveMowerCode(code, chosen), before: false });
            } catch (err) {
                if (!(err instanceof ApiRequestError)) throw err;
                if (isEnded(err)) {
                    go({ step: "code" });
                    throw err;
                }
                if (err.status !== 409) throw err;
                const now = await lookupMowerCode(code);
                // The same name: the answer to the first try was lost.
                if (now.state !== "waiting") return go({ step: "result", status: now, before: now.name !== chosen });
                setAt({ step: "name", status: now });
                setProblem(refusedProblem(err, chosen, now));
            }
        });

    if (at.step === "result") {
        return <ApproveResult code={code} first={at.status} before={at.before} onRestart={restart} onLeave={onLeave} onNoSession={onNoSession} />;
    }
    if (at.step === "confirm") {
        return (
            <Confirm
                code={code}
                name={at.name}
                inUse={at.status.names.some((n) => n.name === at.name && n.cert_until !== null)}
                busy={busy}
                problem={problem}
                onBack={() => go({ step: "name", status: at.status })}
                onConfirm={() => void approve(at.name)}
            />
        );
    }
    if (at.step === "name") {
        return (
            <ChooseName
                key="name"
                status={at.status}
                name={name}
                setName={setName}
                problem={problem}
                onBack={() => go({ step: "code" })}
                onNext={() => go({ step: "confirm", status: at.status, name })}
            />
        );
    }
    return (
        <Step title="Connect a mower">
            <p className="text-sm text-muted">
                A mower that has no access to the server shows a code on its own page. This is a new mower, or a mower with an access that ended. Type the code here.
            </p>
            {problem && <ProblemBox problem={problem} />}
            <form
                className="flex flex-col gap-5"
                onSubmit={(e: FormEvent) => {
                    e.preventDefault();
                    void lookup();
                }}
            >
                <label className="flex flex-col gap-2 text-sm font-medium">
                    Code of the mower
                    <input
                        className={`${field} font-mono text-xl tracking-widest uppercase placeholder:text-faint`}
                        value={code}
                        onChange={(e) => useApproveCodeStore.setState({ code: e.target.value })}
                        placeholder="XXXX-XXXX"
                        maxLength={20}
                        autoComplete="off"
                        autoCapitalize="characters"
                        autoCorrect="off"
                        spellCheck={false}
                        disabled={busy}
                    />
                </label>
                <div className="flex gap-3">
                    <Button className={big} onClick={onLeave}>
                        Cancel
                    </Button>
                    <Button type="submit" variant="primary" className={big} disabled={busy || !code.trim()}>
                        {busy ? "Looking…" : "Continue"}
                    </Button>
                </div>
            </form>
        </Step>
    );
}

interface ChooseNameProps {
    status: MowerCodeStatus;
    name: string;
    setName: (name: string) => void;
    problem?: Problem;
    onBack: () => void;
    onNext: () => void;
}

function ChooseName({ status, name, setName, problem, onBack, onNext }: ChooseNameProps) {
    const hintId = useId();
    const known = status.names.some((n) => n.name === name);
    const [other, setOther] = useState((name !== "" && !known) || status.names.length === 0);
    const [wrong, setWrong] = useState<string>();
    const row = "flex min-h-12 cursor-pointer items-center gap-3 rounded-xl border border-line-strong bg-surface px-3 text-sm hover:bg-hover has-checked:border-accent has-focus-visible:outline-2 has-focus-visible:outline-accent";
    return (
        <Step title="Which mower is this?">
            {problem && <ProblemBox problem={problem} />}
            <form
                noValidate
                className="flex flex-col gap-5"
                onSubmit={(e) => {
                    e.preventDefault();
                    const bad = nameProblem(name);
                    setWrong(bad);
                    if (!bad) onNext();
                }}
            >
                <fieldset className="flex flex-col gap-2">
                    <legend className="mb-3 text-sm text-muted">Choose the name of the mower. If the mower had a name before, choose the same name again.</legend>
                    {status.names.map((n) => (
                        <label key={n.name} className={row}>
                            <input
                                type="radio"
                                name="mower-name"
                                className="h-4 w-4 shrink-0 accent-accent"
                                checked={!other && name === n.name}
                                onChange={() => {
                                    setOther(false);
                                    setWrong(undefined);
                                    setName(n.name);
                                }}
                            />
                            <span className="min-w-0 flex-1 font-medium break-all">{n.name}</span>
                            {n.cert_until !== null && (
                                <span className="shrink-0 text-xs font-medium text-warn">
                                    <span className="sr-only">. </span>In use
                                </span>
                            )}
                        </label>
                    ))}
                    {status.names.length > 0 && (
                        <label className={row}>
                            <input
                                type="radio"
                                name="mower-name"
                                className="h-4 w-4 shrink-0 accent-accent"
                                checked={other}
                                onChange={() => {
                                    setOther(true);
                                    setName("");
                                }}
                            />
                            <span className="font-medium">Another name</span>
                        </label>
                    )}
                </fieldset>
                {other && (
                    <div className="flex flex-col gap-2">
                        <label className="flex flex-col gap-2 text-sm font-medium">
                            New name
                            <input
                                className={field}
                                value={name}
                                onChange={(e) => {
                                    setWrong(undefined);
                                    setName(e.target.value);
                                }}
                                aria-invalid={wrong ? true : undefined}
                                aria-describedby={hintId}
                                maxLength={32}
                                autoComplete="off"
                                autoCapitalize="none"
                                autoCorrect="off"
                                spellCheck={false}
                            />
                        </label>
                        <p id={hintId} role={wrong ? "alert" : undefined} className={`text-xs ${wrong ? "text-danger" : "text-muted"}`}>
                            {wrong ?? "The person who runs the server must add a new name first."}
                        </p>
                    </div>
                )}
                <div className="flex gap-3">
                    <Button className={big} onClick={onBack}>
                        Back
                    </Button>
                    <Button type="submit" variant="primary" className={big} disabled={!name}>
                        Continue
                    </Button>
                </div>
            </form>
        </Step>
    );
}

interface ConfirmProps {
    code: string;
    name: string;
    inUse: boolean;
    busy: boolean;
    problem?: Problem;
    onBack: () => void;
    onConfirm: () => void;
}

function Confirm({ code, name, inUse, busy, problem, onBack, onConfirm }: ConfirmProps) {
    const [seen, setSeen] = useState(false);
    const letters = code.replace(/[\s-]/g, "").toUpperCase();
    return (
        <Step title={`Give access to ${name}?`}>
            <form
                className="flex flex-col gap-5"
                onSubmit={(e) => {
                    e.preventDefault();
                    onConfirm();
                }}
            >
                <div>
                    <p className="text-sm text-muted">Look at the page of the mower in front of you. It must show this code:</p>
                    <p className="mt-2 rounded-xl border border-line bg-surface py-3 text-center font-mono text-2xl font-semibold tracking-widest">
                        {letters.slice(0, 4)}-{letters.slice(4)}
                    </p>
                </div>
                <div className="text-sm">
                    <h2 className="font-semibold">What will happen</h2>
                    <ul className="mt-1 list-disc space-y-1 pl-5">
                        <li>The mower with this code gets the name {name}.</li>
                        <li>It gets access to the server, and it connects by itself.</li>
                        {inUse && <li>The access that {name} has now will end.</li>}
                    </ul>
                </div>
                {inUse && (
                    <Warning title={`The name ${name} is in use`}>
                        If another mower works with this name, it can lose its connection at once, even before the new one connects. Continue only if this is the same mower, or if it replaces the old one.
                    </Warning>
                )}
                <Warning title="Did somebody send you this code or a link?">
                    Then stop here. A stranger can also ask for a code and send it to you. If you approve it, the stranger gets the access of your mower. Approve only a code that you read on the mower yourself.
                </Warning>
                <label className="flex min-h-12 cursor-pointer items-center gap-3 text-sm font-medium">
                    <input type="checkbox" className="h-5 w-5 shrink-0 accent-accent" checked={seen} onChange={(e) => setSeen(e.target.checked)} disabled={busy} />
                    I see this code on the page of my mower
                </label>
                {problem && <ProblemBox problem={problem} />}
                <div className="flex gap-3">
                    <Button className={big} onClick={onBack} disabled={busy}>
                        Back
                    </Button>
                    <Button type="submit" variant={inUse ? "danger" : "primary"} className={big} disabled={busy || !seen}>
                        {busy ? "Working…" : inUse ? "Replace the access" : "Give access"}
                    </Button>
                </div>
            </form>
        </Step>
    );
}
