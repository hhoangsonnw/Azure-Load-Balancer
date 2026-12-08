import type { Policy, WorkerName } from "./lab";

export type RequestClass = "light" | "cpu" | "io";
export type Scenario = "equal" | "unequal" | "busy" | "recovery" | "mixed";
type Speed = "normal" | "slow";
type CPU = "low" | "high" | "none";

export type SandboxAction =
  | { type: "next"; class: RequestClass }
  | { type: "finish" | "fail"; worker: WorkerName }
  | { type: "speed"; worker: WorkerName; value: Speed }
  | { type: "cpu"; worker: WorkerName; value: CPU }
  | { type: "member"; worker: WorkerName; value: "in" | "out" }
  | { type: "advance" };

export type SandboxRequest = { policy: Policy; scenario: Scenario; actions: SandboxAction[] };
export type SandboxChange = SandboxAction | { type: "reset" } |
  { type: "policy"; policy: Policy } | { type: "scenario"; scenario: Scenario };

export type SandboxWorker = {
  name: WorkerName;
  weight: number;
  in_flight: number;
  units: number;
  speed: Speed;
  cpu: CPU;
  member: boolean;
};

export type SandboxEntry = {
  step: number;
  kind: "decision" | "update" | "event";
  class: RequestClass | "";
  picked: WorkerName | "";
  sampled: WorkerName[];
  summary: string;
  rows: { label: string; cells: [string, string, string] }[];
  notes: string[];
};

export type SandboxView = { clock_s: number; workers: SandboxWorker[]; history: SandboxEntry[] };

export const actionLimit = 200;

export function changeSandbox(request: SandboxRequest, change: SandboxChange): SandboxRequest {
  switch (change.type) {
    case "reset": return { ...request, actions: [] };
    case "policy": return { ...request, policy: change.policy };
    case "scenario": return { ...request, scenario: change.scenario };
    default:
      return request.actions.length >= actionLimit ? request : { ...request, actions: [...request.actions, change] };
  }
}

export async function explore(request: SandboxRequest, signal: AbortSignal): Promise<SandboxView> {
  const response = await fetch("/api/sandbox", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(request),
    signal,
  });
  if (!response.ok) {
    const result: { error?: string } | null = await response.json().catch(() => null);
    throw new Error(result?.error || "Could not load the Algorithm Explorer.");
  }
  return response.json();
}
