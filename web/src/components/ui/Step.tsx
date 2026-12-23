import { CircleAlert, TriangleAlert } from "lucide-react";
import { useLayoutEffect, useRef, type ReactNode } from "react";

/** What went wrong, in plain words, with the text of the server for the person who runs it. */
export interface Problem {
    text: string;
    detail?: string;
}

/** A page of one column, or one step of it: its heading takes the focus, so a screen reader and the Tab key start here. */
export function Step({ title, children }: { title: string; children: ReactNode }) {
    const heading = useRef<HTMLHeadingElement>(null);
    // Before the step is visible, and not when the focus is in the step already
    // (StrictMode runs this again later): a person who uses the keys must keep it.
    useLayoutEffect(() => {
        const h = heading.current;
        if (!h || h.parentElement?.contains(document.activeElement)) return;
        h.focus();
        // The step before can be scrolled down.
        h.scrollIntoView({ block: "start" });
    }, []);
    return (
        <section className="flex flex-col gap-5">
            <h1 ref={heading} tabIndex={-1} className="scroll-mt-6 text-2xl font-semibold outline-none">
                {title}
            </h1>
            {children}
        </section>
    );
}

export function ProblemBox({ problem }: { problem: Problem }) {
    return (
        <div role="alert" className="flex gap-3 rounded-xl border border-danger bg-danger-soft px-4 py-3 text-sm text-fg">
            <CircleAlert size={18} strokeWidth={1.75} aria-hidden className="mt-0.5 shrink-0 text-danger" />
            <div className="min-w-0">
                <p>{problem.text}</p>
                {problem.detail && <p className="mt-2 text-xs break-words text-muted">For the person who runs the server: {problem.detail}</p>}
            </div>
        </div>
    );
}

export function Warning({ title, children }: { title: string; children: ReactNode }) {
    return (
        <div className="flex gap-3 rounded-xl border border-warn px-4 py-3 text-sm text-fg">
            <TriangleAlert size={18} strokeWidth={1.75} aria-hidden className="mt-0.5 shrink-0 text-warn" />
            <div className="min-w-0">
                <p className="font-semibold">{title}</p>
                <p className="mt-1">{children}</p>
            </div>
        </div>
    );
}
