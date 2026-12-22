import { expect, test } from "bun:test";
import tailwind from "bun-plugin-tailwind";

test("the production build knows only the real mower", async () => {
    const result = await Bun.build({
        entrypoints: ["./src/app/main.tsx"],
        target: "browser",
        minify: true, // as scripts/build.ts
        define: { "process.env.NODE_ENV": JSON.stringify("production") },
        plugins: [tailwind],
    });
    const js = (await Promise.all(result.outputs.filter((o) => o.path.endsWith(".js")).map((o) => o.text()))).join("\n");
    expect(js).toContain(".direct.rmx.lt/link");
    expect(js).not.toContain("/link`:"); // the development branch of linkUrl
    expect(js.match(/\/link/g)).toHaveLength(1);
    expect(js).not.toContain("sim-server"); // the simulated server: address and channel
    expect(js).not.toContain("A phone on the mower's Wi-Fi");
    expect(js).not.toContain("Simulated fault"); // src/testing/simMower.ts
}, 30_000);
