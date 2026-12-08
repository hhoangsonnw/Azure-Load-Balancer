import { useState } from "react";
import { workerLabel } from "./lab";
import type { Capacity, Command, Lab, Mix, Policy, Worker, WorkerName } from "./lab";
import { faultLabels, faultText, getsLabels, numberText, passiveLabels, processLabels, readinessLabels, value } from "./Topology";
import type { Selection } from "./Topology";

const halbFrozen = "With the frozen files, HALB uses the values frozen after calibration. Concurrent capacity comes from a second measurement attempt, made after the first gave no value. No result shows HALB is better.";

export const methods: Record<Policy, { name: string; picks: string; limit: string }> = {
  rr: { name: "Round Robin", picks: "Takes each ready worker in turn.", limit: "Ignores how busy or slow a worker is." },
  wrr: { name: "Weighted RR", picks: "Shares requests according to each worker’s routing weight.", limit: "All weights are 1 here, so it behaves like Round Robin." },
  lr: { name: "Least Requests", picks: "Chooses the worker with the fewest open requests.", limit: "Counts open requests, not how expensive they are." },
  lrt: { name: "Least Response Time", picks: "Chooses the worker with the fastest recent replies for that request type.", limit: "Does not try a slow worker again by itself." },
  "lrt-decay": { name: "LRT with decay", picks: "Uses recent reply times and lets idle workers get another chance.", limit: "Tries an unused worker again after 10 s; can still pick a failing one while passive health is off." },
  p2c: { name: "P2C", picks: "Picks two workers at random and takes the one with fewer open requests.", limit: "Compares only two random workers each time." },
  halb: { name: "HALB", picks: "Uses CPU, delay, open requests and errors to choose a worker.", limit: "Hybrid Adaptive Load Balancer. " + halbFrozen },
};

const mixes = { light: "Light", cpu: "CPU", io: "I/O", mixed: "Mixed (70% light, 20% CPU, 10% I/O)" };
const capacities = { full: "Full", half: "Half CPU", quarter: "Quarter CPU" };

export function Explain({ title, what, change, watch }: {
  title: string;
  what: string;
  change: string;
  watch: string;
}) {
  return <details className="explain">
    <summary>{title}</summary>
    <dl>
      <dt>What it is</dt><dd>{what}</dd>
      <dt>What changing it does</dt><dd>{change}</dd>
      <dt>What to watch</dt><dd>{watch}</dd>
    </dl>
  </details>;
}

function Stats({ items }: { items: [string, string][] }) {
  return <dl className="stats">
    {items.map(([label, text]) => <div key={label}><dt>{label}</dt><dd>{text}</dd></div>)}
  </dl>;
}

type Submit = (command: Command) => void;

function Traffic({ traffic, disabled, submit, stopTraffic }: {
  traffic: Lab["traffic"] | undefined;
  disabled: boolean;
  submit: Submit;
  stopTraffic: (() => void) | undefined;
}) {
  const [mix, setMix] = useState<Mix>(traffic?.mix ?? "mixed");
  return <>
    <p className="inspector-status">{traffic?.rate === 0 ? "Traffic is off" : numberText(traffic?.rate, " requests/s")}
      <span>{value(traffic?.mix, mixes)}</span></p>
    <form onSubmit={(event) => {
      event.preventDefault();
      const rate = Number(new FormData(event.currentTarget).get("rate"));
      submit({ path: "/api/traffic", body: { rate, mix } });
    }}>
      <fieldset className="fields">
        <label>Requests per second<input type="number" name="rate" min="0" max="200" step="1"
          defaultValue={traffic?.rate ?? ""} disabled={disabled} required /></label>
        <label>Workload mix<select value={mix} disabled={disabled} onChange={(event) => setMix(event.target.value as Mix)}>
          {Object.entries(mixes).map(([key, label]) => <option value={key} key={key}>{label}</option>)}
        </select></label>
        <div className="actions">
          <button className="primary" disabled={disabled}>Apply traffic</button>
          <button type="button" disabled={!stopTraffic} onClick={stopTraffic}>Stop traffic</button>
        </div>
      </fieldset>
    </form>
    <Stats items={[
      ["Sent", numberText(traffic?.sent)], ["Succeeded", numberText(traffic?.ok)],
      ["Failed", numberText(traffic?.failed)], ["Skipped", numberText(traffic?.skipped)],
    ]} />
    <Explain title="About rate and workload mix"
      what="The helper sends requests to the proxy. Light sends a small reply, CPU does fixed compute work, and I/O waits before replying."
      change="Rate sets how many requests the helper tries to send each second. Mix picks the work the requests ask for."
      watch="Look for changes in routing share, failed replies, and skipped requests. The helper skips sends when too many requests are still open." />
  </>;
}

function Proxy({ proxy }: { proxy: Lab["proxy"] | undefined }) {
  const method = proxy?.policy == null ? undefined : methods[proxy.policy];
  return <>
    <Stats items={[
      ["Process", value(proxy?.process, processLabels)], ["Method", method?.name ?? "No data"],
      ["Passive health", proxy?.passive == null ? "No data" : (proxy.passive ? "On" : "Off")],
      ["Unrouted errors", numberText(proxy?.unrouted_errors)],
    ]} />
    <Explain title="About the proxy and routing"
      what="The proxy selects a worker and forwards each request."
      change="Choosing a method restarts the proxy and changes how it picks a worker. Some requests can fail while the proxy or a worker restarts."
      watch="Watch worker shares and errors after the proxy comes back." />
    <details className="explain">
      <summary>Compare routing methods</summary>
      {Object.values(methods).map(({ name, picks, limit }) => <Explain key={name} title={name}
        what={picks} change="Choosing this method restarts the proxy." watch={limit} />)}
    </details>
    {proxy?.policy === "halb" && <p className="muted">
      {proxy.config === "lab" ? "HALB values are provisional in the lab configuration." :
        proxy.config === "frozen" ? halbFrozen : "HALB configuration: no data."}
    </p>}
    <Explain title="About passive health"
      what="The proxy can set a worker aside after failures it sees in real requests. It can also refuse to set one aside."
      change="Turning this on or off restarts the proxy. With it on, the proxy tries a set-aside worker with one test request at a time."
      watch="Watch for set-aside, test and blocked ejection events. If no candidate is normal, the proxy can fail open and route to set-aside workers." />
  </>;
}

function WorkerControls({ name, worker, disabled, submit }: {
  name: WorkerName;
  worker: Worker | undefined;
  disabled: boolean;
  submit: Submit;
}) {
  const running = worker?.process === "running";
  const stopped = worker?.process === "stopped";
  const [fault, setFault] = useState<"slow" | "errors">(worker?.fault_mode === "errors" ? "errors" : "slow");
  return <>
    <fieldset className="fields" disabled={disabled}>
      <div className="actions">
        <button type="button" disabled={!running && !stopped} onClick={() =>
          submit({ path: "/api/worker", body: { worker: name, action: stopped ? "start" : "stop" } })}>
          {stopped ? "Start worker" : "Stop worker"}</button>
        <button type="button" disabled={!running || worker.not_ready_set == null} onClick={() =>
          submit({ path: "/api/worker", body: { worker: name, action: worker?.not_ready_set ? "ready" : "not_ready" } })}>
          {worker?.not_ready_set ? "Clear not ready" : "Set not ready"}</button>
      </div>
      {!running && <p className="muted">The worker must be running to change readiness, fault or capacity.</p>}
      {running && worker.not_ready_set == null && <p className="muted">Waiting for the worker’s readiness setting.</p>}
    </fieldset>
    <Explain title="About process and active readiness"
      what="Process describes the Docker container. Active readiness describes the proxy’s check of the worker’s readiness endpoint."
      change="Stopping the worker stops replies. Set not ready makes its readiness check fail while the process stays running."
      watch="A stopped worker can still be picked until two checks fail. After a restart, a worker can briefly show Recovering while it still gets requests." />
    <form onSubmit={(event) => {
      event.preventDefault();
      const capacity = new FormData(event.currentTarget).get("capacity") as Capacity;
      submit({ path: "/api/capacity", body: { worker: name, capacity } });
    }}>
      <fieldset className="fields" disabled={disabled || !running}>
        <legend>CPU capacity</legend>
        <label>Available CPU<select name="capacity" defaultValue={worker?.capacity ?? ""} required>
          <option value="" disabled>Choose capacity</option>
          {Object.entries(capacities).map(([key, label]) => <option value={key} key={key}>{label}</option>)}
        </select></label>
        <div className="actions"><button>Apply capacity</button></div>
      </fieldset>
    </form>
    <Explain title="About CPU capacity"
      what="Capacity is the CPU limit for one worker. Full uses the lab default with no per-worker CPU limit."
      change="Half or quarter CPU sets a lower limit. Applying it restarts the worker and clears active faults and not-ready settings."
      watch="Try CPU requests and compare the worker’s reply time and share with the others." />
    <form onSubmit={(event) => {
      event.preventDefault();
      const body = fault === "slow"
        ? { worker: name, fault, delay_ms: Number(new FormData(event.currentTarget).get("delay")) }
        : { worker: name, fault };
      submit({ path: "/api/fault", body });
    }}>
      <fieldset className="fields" disabled={disabled || !running}>
        <legend>Workload fault</legend>
        <label>Fault mode<select value={fault} onChange={(event) => setFault(event.target.value as "slow" | "errors")}>
          <option value="slow">Slow replies</option><option value="errors">Error replies</option>
        </select></label>
        {fault === "slow" && <label>Extra delay (ms)<input name="delay" type="number" defaultValue={worker?.delay_ms ?? 200}
          min="1" max="5000" step="1" required /></label>}
        <div className="actions">
          <button>Apply fault</button>
          <button type="button" disabled={worker?.fault_active === false} onClick={() =>
            submit({ path: "/api/fault", body: { worker: name, fault: "off" } })}>Turn fault off</button>
        </div>
      </fieldset>
    </form>
    <Explain title="About slow and error replies"
      what="A workload fault changes how a running worker replies. Slow adds a delay. Error mode makes requests fail."
      change="A different mode or delay restarts the worker. An already configured fault can be turned on or off while the worker runs."
      watch="Compare average time for slow replies and error counts for error replies. Active readiness is a separate check." />
  </>;
}

function WorkerDetails({ worker, name, disabled, submit }: {
  worker: Worker | undefined;
  name: WorkerName;
  disabled: boolean;
  submit: Submit;
}) {
  const mode = worker?.fault_mode;
  const slowDelay = mode === "slow" ? numberText(worker?.delay_ms, " ms") : mode == null ? "No data" : "Not used";
  return <>
    <Stats items={[
      ["Process", value(worker?.process, processLabels)],
      ["Active readiness", value(worker?.readiness, readinessLabels) + (worker?.not_ready_set ? " · Not ready set" : "")],
      ["Workload fault", faultText(worker)],
      ["Passive health", value(worker?.passive, passiveLabels)],
      ["Gets requests", value(worker?.gets, getsLabels)],
      ["Capacity", value(worker?.capacity, capacities)],
    ]} />
    {worker?.gets_reason && <p className="muted">{worker.gets_reason}</p>}
    <Stats items={[
      ["Routed", numberText(worker?.routed)], ["Observed share", worker?.share == null ? "No data" : numberText(worker.share * 100, "%")],
      ["Average reply time", numberText(worker?.avg_ms, " ms")], ["Errors", numberText(worker?.errors)],
      ["Configured fault", value(worker?.fault_mode, faultLabels)],
      ["Configured slow delay", slowDelay],
    ]} />
    <Explain title="About routing and reply numbers"
      what="Gets requests describes eligibility. Share is the worker’s portion of the requests actually routed in the displayed window."
      change="Routing, readiness and faults can change where requests go. Passive health may allow one test request or fail open."
      watch="Compare eligibility with observed share. Average reply time includes failed replies and uses the worker’s replies in the window." />
    <WorkerControls key={[name, worker?.capacity, worker?.fault_mode, worker?.delay_ms].join("/")}
      {...{ worker, name, disabled, submit }} />
  </>;
}

export function Inspector({ selection, lab, disabled, submit, stopTraffic }: {
  selection: Selection;
  lab: Lab | null;
  disabled: boolean;
  submit: Submit;
  stopTraffic: (() => void) | undefined;
}) {
  return <aside className="inspector" aria-labelledby="inspector-heading">
    <div className="section-heading">
      <h2 id="inspector-heading">{selection === "traffic" ? "Traffic source" : selection === "proxy" ? "Proxy" : workerLabel(selection)}</h2>
    </div>
    {selection === "traffic" ? <Traffic key={[lab?.traffic.rate, lab?.traffic.mix].join("/")} traffic={lab?.traffic} {...{ disabled, submit, stopTraffic }} /> :
      selection === "proxy" ? <Proxy proxy={lab?.proxy} /> :
        <WorkerDetails key={selection} name={selection} worker={lab?.workers.find(({ name }) => name === selection)} {...{ disabled, submit }} />}
  </aside>;
}
