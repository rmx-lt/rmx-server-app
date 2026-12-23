import { CommandError, stands, type ChannelHandlers, type LinkState, type MowerChannel, type MowerCommand, type MowerMetrics, type MowerState } from "./channel";

/** The mower stood this long, and no command ran, before the app changes from the server to the Wi-Fi. */
const REST_MS = 1500;

type Connect = (handlers: ChannelHandlers) => MowerChannel;

/** One of the two connections, and what it said last. */
interface Side {
    channel: MowerChannel;
    /** How it is connected, for people. */
    how: string;
    link: LinkState;
    detail?: string;
    notice: string | null;
    state: MowerState | null;
    metrics: MowerMetrics;
}

/**
 * The Wi-Fi of the mower when it is there, else the server. A lost connection
 * ends the driving, also when the other one is there at once. The app never
 * changes the connection while the mower moves.
 */
export class AutoChannel implements MowerChannel {
    private readonly wifi: Side;
    private readonly server: Side;
    private active: Side | null = null;
    private lookingForWifi = false;
    private running = 0;
    private busyAt = 0;
    private timer?: ReturnType<typeof setTimeout>;

    constructor(
        private readonly handlers: ChannelHandlers,
        wifi: Connect,
        server: Connect,
    ) {
        this.wifi = this.side(wifi, "over its Wi-Fi");
        this.server = this.side(server, "over the server");
    }

    get otherSide(): string {
        return this.active?.channel.otherSide ?? "";
    }

    open(): void {
        this.server.channel.open();
        this.lookForWifi(true);
    }

    close(): void {
        clearTimeout(this.timer);
        this.active = null;
        this.lookForWifi(false);
        this.server.channel.close();
        this.server.link = "connecting";
    }

    setVisible(visible: boolean): void {
        this.server.channel.setVisible(visible);
        this.wifi.channel.setVisible(visible);
    }

    async send(command: MowerCommand): Promise<Record<string, unknown>> {
        if (!this.active) throw new CommandError("disconnected", "Not connected to the mower");
        this.running++;
        try {
            return await this.active.channel.send(command);
        } finally {
            this.running--;
            this.busyAt = Date.now();
        }
    }

    drive(v: number, w: number): void {
        this.active?.channel.drive(v, w);
    }

    private side(connect: Connect, how: string): Side {
        const side: Omit<Side, "channel"> = { how, link: "connecting", notice: null, state: null, metrics: {} };
        const mine = () => this.active === side;
        return Object.assign(side, {
            channel: connect({
                onLink: (link, detail) => {
                    Object.assign(side, { link, detail });
                    if (link !== "open") Object.assign(side, { notice: null, state: null, metrics: {} });
                    this.choose();
                },
                onState: (state) => {
                    side.state = state;
                    if (mine()) this.handlers.onState(state);
                    if (!stands(state.mode)) this.busyAt = Date.now();
                    this.choose();
                },
                onMetrics: (metrics) => {
                    side.metrics = { ...side.metrics, ...metrics };
                    if (mine()) this.handlers.onMetrics(metrics);
                },
                onEvent: (event) => mine() && this.handlers.onEvent(event),
                onNotice: (notice) => {
                    side.notice = notice;
                    if (mine()) this.handlers.onNotice(notice);
                },
            }),
        }) as Side;
    }

    /** A new link closes the link of another phone, so the app looks for one only while it has a use for it. */
    private lookForWifi(look: boolean): void {
        if (look === this.lookingForWifi && !(look && this.wifi.link === "waiting")) return;
        this.lookingForWifi = look;
        if (look) return this.wifi.channel.open();
        this.wifi.channel.close();
        this.wifi.link = "connecting";
    }

    private choose(): void {
        clearTimeout(this.timer);
        const { wifi, server } = this;
        if (this.active?.link !== "open") {
            this.use(wifi.link === "open" ? wifi : server.link === "open" ? server : null);
        } else if (this.active === server && wifi.link === "open" && server.state && stands(server.state.mode)) {
            const rest = this.running > 0 ? REST_MS : this.busyAt + REST_MS - Date.now();
            if (rest <= 0) this.use(wifi);
            else this.timer = setTimeout(() => this.choose(), rest);
        }
        // "waiting": another phone took the link. Only the user takes it back.
        if (wifi.link !== "waiting" && server.state) this.lookForWifi(this.active !== server || stands(server.state.mode));
        else if (server.link !== "open" && wifi.link !== "waiting") this.lookForWifi(true);
    }

    private use(side: Side | null): void {
        const before = this.active;
        this.active = side;
        if (before && side) this.handlers.onLink("connecting");
        if (!side) {
            const waits = this.wifi.link === "waiting";
            return this.handlers.onLink(waits ? "waiting" : "connecting", (waits ? this.wifi : this.server).detail);
        }
        this.handlers.onLink("open", side.how);
        this.handlers.onNotice(side.notice);
        if (side.state) this.handlers.onState(side.state);
        this.handlers.onMetrics(side.metrics);
    }
}
