import { useEffect, useEffectEvent, useState, type ReactNode } from "react";

const HOLD_MS = 1000;

interface HoldButtonProps {
    disabled: boolean;
    onHold: () => void;
    className: string;
    children: ReactNode;
}

/** A button that acts after it was held for 1 s (finger, mouse or the Enter key). The fill shows how long. */
export default function HoldButton({ disabled, onHold, className, children }: HoldButtonProps) {
    const [held, setHeld] = useState(false);
    const holding = held && !disabled;

    const done = useEffectEvent(() => {
        setHeld(false);
        onHold();
    });
    useEffect(() => {
        if (!holding) return;
        const timer = setTimeout(done, HOLD_MS);
        return () => clearTimeout(timer);
    }, [holding]);

    const release = () => setHeld(false);
    return (
        <button
            type="button"
            disabled={disabled}
            onPointerDown={(e) => e.button === 0 && setHeld(true)}
            onPointerUp={release}
            onPointerCancel={release}
            onPointerLeave={release}
            onKeyDown={(e) => e.key === "Enter" && !e.repeat && setHeld(true)}
            onKeyUp={release}
            onBlur={release}
            // A long press opens a menu on some phones.
            onContextMenu={(e) => e.preventDefault()}
            className={`relative overflow-hidden ${className}`}
        >
            <span
                aria-hidden
                style={{ transitionDuration: holding ? `${HOLD_MS}ms` : "0ms" }}
                className={`absolute inset-0 origin-left bg-danger/30 transition-transform ease-linear ${holding ? "scale-x-100" : "scale-x-0"}`}
            />
            <span className="relative">{children}</span>
        </button>
    );
}
