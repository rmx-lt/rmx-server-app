/**
 * The part of rmx-server the app needs to show the Drive mode, in memory:
 * login, one map, settings and a WebSocket that stays open. The server's own
 * tests are in internal/integration.
 */

const MAP = { id: 1, name: "Garden", revision: 1, updated_at: "2026-12-01T10:00:00Z" };

export function serveBackend() {
    let loggedIn = false;
    const settings = new Map<string, unknown>();
    const none = (status: number) => new Response(null, { status });
    const session = (answer: () => Response) => () => (loggedIn ? answer() : Response.json({ code: "unauthorized", message: "no session" }, { status: 401 }));
    return Bun.serve({
        port: 0,
        routes: {
            "/api/auth/login": () => {
                loggedIn = true;
                return Response.json({ username: "dev" });
            },
            "/api/auth/me": session(() => Response.json({ username: "dev" })),
            "/api/maps": session(() => Response.json({ maps: [{ ...MAP, mowing_area_count: 0, no_go_area_count: 0, navigation_area_count: 0 }] })),
            "/api/maps/1": session(() => Response.json({ ...MAP, doc: { geo_anchor: null, zones: [{ id: 1, name: "Zone 1", areas: [] }] } })),
            "/api/settings": session(() => Response.json({ settings: [...settings].map(([key, value]) => ({ key, value })) })),
            "/api/settings/:key": async (req) => {
                settings.set(req.params.key, ((await req.json()) as { value: unknown }).value);
                return none(204);
            },
            // The mower was never online at the server.
            "/api/devices": session(() => Response.json({ devices: [] })),
        },
        fetch: (req, server) => (new URL(req.url).pathname === "/ws" && server.upgrade(req) ? undefined : none(404)),
        websocket: { message() {} },
    });
}
