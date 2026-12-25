function fits(s, v) {
    if (typeof s === "string")
        return s === "null" ? v === null : typeof v === s;
    if ("or" in s)
        return s.or.some((x) => fits(x, v));
    if ("list" in s)
        return Array.isArray(v) && v.every((x) => fits(s.list, x));
    if ("map" in s)
        return typeof v === "object" && v !== null && !Array.isArray(v) && Object.values(v).every((x) => fits(s.map, x));
    return typeof v === "object" && v !== null && s.fields.every(([n, d, opt]) => (opt && !(n in v)) || fits(d, v[n]));
}
function ok(kind, event, data) {
    if (typeof kind !== "string" || typeof event !== "string" || typeof data !== "string")
        return false;
    const spec = Object.hasOwn(kinds, kind) ? kinds[kind].find((e) => (e.prefix ? event.length > e.name.length && event.startsWith(e.name) : e.name === event)) : undefined;
    if (spec === undefined)
        return false;
    if (spec.body !== "json")
        return true;
    try {
        return fits(spec.shape ?? "null", JSON.parse(data));
    }
    catch {
        return false;
    }
}
const kinds = {
    "address": [
        { name: "address", prefix: false, body: "html" },
        { name: "changes", prefix: false, body: "html" },
    ],
    "canvas": [
        { name: "footer:", prefix: true, body: "html" },
        { name: "graph", prefix: false, body: "html" },
        { name: "releases", prefix: false, body: "html" },
        { name: "traffic", prefix: false, body: "html" },
    ],
    "cluster": [
        { name: "graph", prefix: false, body: "html" },
        { name: "releases", prefix: false, body: "html" },
    ],
    "drawer": [
        { name: "actions", prefix: false, body: "html" },
        { name: "held", prefix: false, body: "html" },
        { name: "status", prefix: false, body: "html" },
        { name: "lastjob", prefix: false, body: "html" },
        { name: "urls", prefix: false, body: "html" },
        { name: "access", prefix: false, body: "html" },
        { name: "overview", prefix: false, body: "html" },
        { name: "pooler", prefix: false, body: "html" },
        { name: "members", prefix: false, body: "html" },
        { name: "failover", prefix: false, body: "html" },
        { name: "sync", prefix: false, body: "html" },
        { name: "job", prefix: false, body: "html" },
        { name: "slices", prefix: false, body: "html" },
        { name: "extensions", prefix: false, body: "html" },
        { name: "extplan", prefix: false, body: "html" },
        { name: "extupd", prefix: false, body: "html" },
        { name: "gone", prefix: false, body: "html" },
        { name: "word", prefix: false, body: "trigger" },
        { name: "extbusy", prefix: false, body: "trigger" },
        { name: "domains", prefix: false, body: "trigger" },
        { name: "end", prefix: false, body: "end" },
    ],
    "flip": [
        { name: "connectors", prefix: false, body: "trigger" },
        { name: "tsheld", prefix: false, body: "trigger" },
        { name: "tsmodal", prefix: false, body: "trigger" },
    ],
    "job": [
        { name: "update", prefix: false, body: "html" },
        { name: "end", prefix: false, body: "end" },
    ],
    "logs": [
        { name: "line", prefix: false, body: "html" },
        { name: "reset", prefix: false, body: "trigger" },
        { name: "end", prefix: false, body: "end" },
    ],
    "metrics": [
        { name: "points", prefix: false, body: "json", shape: { or: [{ or: ["null", { map: { or: ["null", { list: { fields: [["t", "string", false], ["v", "number", false]] } }] } }] }, { fields: [["tile", { or: ["null", { map: { or: ["null", { list: { fields: [["t", "string", false], ["v", "number", false]] } }] } }] }, false], ["replicas", { or: ["null", { map: { or: ["null", { map: { or: ["null", { list: { fields: [["t", "string", false], ["v", "number", false]] } }] } }] } }] }, false]] }] } },
    ],
    "move": [
        { name: "move", prefix: false, body: "html" },
        { name: "placement", prefix: false, body: "trigger" },
        { name: "promotion", prefix: false, body: "trigger" },
    ],
    "overview": [
        { name: "overview", prefix: false, body: "html" },
    ],
    "problems": [
        { name: "problems", prefix: false, body: "html" },
    ],
};
Object.assign(globalThis, { stackrWire: { ok } });
export {};
