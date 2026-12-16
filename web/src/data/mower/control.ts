import { createStore } from "zustand/vanilla";
import { CommandError, type ChannelHandlers, type LinkState, type MowerChannel, type MowerCommand, type MowerEvent, type MowerMetrics, type MowerState } from "./channel";
import { renewCertificate, warnsOfEnd, type FetchNewerCert } from "./certificate";
import { steer } from "./steering";

const CENTER = { x: 0, y: 0 };
const SETPOINT_MS = 100;
/** At least this much between two blade speeds while the slider moves. */
const BLADE_MS = 200;
/** The speed slider rests this long before the mower's own limits are raised. */
const LIMITS_MS = 400;

export interface ControlSnapshot {
    link: LinkState;
    /** Null until the mower reports it, and while not connected. */
    state: MowerState | null;
    metrics: MowerMetrics;
    /** The user started, and the mower follows the setpoints of this app. */
    driving: boolean;
    /** The joystick: x to the right, y forward, each -1 to 1. */
    stick: { x: number; y: number };
    /** What went wrong last, for people. */
    message: string | null;
    /** When the mower's certificate ends soon and could not be replaced: its end, Unix time. */
    certEnds: number | null;
}

/** What the user reads for an error code of a command. */
function explain(err: CommandError): string {
    switch (err.code) {
        case "disconnected":
            return "Not connected to the mower.";
        case "no_answer":
            return "The mower did not answer.";
        case "not_in_control":
            return "The server controls the mower. Press Stop to take over.";
        case "wrong_mode":
            return "The mower can't do this in its current mode.";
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
    readonly store = createStore<ControlSnapshot>(() => ({ link: "connecting", state: null, metrics: {}, driving: false, stick: CENTER, message: null, certEnds: null }));

    private readonly channel: MowerChannel;
    /** The user pressed start, and nothing ended it since. */
    private started = false;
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
    /** The certificate was compared on this connection. */
    private certChecked = false;
    /** Counts the connections, so that an old answer of the server does not go to a new one. */
    private connection = 0;

    constructor(
        connect: (handlers: ChannelHandlers) => MowerChannel,
        /** Asks the server for a certificate of this mower that ends later. */
        private readonly fetchNewerCert: FetchNewerCert,
    ) {
        this.channel = connect({
            onLink: (link) => this.onLink(link),
            onState: (state) => this.onState(state),
            onMetrics: (metrics) => this.onMetrics(metrics),
            onEvent: (event) => this.onEvent(event),
        });
    }

    /** Connects and stays connected. Also connects again after another device took the link. */
    open(): void {
        this.channel.open();
    }

    /** Leaves: stops the mower, if this app drives it, and disconnects. */
    close(): void {
        this.stopOwn();
        this.channel.close();
        this.store.setState({ link: "connecting", state: null, metrics: {}, message: null });
    }

    setVisible(visible: boolean): void {
        if (!visible) this.stopOwn();
        this.channel.setVisible(visible);
    }

    /** Starts live driving. Works from `idle` only. */
    async start(): Promise<void> {
        this.started = true;
        const done = this.run({ cmd: "manual_start" });
        this.allowMaxSpeed();
        if (!(await done)) this.end();
    }

    /** Motors and blade off, in every mode and whoever is in control. */
    stop(): void {
        // First on the wire: nothing here waits.
        void this.run({ cmd: "stop" });
        this.end();
    }

    /** Stops the mower if this app drives it, for example when something covers the screen. */
    stopOwn(): void {
        if (this.started || this.follows()) this.stop();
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

    // ---- What the mower reports --------------------------------------------

    private onLink(link: LinkState): void {
        if (link !== "open") {
            this.end();
            this.connection++;
            this.certChecked = false;
            this.store.setState({ link, state: null, metrics: {}, certEnds: null });
        } else this.store.setState({ link, message: null });
    }

    private onState(state: MowerState): void {
        const followed = this.store.getState().driving;
        this.store.setState({ state });
        // It left `manual`, or somebody else took over: the user starts again.
        if (followed && !this.follows()) this.end();
        this.update();
        if (!this.certChecked && this.takesCert()) {
            this.certChecked = true;
            void this.renewCert(state.cert_until ?? 0, this.connection);
        }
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
        } else if (event.event === "battery_low") {
            this.store.setState({ message: "The battery is low." });
        }
    }

    // ---- The certificate of the link -----------------------------------------

    /** §8: the mower takes a certificate only while it stands. */
    private takesCert(): boolean {
        const mode = this.store.getState().state?.mode;
        return mode === "idle" || mode === "fault";
    }

    /** Silent when it works. The user hears of it only when the end is near. */
    private async renewCert(until: number, connection: number): Promise<void> {
        const here = () => connection === this.connection;
        const result = await renewCertificate(until, this.fetchNewerCert, (part) => this.channel.send(part), () => here() && this.takesCert());
        if (!here()) return;
        // The user drives: again when the mower stands.
        if (result === "interrupted") this.certChecked = false;
        else this.store.setState({ certEnds: result !== "renewed" && warnsOfEnd(until) ? until : null });
    }

    // ---- Setpoints -----------------------------------------------------------

    /** The mower follows setpoints of the direct link. */
    private follows(): boolean {
        const { state } = this.store.getState();
        return state?.mode === "manual" && state.control === "link";
    }

    /** Starts or ends the setpoints, after `started` or the mower's state changed. */
    private update(): void {
        const driving = this.started && this.follows();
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

    /** Sends a command and shows why it failed. True when the mower did it. */
    private async run(command: MowerCommand): Promise<boolean> {
        const { link } = this.store.getState();
        this.store.setState({ message: null });
        try {
            await this.channel.send(command);
            return true;
        } catch (err) {
            if (!(err instanceof CommandError)) throw err;
            // A link that breaks meanwhile shows as the connection, not as an error.
            if (err.code !== "disconnected" || link !== "open") this.store.setState({ message: explain(err) });
            return false;
        }
    }

    /** The newest speed, one command at a time, until the mower has the last one. */
    private async sendBlade(): Promise<void> {
        if (this.bladeBusy) return;
        this.bladeBusy = true;
        while (this.bladeWanted && this.bladeSent !== this.bladeRpm) {
            this.bladeSent = this.bladeRpm;
            if (!(await this.run({ cmd: "blade", on: true, rpm: this.bladeRpm }))) this.bladeWanted = false;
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
