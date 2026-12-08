import assert from "node:assert/strict";
import { test } from "node:test";
import { canSubmit, observes, resetStages, restarting, routeSample, send, stateAfterReply } from "./lab.ts";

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

test("route dots use only fresh, positive, capped changes in known window counts", () => {
  const next = {
    ...lab, read_at: "2026-12-08T10:00:01Z",
    workers: [{ ...worker, routed: 100 }, { name: "worker2", routed: 2 }, { name: "worker3", routed: 4 }],
  };
  assert.deepEqual(routeSample(lab, next), [5, 0, 0]);
  assert.deepEqual(routeSample(lab, { ...next, workers: lab.workers }), [0, 0, 0]);
  const proxy = next.proxy;
  for (const update of [{ metrics_ok: false }, { metrics_ok: null }, { process: "restarting" },
    { policy: "halb" }, { passive: true }, { config: "frozen" }]) {
    assert.deepEqual(routeSample(lab, { ...next, proxy: { ...proxy, ...update } }), []);
  }
  assert.deepEqual(routeSample(null, next), []);
  assert.deepEqual(routeSample(next, lab), []);
  assert.deepEqual(routeSample(lab, { ...next, read_at: null }), []);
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
