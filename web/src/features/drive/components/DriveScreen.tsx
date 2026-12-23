import { OctagonX } from "lucide-react";
import { useEffect, useState, type ReactNode } from "react";
import { useStore } from "zustand";
import Button from "@/components/ui/Button";
import PressButton from "@/components/ui/PressButton";
import RangeSlider from "@/components/ui/RangeSlider";
import { stands, type MowerState } from "@/data/mower/channel";
import ConditionModal from "@/features/drive/components/ConditionModal";
import ConnectionHelp from "@/features/drive/components/ConnectionHelp";
import HoldButton from "@/features/drive/components/HoldButton";
import Joystick from "@/features/drive/components/Joystick";
import { chooseConnection, type Connection } from "@/features/drive/data/connection";
import { useDriveKeys } from "@/features/drive/hooks/useDriveKeys";
import { useMowerControl } from "@/features/drive/hooks/useMowerControl";
import { useWakeLock } from "@/features/drive/hooks/useWakeLock";
import { MAX_BLADE_RPM, MAX_SPEED, useDriveSettingsStore } from "@/features/drive/stores/driveSettingsStore";
import { useUiShellStore } from "@/features/ui-manager/stores/uiShellStore";
import { useMediaQuery } from "@/hooks/useMediaQuery";

const MODE_TEXT: Record<MowerState["mode"], string> = { idle: "Idle", manual: "Manual", recording: "Recording", path: "On a path", fault: "Fault" };

/** The base of the large buttons; the colours come on top. */
const button = "min-h-12 cursor-pointer touch-none rounded-xl border px-3 text-sm font-medium transition-colors disabled:cursor-not-allowed disabled:opacity-40";

function Value({ label, children }: { label: string; children: ReactNode }) {
    return (
        <div className="min-w-0 rounded-lg bg-raised px-1.5 py-1.5">
            <dt className="truncate text-xs text-muted">{label}</dt>
            <dd className="truncate text-sm font-medium text-fg tabular-nums">{children}</dd>
        </div>
    );
}

const number = (v: unknown, digits = 0) => (typeof v === "number" ? (v || 0).toFixed(digits) : "–");

/** Something hides the driving screen, and with it the stop button. */
function useCovered(): boolean {
    const { settingsOpen, sideOpen, rightOpen } = useUiShellStore();
    // Below these widths the panels float over the screen.
    const sideFloats = useMediaQuery("(max-width: 767px)");
    const rightFloats = useMediaQuery("(max-width: 1023px)");
    return settingsOpen || (sideOpen && sideFloats) || (rightOpen && rightFloats);
}

function Controls({ connection, mower }: { connection: Connection; mower: string }) {
    const control = useMowerControl(connection, mower);
    const { link, detail, notice, state, metrics, driving, canStart, otherDriver, stick, message } = useStore(control.store);
    const maxSpeed = useDriveSettingsStore((s) => s.maxSpeed);
    const bladeRpm = useDriveSettingsStore((s) => s.bladeRpm);
    const [condition, setCondition] = useState(false);
    const covered = useCovered() || condition;

    useEffect(() => control.setMaxSpeed(maxSpeed), [control, maxSpeed]);
    useEffect(() => control.setBladeRpm(bladeRpm), [control, bladeRpm]);
    useEffect(() => {
        if (covered) control.stopOwn();
    }, [control, covered]);
    useWakeLock(driving);
    useDriveKeys(
        !covered,
        (x, y) => control.steer(x, y),
        () => control.stop(),
    );

    const connected = link === "open";
    const bladeOn = metrics["blade.on"] === true;

    return (
        <>
            <ConditionModal open={condition} onClose={() => setCondition(false)} control={control} canRestart={state !== null && stands(state.mode)} />
            <div className="flex min-h-0 flex-1 touch-pan-y flex-col gap-2 overflow-y-auto overscroll-contain">
                <div className="flex min-h-8 items-center gap-2 text-sm">
                    <span aria-hidden className={`h-2.5 w-2.5 shrink-0 rounded-full ${connected ? "bg-ok" : "bg-warn"}`} />
                    <span role="status" className="min-w-0 flex-1 leading-tight text-fg">
                        {connected ? `Connected to ${mower} ${detail ?? ""}` : (detail ?? `Not connected to ${mower}`)}
                    </span>
                    {link === "waiting" && (
                        <PressButton onPress={() => control.open()} className={`${button} border-line-strong text-fg hover:bg-hover`}>
                            Connect
                        </PressButton>
                    )}
                    {state && <span className="shrink-0 text-muted">{MODE_TEXT[state.mode]}</span>}
                    {connected && (
                        // Not a PressButton: the finger that opened the window would close it when it lifts.
                        <Button onClick={() => setCondition(true)} className="shrink-0">
                            Condition
                        </Button>
                    )}
                </div>

                {link === "connecting" && <ConnectionHelp Steps={connection.Steps} />}
                {otherDriver && <p className="text-sm text-warn">{otherDriver} drives the mower. Press Stop to take over.</p>}
                {state?.fault && (
                    <div role="alert" className="flex items-center gap-3 rounded-xl border border-danger bg-danger-soft py-2 pr-2 pl-3 text-sm text-danger">
                        <span className="min-w-0 flex-1">{state.fault.message || state.fault.code}</span>
                        <PressButton onPress={() => control.clearFault()} className={`${button} shrink-0 border-danger hover:bg-hover`}>
                            Clear fault
                        </PressButton>
                    </div>
                )}
                {notice && (
                    <p role="alert" className="text-sm text-warn">
                        {notice}
                    </p>
                )}
                {message && (
                    <p role="alert" className="text-sm text-danger">
                        {message}
                    </p>
                )}

                {connected && (
                    <dl className="grid grid-cols-4 gap-2">
                        <Value label="Left m/s">{number(metrics["drive.left.speed"], 2)}</Value>
                        <Value label="Right m/s">{number(metrics["drive.right.speed"], 2)}</Value>
                        <Value label="Blade RPM">{number(metrics["blade.rpm"])}</Value>
                        <Value label="Battery V">{number(metrics["battery.v"], 2)}</Value>
                    </dl>
                )}

                <div className="grid gap-x-5 gap-y-1 @2xl:grid-cols-2">
                    <RangeSlider
                        label="Max speed"
                        text={`${maxSpeed.toFixed(2)} m/s`}
                        value={maxSpeed}
                        max={MAX_SPEED}
                        step={0.05}
                        onChange={(v) => useDriveSettingsStore.setState({ maxSpeed: v })}
                    />
                    <RangeSlider
                        label="Blade speed"
                        text={`${bladeRpm} RPM`}
                        value={bladeRpm}
                        max={MAX_BLADE_RPM}
                        step={50}
                        onChange={(v) => useDriveSettingsStore.setState({ bladeRpm: v })}
                    />
                </div>

                {/* Two elements, so that the finger that started the blade does not stop it when it lifts. */}
                {bladeOn ? (
                    <PressButton key="stop" onPress={() => control.stopBlade()} className={`${button} shrink-0 border-danger bg-danger-soft text-danger`}>
                        Stop the blade
                    </PressButton>
                ) : (
                    <HoldButton key="start" disabled={!driving} onHold={() => control.startBlade()} className={`${button} shrink-0 border-line-strong text-fg`}>
                        Hold to start the blade
                    </HoldButton>
                )}
            </div>

            <div className="flex shrink-0 gap-3">
                <Joystick x={stick.x} y={stick.y} disabled={!driving} onMove={(x, y) => control.steer(x, y)} />
                <div className="flex min-w-0 flex-1 flex-col gap-3 @lg:w-32">
                    <PressButton
                        disabled={!canStart}
                        onPress={() => void control.start()}
                        className={`${button} border-accent bg-accent text-on-accent enabled:hover:bg-accent-hover`}
                    >
                        {driving ? "Driving" : "Start"}
                    </PressButton>
                    <PressButton
                        onPress={() => control.stop()}
                        className="flex flex-1 cursor-pointer touch-none flex-col items-center justify-center gap-1 rounded-xl bg-danger text-lg font-semibold text-on-accent active:opacity-80"
                    >
                        <OctagonX size={32} strokeWidth={2} aria-hidden />
                        Stop
                    </PressButton>
                </div>
            </div>
        </>
    );
}

/**
 * The Drive mode: the mower by hand. On a phone and a tablet it covers the
 * canvas, on a laptop it is a card over the top of it. The parts are side by
 * side where there is room (a phone on its side, a laptop).
 */
export default function DriveScreen() {
    const mower = useDriveSettingsStore((s) => s.mower);
    const [connection] = useState(chooseConnection);
    return (
        <section
            aria-label="Drive"
            className="@container absolute inset-0 z-10 touch-none bg-surface [-webkit-touch-callout:none] lg:inset-x-3 lg:top-3 lg:bottom-auto lg:max-h-[calc(100%-1.5rem)] lg:overflow-y-auto lg:rounded-2xl lg:border lg:border-line lg:shadow-lg"
        >
            <div className="flex h-full flex-col gap-3 p-3 @lg:flex-row @lg:gap-5">
                <Controls key={mower} connection={connection} mower={mower} />
            </div>
        </section>
    );
}
