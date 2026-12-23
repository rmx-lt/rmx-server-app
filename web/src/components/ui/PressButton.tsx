import type { ButtonHTMLAttributes } from "react";

/**
 * A button that acts when the finger goes down. A tap with a second finger,
 * while the first one holds the joystick, makes no click event on a phone.
 * Keyboards and screen readers still press it with a click.
 */
export default function PressButton({ onPress, ...rest }: Omit<ButtonHTMLAttributes<HTMLButtonElement>, "onClick" | "onPointerDown"> & { onPress: () => void }) {
    return (
        <button
            type="button"
            {...rest}
            onPointerDown={(e) => {
                if (e.button === 0) onPress();
            }}
            // The click of a finger or a mouse has a count. It acted already, or it
            // went down on another button, which this one replaced since.
            onClick={(e) => {
                if (e.detail === 0) onPress();
            }}
        />
    );
}
