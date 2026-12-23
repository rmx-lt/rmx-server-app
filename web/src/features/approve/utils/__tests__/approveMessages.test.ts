import { expect, test } from "bun:test";
import { ApiRequestError } from "@/data/api/planning";
import { codeProblem, nameProblem, refusedProblem } from "../approveMessages";

test("each answer of the server says what to do", () => {
    expect(codeProblem(new ApiRequestError(400, "bad_request", "x")).text).toContain("8 letters");
    expect(codeProblem(new ApiRequestError(404, "not_found", "x")).text).toContain("wrong, or it is too old");
    expect(codeProblem(new ApiRequestError(429, "too_many_requests", "x", 600)).text).toContain("in 10 min");
    expect(codeProblem(new ApiRequestError(0, "unreachable", "x")).text).toContain("does not answer");
    expect(codeProblem(new ApiRequestError(500, "internal", "why"))).toMatchObject({ detail: "why" });
});

test("a refused name is not the same problem as a server that cannot sign", () => {
    const now = { state: "waiting", until: "", name: null, cert_until: null, names: [{ name: "mower-01", cert_until: null }] } as const;
    const err = new ApiRequestError(409, "conflict", "why");
    expect(refusedProblem(err, "mower-09", { ...now, names: [...now.names] })).toMatchObject({ text: expect.stringContaining("mower-09 is not ready"), detail: "why" });
    expect(refusedProblem(err, "mower-01", { ...now, names: [...now.names] }).text).toContain("cannot give access");
});

test("names", () => {
    for (const ok of ["a", "mower-02", "a".repeat(32)]) expect(nameProblem(ok)).toBeUndefined();
    for (const bad of ["", "Mower", "-a", "a-", "a b", "status", "a".repeat(33)]) expect(nameProblem(bad)).toBeDefined();
});
