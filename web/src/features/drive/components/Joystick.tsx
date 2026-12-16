import { useEffect, useRef, type PointerEvent } from "react";

interface JoystickProps {
    /** Where the stick is, x to the right and y forward, each -1 to 1 within the circle. */
    x: number;
    y: number;
    disabled: boolean;
    onMove: (x: number, y: number) => void;
}

/** One finger steers it; letting go brings it back to the middle. */
export default function Joystick({ x, y, disabled, onMove }: JoystickProps) {
    /** The finger that holds it; others are ignored. */
    const finger = useRef<number | null>(null);

    // After a stop, the finger that still lies on it must not drive on.
    useEffect(() => {
        if (disabled) finger.current = null;
    }, [disabled]);

    const move = (e: PointerEvent<HTMLDivElement>) => {
        if (finger.current !== e.pointerId) return;
        const box = e.currentTarget.getBoundingClientRect();
        // The knob stays inside the circle, so its middle travels 64 % of the radius.
        const reach = (box.width / 2) * 0.64;
        const dx = (e.clientX - box.left - box.width / 2) / reach;
        const dy = (box.top + box.height / 2 - e.clientY) / reach;
        const over = Math.max(1, Math.hypot(dx, dy));
        onMove(dx / over, dy / over);
    };
    const release = (e: PointerEvent<HTMLDivElement>) => {
        if (finger.current !== e.pointerId) return;
        finger.current = null;
        onMove(0, 0);
    };

    return (
        <div
            role="group"
            aria-label="Joystick. On a keyboard: arrow keys or W, A, S, D"
            aria-disabled={disabled}
            onPointerDown={(e) => {
                if (disabled || finger.current !== null || e.button !== 0) return;
                finger.current = e.pointerId;
                e.currentTarget.setPointerCapture(e.pointerId);
                move(e);
            }}
            onPointerMove={move}
            onPointerUp={release}
            onPointerCancel={release}
            onLostPointerCapture={release}
            className={`relative aspect-square w-48 shrink-0 self-center touch-none rounded-full border-2 border-line-strong bg-raised @lg:w-44 ${disabled ? "opacity-50" : "cursor-grab active:cursor-grabbing"}`}
        >
            <div aria-hidden className="absolute inset-x-0 top-1/2 h-px bg-line-strong" />
            <div aria-hidden className="absolute inset-y-0 left-1/2 w-px bg-line-strong" />
            <div
                aria-hidden
                style={{ left: `${50 + x * 32}%`, top: `${50 - y * 32}%` }}
                className={`absolute h-[36%] w-[36%] -translate-1/2 rounded-full shadow-md ${disabled ? "bg-faint" : "bg-accent"}`}
            />
        </div>
    );
}
