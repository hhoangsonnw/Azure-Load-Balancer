import assert from "node:assert/strict";
import { test } from "node:test";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { createServer } from "vite";
import { canSubmit, observes, resetStages, restarting, routeSample, send, stateAfterReply } from "./lab.ts";
import { changeSandbox, explore } from "./sandbox.ts";

const worker = { name: "worker1", process: "running", capacity: "full", fault_mode: "none", fault_active: false, not_ready_set: false, routed: 4 };
const lab = {
  ownership: { held: true },
  read_at: "2026-12-08T10:00:00Z",
  busy: "",
  proxy: { metrics_ok: true, process: "running", policy: "rr", passive: false, config: "lab" },
  traffic: { rate: 0, mix: "mixed" },
  workers: [worker, { ...worker, name: "worker2" }, { ...worker, name: "worker3", routed: null }],
  reset_needed: false,
};

const readingWith = (...counts) => ({
  ...lab, read_at: "2026-12-08T10:00:01Z",
  workers: lab.workers.map((item, index) => ({ ...item, new_routed: counts[index] })),
});

test("fresh assignments draw exact dots up to 15 regardless of rolling counts", () => {
  assert.deepEqual(routeSample(lab, readingWith(11, 3, 0)), [11, 3, 0]);
  assert.deepEqual(routeSample(lab, readingWith(12, 2, 1)), [12, 2, 1]);
  assert.deepEqual(routeSample(lab, readingWith(0, 0, 0)), [0, 0, 0]);
});

test("higher volumes share 15 dots by largest remainder with one per active worker", () => {
  assert.deepEqual(routeSample(lab, readingWith(100, 50, 0)), [10, 5, 0]);
  assert.deepEqual(routeSample(lab, readingWith(11, 7, 6)), [7, 4, 4]);
  assert.deepEqual(routeSample(lab, readingWith(1000, 1, 1)), [13, 1, 1]);
  assert.deepEqual(routeSample(lab, readingWith(50, 50, 0)), [8, 7, 0]);
});

test("dots refuse counter resets, restarts, unreadable metrics and stale readings", () => {
  const next = readingWith(11, 3, 1);
  const proxy = next.proxy;
  for (const update of [{ metrics_ok: false }, { metrics_ok: null }, { process: "restarting" },
    { policy: "halb" }, { passive: true }, { config: "frozen" }]) {
    assert.deepEqual(routeSample(lab, { ...next, proxy: { ...proxy, ...update } }), []);
  }
  assert.deepEqual(routeSample(null, next), []);
  assert.deepEqual(routeSample(next, { ...next, read_at: lab.read_at }), []);
  assert.deepEqual(routeSample(next, next), []);
  assert.deepEqual(routeSample(lab, { ...next, read_at: null }), []);
  assert.deepEqual(routeSample(lab, readingWith(null, 3, 1)), []);
  assert.deepEqual(routeSample(lab, readingWith(null, null, null)), []);
  assert.deepEqual(routeSample({ ...lab, proxy: { ...proxy, metrics_ok: false } }, next), []);
});

test("explorer replays the same actions when changing method or scenario", () => {
  const start = { policy: "rr", scenario: "equal", actions: [] };
  const action = { type: "next", class: "cpu" };
  const step = changeSandbox(start, action);
  assert.deepEqual(step, { ...start, actions: [action] });
  const switched = changeSandbox(step, { type: "policy", policy: "halb" });
  assert.deepEqual(switched, { ...start, policy: "halb", actions: [action] });
  assert.deepEqual(changeSandbox(switched, { type: "scenario", scenario: "busy" }),
    { ...switched, scenario: "busy", actions: [action] });
  assert.deepEqual(start.actions, []);
});

test("explorer caps the action list at 200 and reset clears it", () => {
  const action = { type: "advance" };
  let request = { policy: "halb", scenario: "mixed", actions: Array(199).fill(action) };
  request = changeSandbox(request, action);
  assert.equal(request.actions.length, 200);
  assert.equal(changeSandbox(request, { type: "next", class: "light" }), request);
  const reset = changeSandbox(request, { type: "reset" });
  assert.deepEqual(reset, { policy: "halb", scenario: "mixed", actions: [] });
  assert.deepEqual(changeSandbox(reset, action).actions, [action]);
});

test("explorer posts the complete replay and consumes the sandbox response", async (context) => {
  const request = { policy: "rr", scenario: "busy", actions: [
    { type: "next", class: "cpu" }, { type: "finish", worker: "worker1" },
  ] };
  const view = {
    clock_s: 0,
    workers: ["worker1", "worker2", "worker3"].map((name) => ({
      name, weight: 1, in_flight: 0, units: 0, speed: "normal", cpu: "low", member: true,
    })),
    history: [{ step: 1, kind: "decision", class: "cpu", picked: "worker1", sampled: [],
      summary: "Worker 1 is next in the rotation.", rows: [], notes: [] },
    { step: 2, kind: "event", class: "", picked: "", sampled: [], summary: "Worker 1 finished.", rows: [], notes: [] }],
  };
  const { signal } = new AbortController();
  const fetch = context.mock.method(globalThis, "fetch", async () => Response.json(view));
  assert.deepEqual(await explore(request, signal), view);
  assert.deepEqual(fetch.mock.calls[0].arguments, ["/api/sandbox", {
    method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(request), signal,
  }]);
  fetch.mock.mockImplementation(async () => Response.json({ error: "Invalid action" }, { status: 400 }));
  await assert.rejects(explore(request, signal), { message: "Invalid action" });
});

test("explorer labels only empty cells for unsampled workers in sampled decisions", async (context) => {
  const vite = await createServer({ server: { middlewareMode: true, ws: false } });
  context.after(() => vite.close());
  const { Explanation } = await vite.ssrLoadModule("/src/Explorer.tsx");
  const entry = {
    step: 1, kind: "decision", class: "light", picked: "worker2", sampled: ["worker2", "worker3"],
    summary: "", notes: [],
    rows: [{ label: "Error points", cells: ["", "0", ""] }, { label: "In flight", cells: ["2", "0", "1"] }],
  };
  const cells = (item) => Array.from(renderToStaticMarkup(createElement(Explanation, { entry: item }))
    .matchAll(/<td[^>]*>([^<]*)<\/td>/g), ([, value]) => value);
  assert.deepEqual(cells(entry), ["Not sampled", "0", "", "2", "0", "1"]);
  assert.deepEqual(cells({ ...entry, sampled: [] }), ["", "0", "", "2", "0", "1"]);
  assert.deepEqual(cells({ ...entry, kind: "update" }), ["", "0", "", "2", "0", "1"]);

  await context.test("the decision caption covers scores before and after the pick", () => {
    const score = { ...entry, sampled: [], rows: [
      { label: "Score before", cells: ["0", "0", "0"] },
      { label: "Score after", cells: ["1", "-2", "1"] },
    ] };
    const html = renderToStaticMarkup(createElement(Explanation, { entry: score }));
    assert.match(html, /<caption>Decision details · Step 1<\/caption>/);
  });

  await context.test("a sole admitted worker is chosen without sampling", () => {
    const single = { ...entry, picked: "worker3", sampled: ["worker3"], rows: [],
      summary: "Worker 3 is the only admitted worker." };
    const html = renderToStaticMarkup(createElement(Explanation, { entry: single }));
    assert.doesNotMatch(html, /Sampled Worker 3/);
  });
});

test("changes require ownership, an idle helper and matching observed settings", () => {
  const traffic = { path: "/api/traffic", body: { rate: 0, mix: "mixed" } };
  assert.equal(observes(lab, traffic), true);
  assert.equal(observes({ ...lab, busy: "restart" }, traffic), false);
  assert.equal(observes({ ...lab, ownership: { held: false } }, traffic), false);
  assert.equal(observes({ ...lab, traffic: { ...lab.traffic, rate: null } }, traffic), false);
  assert.equal(observes(lab, { path: "/api/retry", body: {} }), true);

  const proxy = { path: "/api/proxy", body: { policy: "rr", passive: false } };
  assert.equal(observes(lab, proxy), true);
  assert.equal(observes({ ...lab, proxy: { ...lab.proxy, passive: null } }, proxy), false);
  assert.equal(observes({ ...lab, proxy: { ...lab.proxy, process: "restarting" } }, proxy), false);

  const reset = { path: "/api/reset", body: { confirm: true } };
  assert.equal(observes(lab, reset), true);
  assert.equal(observes({ ...lab, reset_needed: null }, reset), false);
  assert.equal(observes({ ...lab, workers: [worker] }, reset), false);
});

test("reset stages wait for a state poll started after the helper reply", () => {
  const reading = { lab, sequence: 2 };
  for (const after of [null, 2, 3]) {
    assert.deepEqual(resetStages(stateAfterReply(reading, after)).map(([, observed]) => observed), [false, false, false]);
  }
  const next = { ...reading, sequence: 3, lab: { ...lab, workers: [worker] } };
  assert.deepEqual(resetStages(stateAfterReply(next, 2)).map(([, observed]) => observed), [true, true, false]);
  assert.deepEqual(resetStages(stateAfterReply({ ...next, lab }, 2)).map(([, observed]) => observed), [true, true, true]);
});

test("a reachable helper can receive a traffic stop while other changes are blocked", () => {
  const stop = { path: "/api/traffic", body: { rate: 0, mix: "mixed" } };
  const start = { path: "/api/traffic", body: { rate: 10, mix: "mixed" } };
  for (const [current, pending] of [[lab, true], [{ ...lab, busy: "restart" }, false],
    [{ ...lab, ownership: { held: false } }, false]]) {
    assert.equal(canSubmit(current, pending, stop), true);
    assert.equal(canSubmit(current, pending, start), false);
  }
  assert.equal(canSubmit(null, false, stop), false);
  assert.equal(canSubmit(lab, false, start), true);
});

test("worker commands resolve only from the relevant worker facts", () => {
  const stateWith = (update) => ({ ...lab, workers: [{ ...worker, ...update }] });
  for (const [action, field, expected] of [
    ["stop", "process", "stopped"], ["start", "process", "running"],
    ["ready", "not_ready_set", false], ["not_ready", "not_ready_set", true],
  ]) {
    const command = { path: "/api/worker", body: { worker: "worker1", action } };
    assert.equal(observes(stateWith({ [field]: expected }), command), true);
    assert.equal(observes(stateWith({ [field]: null }), command), false);
  }

  const slow = { path: "/api/fault", body: { worker: "worker1", fault: "slow", delay_ms: 200 } };
  const withSlow = { fault_mode: "slow", fault_active: true, delay_ms: 200 };
  assert.equal(observes(stateWith(withSlow), slow), true);
  assert.equal(observes(stateWith({ ...withSlow, delay_ms: 201 }), slow), false);
  const errors = { path: "/api/fault", body: { worker: "worker1", fault: "errors" } };
  const off = { path: "/api/fault", body: { worker: "worker1", fault: "off" } };
  assert.equal(observes(stateWith({ fault_mode: "errors", fault_active: true }), errors), true);
  assert.equal(observes(stateWith({ fault_mode: "errors", fault_active: false }), off), true);
  assert.equal(observes(stateWith({ fault_mode: "errors", fault_active: null }), off), false);

  const capacity = { path: "/api/capacity", body: { worker: "worker1", capacity: "half" } };
  assert.equal(observes(stateWith({ capacity: "half", fault_active: false }), capacity), true);
  assert.equal(observes(stateWith({ capacity: "half", fault_active: true }), capacity), false);
});

test("only faults with changed configuration require a restart", () => {
  const slow = { path: "/api/fault", body: { worker: "worker1", fault: "slow", delay_ms: 200 } };
  assert.equal(restarting(lab, slow), "Worker 1");
  assert.equal(restarting({ ...lab, workers: [{ ...worker, fault_mode: "slow", delay_ms: 200 }] }, slow), "");
  assert.equal(restarting({ ...lab, workers: [{ ...worker, fault_mode: "slow", delay_ms: 300 }] }, slow), "Worker 1");
  assert.equal(restarting(lab, { path: "/api/fault", body: { worker: "worker1", fault: "off" } }), "");
  assert.equal(restarting(lab, { path: "/api/proxy", body: { policy: "lr", passive: false } }), "the proxy");
  assert.equal(restarting(lab, { path: "/api/reset", body: { confirm: true } }), "the proxy and all workers");
  assert.equal(restarting(lab, { path: "/api/capacity", body: { worker: "worker2", capacity: "half" } }), "Worker 2");
  assert.equal(restarting(lab, { path: "/api/retry", body: {} }), "");
});

test("POST sends same-origin JSON and surfaces a helper error", async (context) => {
  const command = { path: "/api/fault", body: { worker: "worker1", fault: "errors" } };
  const mock = context.mock.method(globalThis, "fetch", async () =>
    Response.json({ ok: true, note: "Fault enabled" }));
  assert.equal(await send(command), "Fault enabled");
  assert.deepEqual(mock.mock.calls[0].arguments, [command.path, {
    method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(command.body),
  }]);
  mock.mock.mockImplementation(async () => Response.json({ error: "busy" }, { status: 409 }));
  await assert.rejects(send(command), { message: "busy" });
  mock.mock.mockImplementation(async () => Response.json({}, { status: 500 }));
  await assert.rejects(send(command), { message: "The lab rejected the change." });
});
