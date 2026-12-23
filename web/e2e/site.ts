/**
 * The real server for a browser test: its own database, the dev web server and
 * the simulated mower (`devsim`). It needs Go and the compose stack (wiki
 * Server-App, "Browser test").
 */

import { SQL } from "bun";
import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { until, type Size } from "./browser";

export const SIZES: Size[] = [
    { name: "phone", width: 390, height: 664, touch: true },
    { name: "laptop", width: 1280, height: 720, touch: false },
];
export const PASSWORD = "e2e-password-123";
const ROOT = join(import.meta.dir, "../..");
const EXE = process.platform === "win32" ? ".exe" : "";

export interface Site {
    /** The address of the app. */
    url: string;
    server: string;
    env: Record<string, string>;
}

export const answers = (url: string) => () => fetch(url).then((r) => r.ok, () => false);

export async function freePort(): Promise<number> {
    const s = Bun.serve({ port: 0, fetch: () => new Response() });
    const port = s.port!;
    await s.stop(true);
    return port;
}

/** The settings of the server from .env, as the Go programs read them. */
async function settings(): Promise<Record<string, string>> {
    const file = Bun.file(join(ROOT, ".env"));
    const text = await ((await file.exists()) ? file : Bun.file(join(ROOT, ".env.example"))).text();
    const own = Object.fromEntries([...text.matchAll(/^([A-Z_]+)=(.*)$/gm)].map((m) => [m[1]!, m[2]!.trim()]));
    return { ...own, ...(process.env as Record<string, string>) };
}

/** The built programs, a database, and everything that runs. */
export class Rig {
    /** The broker knows a device by its name, and other tests can run now. */
    readonly run = crypto.randomUUID().slice(0, 8);
    dir = "";
    env: Record<string, string> = {};
    sql!: SQL;
    private admin!: SQL;
    private readonly running: Bun.Subprocess[] = [];

    /** Builds the programs and makes a database with the user "dev". */
    async open(more: (dir: string) => Record<string, string> = () => ({})): Promise<void> {
        this.dir = await mkdtemp(join(tmpdir(), "rmx-e2e-"));
        this.env = await settings();
        await this.finish(["go", "build", "-o", this.dir, "./cmd/rmx-server", "./cmd/devsim"]);
        const url = new URL(this.env.DATABASE_URL!);
        this.admin = new SQL(url.href, { max: 1 });
        const db = `app_e2e_${this.run}`;
        await this.admin.unsafe(`CREATE DATABASE ${db}`);
        url.pathname = `/${db}`;
        this.sql = new SQL(url.href, { max: 1 });
        this.env = { ...this.env, DATABASE_URL: url.href, ...more(this.dir) };
        await this.finish([this.program("rmx-server"), "create-user", "dev"], PASSWORD); // runs the migrations too
    }

    async close(): Promise<void> {
        for (const p of this.running) p.kill();
        await Promise.all(this.running.map((p) => p.exited));
        await this.sql?.end();
        await this.admin?.unsafe(`DROP DATABASE IF EXISTS app_e2e_${this.run} WITH (FORCE)`);
        await this.admin?.end();
        if (this.dir) await rm(this.dir, { recursive: true, force: true });
    }

    program(name: string): string {
        return join(this.dir, name + EXE);
    }

    /** Starts a program that runs until close. */
    start(cmd: string[], env: Record<string, string>, cwd = ROOT): Bun.Subprocess {
        const p = Bun.spawn(cmd, { cwd, env, stdout: Bun.file(join(this.dir, `${this.running.length}.log`)), stderr: "inherit" });
        this.running.push(p);
        return p;
    }

    /** Runs a program to its end, and returns what it printed. */
    async finish(cmd: string[], stdin = ""): Promise<string> {
        const p = Bun.spawn(cmd, { cwd: ROOT, env: this.env, stdin: new Blob([stdin]), stdout: "pipe", stderr: "pipe" });
        const [out, err, code] = await Promise.all([new Response(p.stdout).text(), new Response(p.stderr).text(), p.exited]);
        if (code !== 0) throw new Error(`${cmd.join(" ")}: ${err}`);
        return out.trim();
    }

    /** A server with its own dev web server. The cookies of two hosts are apart. */
    async startSite(host: string, more: Record<string, string> = {}): Promise<Site> {
        const [web, api] = [await freePort(), await freePort()];
        const url = `http://${host}:${web}`;
        const server = `http://127.0.0.1:${api}`;
        const prefix = `mower/e2e-${this.run}-${api}`;
        const env = { ...this.env, BIND_ADDR: `127.0.0.1:${api}`, ALLOWED_ORIGINS: url, MQTT_TOPIC_PREFIX: prefix, MQTT_CLIENT_ID: prefix.replaceAll("/", "-"), LOG_LEVEL: "warn", ...more };
        this.start([this.program("rmx-server")], env);
        this.start([process.execPath, "dev/server.ts"], { ...env, NODE_ENV: "development", PORT: String(web), BACKEND_URL: server }, join(ROOT, "web"));
        await until("the server", answers(`${server}/health`), 30_000);
        await until("the dev web server", answers(url), 30_000);
        return { url, server, env };
    }
}
