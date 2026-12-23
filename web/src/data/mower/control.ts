import { createStore } from "zustand/vanilla";
import { CommandError, stands, withoutMotion, type ChannelHandlers, type ConditionCommand, type LinkState, type MowerChannel, type MowerCommand, type MowerEvent, type MowerMetrics, type MowerState } from "./channel";
import { steer } from "./steering";

const CENTER = { x: 0, y: 0 };
const SETPOINT_MS = 100;
/** At least this much between two blade speeds while the slider moves. */
const BLADE_MS = 200;
/** The speed slider rests this long before the mower's own limits are raised. */
const LIMITS_MS = 400;

export interface ControlSnapshot {
    link: LinkState;
    /** Why it is not connected, or how it is, for people. */
    detail: string | null;
    /** What the user must know about the connection itself. */
    notice: string | null;
    /** Null until the mower reports it, and while not connected. */
    state: MowerState | null;
    metrics: MowerMetrics;
    /** The user started, and the mower follows the setpoints of this app. */
    driving: boolean;
    /** Start works now. */
    canStart: boolean;
    /** Who else has the mower, for people. Stop takes it over. */
    otherDriver: string | null;
    /** The joystick: x to the right, y forward, each -1 to 1. */
    stick: { x: number; y: number };
    /** What went wrong last, for people. */
    message: string | null;
}

/** What is known without a connection. */
const NOT_CONNECTED = { detail: null, notice: null, state: null, metrics: {}, canStart: false, otherDriver: null };

/** What the user reads for an error code of a command. */
function explain(err: CommandError, otherSide: string): string {
    switch (err.code) {
        case "disconnected":
            return "Not connected to the mower.";
        case "no_answer":
            return "The mower did not answer.";
        case "not_in_control":
            return `${otherSide} controls the mower. Press Stop to take over.`;
        case "wrong_mode":
            return "The mower can't do this in its current mode.";
        case "unknown_cmd":
            return "The firmware of the mower is too old for this.";
        case "server":
            return `The server did not send it: ${err.message}.`;
        default:
            return `The mower refused: ${err.message || err.code}`;
    }
}

/**
 * The driving controls, the same for every channel. The rules that keep the
 * mower still are here: setpoints go out only after the user started, and a
 * lost link, a hidden page, a stop or another mode end that. Nothing starts
 * again by itself.
 */
export class MowerControl {
    readonly store = createStore<ControlSnapshot>(() => ({ ...NOT_CONNECTED, link: "connecting", driving: false, stick: CENTER, message: null }));

    private readonly channel: MowerChannel;
    /** The user pressed start, and nothing ended it since. */
    private started = false;
    /** Starts that the mower did not answer yet. Until then a reported `manual` can be the drive before. */
    private starting = 0;
    /**
     * This app took the mower into `manual`, and it did not leave it since. It
     * outlives a lost connection: through the server the mower stays in
     * `manual`, and other screens share the connection (§5.1).
     */
    private mine = false;
    private maxSpeed = 0;
    private setpointTimer?: ReturnType<typeof setInterval>;
    private limitsTimer?: ReturnType<typeof setTimeout>;
    /** The user switched the blade on, and nothing switched it off since. */
    private bladeWanted = false;
    /** The mower reported the blade as on since then. */
    private bladeSeen = false;
    private bladeRpm = 0;
    private bladeSent: number | null = null;
    private bladeBusy = false;

    constructor(connect: (handlers: ChannelHandlers) => MowerChannel) {
        this.channel = connect({
            onLink: (link, detail) => this.onLink(link, detail),
            onState: (state) => this.onState(state),
            onMetrics: (metrics) => this.onMetrics(metrics),
            onEvent: (event) => this.onEvent(event),
            onNotice: (notice) => this.store.setState({ notice }),
        });
    }

    /** Connects and stays connected. Also connects again when the connection waits for the user. */
    open(): void {
        this.channel.open();
    }

    /** Leaves: stops the mower, if this app drives it, and disconnects. */
    close(): void {
        this.stopOwn();
        this.channel.close();
        this.store.setState({ ...NOT_CONNECTED, link: "connecting", message: null });
    }

    setVisible(visible: boolean): void {
        if (!visible) this.stopOwn();
        this.channel.setVisible(visible);
    }

    /** Starts live driving: from `idle`, or from the `manual` that a lost connection left behind. */
    async start(): Promise<void> {
        // §8: `manual_start` works from `idle` only.
        if (this.mine && this.follows()) void this.run({ cmd: "stop" });
        this.started = true;
        this.mine = true;
        this.starting++;
        this.update();
        const done = this.run({ cmd: "manual_start" });
        this.allowMaxSpeed();
        const failed = await done;
        this.starting--;
        if (failed) this.end();
        // Somebody else was faster: that drive is not ours, and nothing here may stop it.
        if (failed === "wrong_mode" || failed === "not_in_control") this.mine = false;
        this.update();
    }

    /** Motors and blade off, in every mode and whoever is in control. */
    stop(): void {
        // First on the wire: nothing here waits.
        void this.run({ cmd: "stop" });
        this.end();
    }

    /** Stops the mower if this app drives it, for example when something covers the screen. */
    stopOwn(): void {
        if (this.started || (this.mine && this.follows())) this.stop();
    }

    /** Moves the joystick. Without effect while the user did not start. */
    steer(x: number, y: number): void {
        if (!this.store.getState().driving) return;
        this.store.setState({ stick: { x, y } });
        // Letting go does not wait for the next turn of the timer.
        if (x === 0 && y === 0) this.sendSetpoint();
    }

    /** The speed in m/s that no wheel goes above. */
    setMaxSpeed(maxSpeed: number): void {
        this.maxSpeed = maxSpeed;
        clearTimeout(this.limitsTimer);
        this.limitsTimer = setTimeout(() => this.started && this.allowMaxSpeed(), LIMITS_MS);
    }

    startBlade(): void {
        if (!this.store.getState().driving) return;
        this.bladeWanted = true;
        this.bladeSeen = false;
        this.bladeSent = null;
        void this.sendBlade();
    }

    stopBlade(): void {
        this.bladeWanted = false;
        void this.run({ cmd: "blade", on: false });
    }

    /** The speed for the blade; a running one changes to it. */
    setBladeRpm(rpm: number): void {
        this.bladeRpm = rpm;
        void this.sendBlade();
    }

    clearFault(): void {
        void this.run({ cmd: "clear_fault" });
    }

    /** Asks for the condition of the mower, or restarts it. Fails with a text for people. */
    async ask(cmd: ConditionCommand | "restart"): Promise<Record<string, unknown>> {
        try {
            return await this.channel.send({ cmd });
        } catch (err) {
            throw err instanceof CommandError ? new Error(explain(err, this.channel.otherSide), { cause: err }) : err;
        }
    }

    // ---- What the mower reports --------------------------------------------

    private onLink(link: LinkState, detail: string | null = null): void {
        if (link !== "open") {
            this.end();
            this.store.setState({ ...NOT_CONNECTED, link, detail });
        } else this.store.setState({ link, detail, message: null });
    }

    private onState(state: MowerState): void {
        const followed = this.store.getState().driving;
        this.store.setState((s) => ({ state, metrics: stands(state.mode) && s.state && !stands(s.state.mode) ? withoutMotion(s.metrics) : s.metrics }));
        // It left `manual`, or somebody else took over: the user starts again.
        if (followed && !this.follows()) this.end();
        if (!this.started && !this.follows()) this.mine = false;
        this.update();
    }

    private onMetrics(metrics: MowerMetrics): void {
        this.store.setState((s) => ({ metrics: { ...s.metrics, ...metrics } }));
        if (metrics["blade.on"] === true) this.bladeSeen = true;
        // It went off by itself; the slider must not switch it on again.
        else if (metrics["blade.on"] === false && this.bladeSeen) this.bladeWanted = false;
    }

    private onEvent(event: MowerEvent): void {
        if (event.event === "drive_timeout" && this.bladeWanted) {
            this.bladeWanted = false;
            this.store.setState({ message: "The connection was too slow, so the mower switched the blade off." });
        }
    }

    // ---- Setpoints -----------------------------------------------------------

    /** The mower follows setpoints of this connection. */
    private follows(): boolean {
        const { state } = this.store.getState();
        return state?.mode === "manual" && state.control === "this";
    }

    private otherDriver(): string | null {
        if (this.store.getState().state?.control === "other") return this.channel.otherSide;
        return this.follows() && !this.mine ? "Another screen" : null;
    }

    /** Starts or ends the setpoints, after `started` or the mower's state changed. */
    private update(): void {
        const driving = this.started && !this.starting && this.follows();
        const canStart = !driving && !this.starting && (this.store.getState().state?.mode === "idle" || (this.mine && this.follows()));
        this.store.setState({ canStart, otherDriver: this.otherDriver() });
        if (driving === this.store.getState().driving) return;
        this.store.setState({ driving });
        clearInterval(this.setpointTimer);
        if (!driving) return;
        this.sendSetpoint();
        this.setpointTimer = setInterval(() => this.sendSetpoint(), SETPOINT_MS);
    }

    private sendSetpoint(): void {
        const { driving, stick } = this.store.getState();
        if (!driving) return;
        const { v, w } = steer(stick.x, stick.y, this.maxSpeed);
        this.channel.drive(v, w);
    }

    /** Driving is over until the user starts again. */
    private end(): void {
        this.started = false;
        this.bladeWanted = false;
        this.store.setState({ stick: CENTER });
        this.update();
    }

    // ---- Commands --------------------------------------------------------------

    /** Sends a command and shows why it failed. Null when the mower did it, else the error code. */
    private async run(command: MowerCommand): Promise<string | null> {
        const { link } = this.store.getState();
        this.store.setState({ message: null });
        try {
            await this.channel.send(command);
            return null;
        } catch (err) {
            if (!(err instanceof CommandError)) throw err;
            // A link that breaks meanwhile shows as the connection, not as an error.
            if (err.code !== "disconnected" || link !== "open") this.store.setState({ message: explain(err, this.channel.otherSide) });
            return err.code;
        }
    }

    /** The newest speed, one command at a time, until the mower has the last one. */
    private async sendBlade(): Promise<void> {
        if (this.bladeBusy) return;
        this.bladeBusy = true;
        while (this.bladeWanted && this.bladeSent !== this.bladeRpm) {
            this.bladeSent = this.bladeRpm;
            if (await this.run({ cmd: "blade", on: true, rpm: this.bladeRpm })) this.bladeWanted = false;
            await new Promise((resolve) => setTimeout(resolve, BLADE_MS));
        }
        this.bladeBusy = false;
    }

    /**
     * The app itself keeps the wheels below the slider. The mower has limits of
     * its own; the ones that are lower are raised to the slider. 0 is "no limit"
     * there, so a slider at 0 never sends one.
     */
    private allowMaxSpeed(): void {
        const limits = this.store.getState().state?.speed_limit;
        if (!limits) return;
        const raise: { max?: number; manual?: number } = {};
        for (const name of ["max", "manual"] as const) {
            if (limits[name] !== 0 && limits[name] < this.maxSpeed) raise[name] = this.maxSpeed;
        }
        if (Object.keys(raise).length > 0) void this.run({ cmd: "speed_limit", limits: raise });
    }
}
