import { useRef, type ButtonHTMLAttributes } from "react";

/**
 * A button that acts when the finger goes down. A tap with a second finger,
 * while the first one holds the joystick, makes no click event on a phone.
 * Keyboards and screen readers still press it with a click.
 */
export default function PressButton({ onPress, ...rest }: Omit<ButtonHTMLAttributes<HTMLButtonElement>, "onClick" | "onPointerDown" | "onPointerUp" | "onKeyDown"> & { onPress: () => void }) {
    /** The next click comes from a finger: it acted already, or it went down elsewhere, before this button was there. */
    const ofFinger = useRef(false);
    return (
        <button
            type="button"
            {...rest}
            onPointerDown={(e) => {
                if (e.button === 0) onPress();
            }}
            onPointerUp={() => {
                ofFinger.current = true;
            }}
            // The click after a press can be missing, when the press disabled the button.
            onKeyDown={() => {
                ofFinger.current = false;
            }}
            onClick={() => {
                if (!ofFinger.current) onPress();
                ofFinger.current = false;
            }}
        />
    );
}
