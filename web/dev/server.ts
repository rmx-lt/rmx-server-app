/**
 * Development server only (`bun dev`). In production rmx-server serves the
 * built files from `dist/`, and this file is not used.
 *
 * - Serves the app at / with hot module reloading (Bun HTML import).
 * - Proxies the backend routes to rmx-server, so the browser sees one
 *   origin exactly like in production (no CORS, same relative URLs).
 * - Plays the mower's direct link at /link (src/testing/simMower.ts), for the
 *   Drive mode. /sim shows the simulated mower and provokes what can go wrong
 *   (wiki Server-App, "Local development").
 * - With SIM_SERVER=1, /ws is a simulated server for the same simulated mower
 *   (src/data/mower/testing/simServer.ts), for the browser test without rmx-server.
 */

import { serve, type Server, type ServerWebSocket } from "bun";
import index from "../public/index.html";
import { SimMower } from "../src/testing/simMower";
import { SimServer } from "../src/data/mower/testing/simServer";

const BACKEND = process.env.BACKEND_URL ?? "http://127.0.0.1:8080";
const BACKEND_WS = BACKEND.replace(/^http/, "ws");
const PORT = Number(process.env.PORT ?? 3000);

/** Forwards one HTTP request to rmx-server and returns its response. */
async function proxy(req: Request): Promise<Response> {
  const url = new URL(req.url);
  const headers = new Headers(req.headers);
  headers.delete("host");
  try {
    return await fetch(new URL(url.pathname + url.search, BACKEND), {
      method: req.method,
      headers,
      body: req.method === "GET" || req.method === "HEAD" ? undefined : await req.arrayBuffer(),
      redirect: "manual",
    });
  } catch {
    return Response.json(
      { code: "internal", message: `rmx-server is not reachable at ${BACKEND}` },
      { status: 502 },
    );
  }
}

/**
 * Per-browser-socket state: the matching socket to rmx-server, and the
 * headers rmx-server checks on the handshake (session cookie, Origin).
 */
type WsData = {
  /** The socket belongs to the simulated mower or the simulated server, not to rmx-server. */
  sim?: SimMower | SimServer;
  upstream?: WebSocket;
  queue: (string | Uint8Array<ArrayBuffer>)[];
  headers: Record<string, string>;
};

/**
 * Bun's WebSocket client, which (unlike a browser's) takes handshake headers.
 * With the DOM lib loaded, TypeScript only knows the browser's constructor.
 */
const BunWebSocket = WebSocket as unknown as new (url: string, options: Bun.WebSocketOptions) => WebSocket;

/** The handshake headers passed on to rmx-server. */
function forwardedHeaders(req: Request): Record<string, string> {
  const headers: Record<string, string> = {};
  for (const name of ["cookie", "origin", "user-agent"]) {
    const value = req.headers.get(name);
    if (value !== null) headers[name] = value;
  }
  return headers;
}

/** Close codes that may not be sent in a close frame are replaced. */
function sendableCode(code: number): number {
  return code === 1000 || (code >= 3000 && code <= 4999) || (code >= 1001 && code <= 1014 && code !== 1005 && code !== 1006)
    ? code
    : 1011;
}

const mower = new SimMower();
const simServer = process.env.SIM_SERVER ? new SimServer(mower) : null;

/** The internet between the browser and rmx-server, for the live connection only. */
const internet = { down: false, sockets: new Set<ServerWebSocket<WsData>>() };

function setInternet(to: string): void {
  internet.down = to !== "up";
  if (simServer) return to === "up" ? simServer.goUp() : simServer.goDown(to === "silent");
  if (to === "down") for (const ws of internet.sockets) ws.terminate();
}

/** GET: what the simulated mower does. POST ?fault=, ?wifi=down|silent|up, ?internet=down|silent|up, ?battery=, ?server=start, ?link=start, ?certDays=: provokes it. */
function sim(req: Request): Response {
  if (req.method === "POST") {
    const p = new URL(req.url).searchParams;
    const fault = p.get("fault");
    if (fault) mower.detectFault(fault);
    const wifi = p.get("wifi");
    if (wifi === "up") mower.wifiUp();
    else if (wifi) mower.wifiDown(wifi === "silent");
    const net = p.get("internet");
    if (net) setInternet(net);
    if (p.has("battery")) mower.battery = Number(p.get("battery"));
    if (p.has("certDays")) mower.cert = { ...mower.cert, until: Math.floor(Date.now() / 1000) + Number(p.get("certDays")) * 86400 };
    for (const side of ["server", "link"] as const) if (p.get(side) === "start") mower.takenBy(side);
  }
  return Response.json(mower.snapshot());
}

const server = serve<WsData>({
  port: PORT,
  routes: {
    "/api/*": proxy,
    "/health": proxy,
    "/ws": (req: Request, server: Server<WsData>) => {
      if (internet.down) return new Response(null, { status: 503 });
      if (server.upgrade(req, { data: { sim: simServer ?? undefined, queue: [], headers: forwardedHeaders(req) } })) return undefined;
      return new Response("WebSocket upgrade expected", { status: 400 });
    },
    "/link": (req: Request, server: Server<WsData>) => {
      if (!mower.down && server.upgrade(req, { data: { sim: mower, queue: [], headers: {} } })) return undefined;
      return new Response(null, { status: 503 });
    },
    "/sim": sim,
    // The app itself, for every other path.
    "/*": index,
  },

  // Relays WebSocket frames both ways between the browser and rmx-server (and hands the simulated ones over).
  websocket: {
    open(ws: ServerWebSocket<WsData>) {
      if (ws.data.sim) return ws.data.sim.connected(ws);
      const upstream = new BunWebSocket(`${BACKEND_WS}/ws`, { headers: ws.data.headers });
      ws.data.upstream = upstream;
      internet.sockets.add(ws);
      upstream.onopen = () => {
        for (const msg of ws.data.queue) upstream.send(msg);
        ws.data.queue = [];
      };
      upstream.onmessage = (e) => internet.down || ws.send(e.data as string);
      upstream.onclose = (e) => ws.close(sendableCode(e.code), e.reason);
      upstream.onerror = () => ws.close(1011, "rmx-server is not reachable");
    },
    message(ws, raw) {
      if (ws.data.sim) return ws.data.sim.received(ws, String(raw));
      if (internet.down) return;
      const msg = typeof raw === "string" ? raw : new Uint8Array(raw);
      const upstream = ws.data.upstream;
      if (upstream?.readyState === WebSocket.OPEN) upstream.send(msg);
      else ws.data.queue.push(msg);
    },
    pong(ws) {
      if (ws.data.sim === mower) mower.heard(ws);
    },
    close(ws) {
      if (ws.data.sim) return ws.data.sim.disconnected(ws);
      internet.sockets.delete(ws);
      ws.data.upstream?.close();
    },
  },

  development: process.env.NODE_ENV !== "production" && {
    // Enable browser hot reloading in development
    hmr: true,

    // Echo console logs from the browser to the server
    console: true,
  },
});

console.log(`🚀 Web dev server at ${server.url} (backend: ${BACKEND})`);
