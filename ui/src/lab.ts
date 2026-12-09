type Observed<T> = { [Key in keyof T]: T[Key] | null };

export const workerNames = ["worker1", "worker2", "worker3"] as const;
export type WorkerName = typeof workerNames[number];
export type Policy = "rr" | "wrr" | "lr" | "lrt" | "lrt-decay" | "p2c" | "halb";
export type Mix = "light" | "cpu" | "io" | "mixed";
export type Capacity = "full" | "half" | "quarter";
type Process = "running" | "stopped" | "restarting" | "unknown";
type Fault = "none" | "slow" | "errors";

export type Worker = { name: WorkerName } & Observed<{
  process: Process;
  readiness: "healthy" | "recovering" | "unhealthy";
  not_ready_set: boolean;
  capacity: Capacity;
  fault_mode: Fault;
  delay_ms: number;
  fault_active: boolean;
  passive: "off" | "normal" | "set_aside" | "being_tried";
  gets: "yes" | "test_only" | "no" | "fail_open";
  gets_reason: string;
  routed: number;
  new_routed: number;
  share: number;
  avg_ms: number;
  errors: number;
}>;

export type Lab = {
  ownership: {
    held: boolean;
    problem: "" | "conflict" | "lab_not_running" | "other_checkout" | "docker_unavailable";
    detail: string;
  };
  read_at: string | null;
  busy: string;
  last_error: string;
  proxy: Observed<{
    process: Process;
    policy: Policy;
    passive: boolean;
    config: "lab" | "frozen" | "unknown";
    metrics_ok: boolean;
    window_s: number;
    unrouted_errors: number;
  }>;
  traffic: Observed<{ rate: number; mix: Mix; sent: number; ok: number; failed: number; skipped: number }>;
  workers: Worker[];
  events: { time: string; source: string; text: string }[];
  monitoring: Observed<{ grafana: boolean; prometheus: boolean }>;
  reset_needed: boolean | null;
};

type Bodies = {
  "/api/traffic": { rate: number; mix: Mix };
  "/api/proxy": { policy: Policy; passive: boolean };
  "/api/worker": { worker: WorkerName; action: "stop" | "start" | "not_ready" | "ready" };
  "/api/fault": { worker: WorkerName } & ({ fault: "slow"; delay_ms: number } | { fault: "errors" | "off" });
  "/api/capacity": { worker: WorkerName; capacity: Capacity };
  "/api/reset": { confirm: true };
  "/api/retry": Record<string, never>;
};

export type Command = { [Path in keyof Bodies]: { path: Path; body: Bodies[Path] } }[keyof Bodies];

export function canSubmit(lab: Lab | null, pending: boolean, { path, body }: Command): boolean {
  if (!lab) return false;
  if (path === "/api/traffic" && body.rate === 0) return true;
  return !pending && (path === "/api/retry" || (lab.ownership.held && !lab.busy));
}

export async function send({ path, body }: Command) {
  const response = await fetch(path, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
  const result: { ok: true; note: string } | { error: string } = await response.json();
  if ("error" in result) throw new Error(result.error);
  if (!response.ok || result.ok !== true) throw new Error("The lab rejected the change.");
  return result.note;
}

export function stateAfterReply({ lab, sequence }: { lab: Lab | null; sequence: number }, after: number | null): Lab | null {
  return after !== null && sequence > after ? lab : null;
}

export function observes(lab: Lab, { path, body }: Command): boolean {
  if (path === "/api/retry") return lab.ownership.held;
  if (!lab.ownership.held || lab.busy) return false;

  switch (path) {
    case "/api/traffic":
      return lab.traffic.rate === body.rate && lab.traffic.mix === body.mix;
    case "/api/proxy":
      return lab.proxy.process === "running" &&
        lab.proxy.policy === body.policy && lab.proxy.passive === body.passive;
    case "/api/reset":
      return lab.reset_needed === false && resetStages(lab).every(([, observed]) => observed);
    case "/api/worker": {
      const worker = lab.workers.find(({ name }) => name === body.worker);
      switch (body.action) {
        case "stop": return worker?.process === "stopped";
        case "start": return worker?.process === "running";
        case "not_ready": return worker?.not_ready_set === true;
        case "ready": return worker?.not_ready_set === false;
        default: return false;
      }
    }
    case "/api/fault": {
      const worker = lab.workers.find(({ name }) => name === body.worker);
      if (body.fault === "off") return worker?.fault_active === false;
      return worker?.fault_active === true && worker.fault_mode === body.fault &&
        (body.fault !== "slow" || worker.delay_ms === body.delay_ms);
    }
    case "/api/capacity": {
      const worker = lab.workers.find(({ name }) => name === body.worker);
      return worker?.process === "running" && worker.capacity === body.capacity && worker.fault_active === false;
    }
  }
}

export function resetStages(lab: Lab | null): [string, boolean][] {
  return [
    ["Traffic off", lab?.traffic.rate === 0],
    ["Proxy on Round Robin with passive health off", lab?.proxy.process === "running" &&
      lab.proxy.policy === "rr" && lab.proxy.passive === false && lab.proxy.config === "lab"],
    ["Workers running at full capacity without faults", !!lab &&
      workerNames.every((name) => lab.workers.some((worker) => worker.name === name &&
        worker.process === "running" && worker.capacity === "full" &&
        worker.not_ready_set === false && worker.fault_mode === "none" && worker.fault_active === false))],
  ];
}

export function restarting(lab: Lab | null, { path, body }: Command) {
  switch (path) {
    case "/api/reset": return "the proxy and all workers";
    case "/api/proxy": return "the proxy";
    case "/api/capacity": return workerLabel(body.worker);
    case "/api/fault": {
      if (body.fault === "off") return "";
      const worker = lab?.workers.find(({ name }) => name === body.worker);
      if (worker?.fault_mode === body.fault && (body.fault !== "slow" || worker.delay_ms === body.delay_ms)) {
        return "";
      }
      return workerLabel(body.worker);
    }
    default: return "";
  }
}

export function routeSample(previous: Lab | null, current: Lab) {
  if (!previous?.proxy.metrics_ok || !current.proxy.metrics_ok ||
      !previous.read_at || !current.read_at || !(Date.parse(current.read_at) > Date.parse(previous.read_at)) ||
      previous.proxy.process !== "running" || current.proxy.process !== "running" ||
      previous.proxy.policy !== current.proxy.policy || previous.proxy.passive !== current.proxy.passive ||
      previous.proxy.config !== current.proxy.config) return [];

  const counts = workerNames.map((name) => current.workers.find((worker) => worker.name === name)?.new_routed ?? NaN);
  if (counts.some((count) => !Number.isInteger(count) || count < 0)) return [];

  const budget = 15;
  const total = counts.reduce((sum, count) => sum + count, 0);
  if (total <= budget) return counts;

  // Reserve one dot per active worker, then fill the largest remaining quotas.
  const dots = counts.map((count) => Number(count > 0));
  const quotas = counts.map((count) => count * budget / total);
  for (let assigned = dots.filter(Boolean).length; assigned < budget; assigned++) {
    const next = quotas.reduce((best, quota, index) =>
      quota - dots[index] > quotas[best] - dots[best] ? index : best, 0);
    dots[next]++;
  }
  return dots;
}

export function workerLabel(name: WorkerName) {
  return "Worker " + name.slice(-1);
}
