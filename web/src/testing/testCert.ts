import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";

/** Git for Windows brings one that is not in the PATH. */
const OPENSSL = Bun.which("openssl") ?? "C:/Program Files/Git/usr/bin/openssl.exe";

/** A new key and a self-signed certificate for a mower's link, as the server sends them. Only for tests. */
export async function makeCert(days: number, name = "mower-01.direct.rmx.lt"): Promise<{ cert_until: number; pem: string }> {
    const dir = await mkdtemp(join(tmpdir(), "rmx-cert-"));
    try {
        const run = Bun.spawnSync(
            [OPENSSL, "req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:prime256v1", "-nodes", "-days", String(days), "-subj", `/CN=${name}`, "-addext", `subjectAltName=DNS:${name}`, "-keyout", "key.pem", "-out", "cert.pem"],
            // Git Bash would take the subject for a path.
            { cwd: dir, env: { ...process.env, MSYS_NO_PATHCONV: "1" } },
        );
        if (run.exitCode !== 0) throw new Error(`openssl: ${run.stderr.toString()}`);
        const [key, cert] = await Promise.all(["key.pem", "cert.pem"].map((f) => Bun.file(join(dir, f)).text()));
        const end = Bun.spawnSync([OPENSSL, "x509", "-in", "cert.pem", "-noout", "-enddate"], { cwd: dir }).stdout.toString();
        return { cert_until: Date.parse(end.replace("notAfter=", "").trim()) / 1000, pem: key! + cert! };
    } finally {
        await rm(dir, { recursive: true, force: true });
    }
}
