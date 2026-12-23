export type Row = [label: string, text: string];

const isObject = (v: unknown): v is Record<string, unknown> => typeof v === "object" && v !== null && !Array.isArray(v);

function text(v: unknown): string {
    if (v === null || v === undefined) return "–";
    if (typeof v === "boolean") return v ? "yes" : "no";
    if (typeof v === "number") return v.toLocaleString("en-US");
    if (Array.isArray(v)) return v.map((x) => (Array.isArray(x) ? `(${text(x)})` : text(x))).join(", ");
    return String(v);
}

/** The answer of a condition command as rows, whatever its fields are, so that a newer firmware can add some. */
export function rowsOf(result: Record<string, unknown>, group = ""): Row[] {
    return Object.entries(result).flatMap(([key, v]): Row[] => {
        const label = (group ? `${group} ` : "") + key.replaceAll("_", " ");
        if (isObject(v)) return rowsOf(v, label);
        // A list of things, for example the tasks: one row for each.
        if (Array.isArray(v) && v.length > 0 && v.every(isObject)) {
            return v.map(({ name, ...rest }, i) => [text(name ?? `${label} ${i + 1}`), rowsOf(rest).map(([l, t]) => `${l} ${t}`).join(", ")]);
        }
        return [[label, text(v)]];
    });
}
