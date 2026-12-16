import { useId, type CSSProperties } from "react";

interface RangeSliderProps {
    label: string;
    /** The value as people read it, with its unit. */
    text: string;
    value: number;
    max: number;
    step: number;
    onChange: (value: number) => void;
}

/** A slider from zero with a thumb that is large enough for a finger. */
export default function RangeSlider({ label, text, value, max, step, onChange }: RangeSliderProps) {
    const id = useId();
    return (
        <div>
            <div className="flex items-baseline justify-between gap-2 text-sm">
                <label htmlFor={id} className="text-muted">
                    {label}
                </label>
                <span className="font-medium whitespace-nowrap text-fg tabular-nums">{text}</span>
            </div>
            <input
                id={id}
                type="range"
                min={0}
                max={max}
                step={step}
                value={value}
                aria-valuetext={text}
                onChange={(e) => onChange(Number(e.target.value))}
                // The arrow keys belong to the slider only while it was reached by keyboard.
                onPointerUp={(e) => e.currentTarget.blur()}
                style={{ "--fill": `${(value / max) * 100}%` } as CSSProperties}
                className="range-slider"
            />
        </div>
    );
}
