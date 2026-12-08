import { useEffect, useState } from "react";
import { methods } from "./Inspector";
import { workerLabel, workerNames } from "./lab";
import type { Policy, WorkerName } from "./lab";
import { actionLimit, changeSandbox, explore } from "./sandbox";
import type { RequestClass, SandboxAction, SandboxChange, SandboxEntry, SandboxRequest, SandboxView, SandboxWorker, Scenario } from "./sandbox";
import { NodeIcon } from "./Topology";

const methodLabels: Record<Policy, string> = {
  rr: "RR", wrr: "SWRR", lr: "LR", lrt: "LRT", "lrt-decay": "LRT-Decay", p2c: "P2C", halb: "HALB",
};
const scenarios: Record<Scenario, { label: string; what: string }> = {
  equal: { label: "Equal workers", what: "All three workers start with equal weights, low CPU, normal speed and no request history." },
  unequal: { label: "Unequal capacity", what: "Worker 1 has weight 3. Workers 2 and 3 have weight 1 and high CPU." },
  busy: { label: "Busy worker", what: "Worker 1 starts with four CPU requests in flight and high CPU." },
  recovery: { label: "Slow worker recovers", what: "All workers now run at normal speed." },
  mixed: { label: "Mixed pressure", what: "Worker 1 has high CPU, Worker 2 runs slowly, and Worker 3 has four CPU requests in flight." },
};
const classes: Record<RequestClass, string> = { light: "Light", cpu: "CPU", io: "I/O" };
const displayNumber = new Intl.NumberFormat("en", { maximumFractionDigits: 3, useGrouping: false });
const observesLatency = (policy: Policy) => policy === "lrt" || policy === "lrt-decay" || policy === "halb";

function WorkerCard({ name, worker, policy, picked, disabled, act }: {
  name: WorkerName;
  worker: SandboxWorker | undefined;
  policy: Policy;
  picked: boolean;
  disabled: boolean;
  act: (action: SandboxAction) => void;
}) {
  const label = workerLabel(name);
  const hasSpeed = observesLatency(policy);
  return <section className="explorer-worker" data-picked={picked} aria-label={label}>
    <div className="explorer-worker-state">
      <div className="worker-heading"><NodeIcon kind="worker" /><span className="node-title">{label}</span></div>
      <p className="explorer-count">{worker?.in_flight ?? "–"} <span className="muted">in flight</span></p>
      {policy === "halb" && <p className="muted">{worker ? displayNumber.format(worker.units) : "–"} active units</p>}
      {policy === "wrr" && <p className="muted">Weight {worker?.weight ?? "–"}</p>}
      <div className="worker-marks">{worker?.member === false && <span>Out</span>}</div>
      {picked && <span className="explorer-picked">Picked</span>}
    </div>
    <fieldset className="fields explorer-worker-controls" aria-label={label + " actions"}
      disabled={!worker} aria-disabled={disabled}>
      <div className="actions">
        <button type="button" onClick={() => act({ type: "finish", worker: name })}>Finish</button>
        {policy === "halb" && <button type="button" onClick={() => act({ type: "fail", worker: name })}>Fail</button>}
        <button type="button" onClick={() => act({ type: "member", worker: name, value: worker?.member ? "out" : "in" })}>
          {worker?.member === false ? "Bring back" : "Take out"}
        </button>
      </div>
      {hasSpeed && <label>Speed<select value={worker?.speed ?? ""}
        onChange={(event) => act({ type: "speed", worker: name, value: event.target.value as SandboxWorker["speed"] })}>
        <option value="" disabled>–</option>
        <option value="normal">Normal</option><option value="slow">Slow</option>
      </select></label>}
      {policy === "halb" && <label>CPU<select value={worker?.cpu ?? ""}
        onChange={(event) => act({ type: "cpu", worker: name, value: event.target.value as SandboxWorker["cpu"] })}>
        <option value="" disabled>–</option>
        <option value="low">Low</option><option value="high">High</option><option value="none">No reading</option>
      </select></label>}
    </fieldset>
  </section>;
}

export function Explanation({ entry }: { entry: SandboxEntry }) {
  const sampledDecision = entry.kind === "decision" && entry.sampled.length > 1;
  return <section className="inspector explorer-explanation" aria-labelledby="explanation-heading">
    <h2 id="explanation-heading">Step {entry.step} details</h2>
    {sampledDecision && <p className="muted">Sampled {entry.sampled.map(workerLabel).join(", ")}</p>}
    {entry.rows.length > 0 && <div className="explorer-table">
      <table>
        <caption>{entry.kind === "decision" ? "Decision details" : "Worker details"} · Step {entry.step}</caption>
        <thead><tr><th scope="col">Detail</th>{workerNames.map((name) =>
          <th scope="col" key={name} data-picked={entry.picked === name}>{workerLabel(name)}</th>)}</tr></thead>
        <tbody>{entry.rows.map(({ label, cells }, row) => <tr key={row}>
          <th scope="row">{label}</th>
          {cells.map((cell, col) => <td key={col} data-picked={entry.picked === workerNames[col]}>
            {cell === "" && sampledDecision && !entry.sampled.includes(workerNames[col]) ? "Not sampled" : cell}
          </td>)}
        </tr>)}</tbody>
      </table>
    </div>}
    {entry.notes.length > 0 && <ul className="explorer-notes">
      {entry.notes.map((note, index) => <li key={index}>{note}</li>)}
    </ul>}
  </section>;
}

type Replay = { request: SandboxRequest } & ({ view: SandboxView; error?: never } | { view?: never; error: string });

export function Explorer() {
  const [request, setRequest] = useState<SandboxRequest>({ policy: "rr", scenario: "equal", actions: [] });
  const [requestClass, setRequestClass] = useState<RequestClass>("light");
  const [replay, setReplay] = useState<Replay | null>(null);
  const [selected, setSelected] = useState<number | null>(null);
  const { policy, scenario, actions } = request;
  const current = replay?.request === request ? replay : null;
  const pending = current == null;
  const capped = actions.length >= actionLimit;
  const history = replay?.view?.history ?? [];
  const entry = history.find(({ step }) => step === selected) ?? history.at(-1);
  const workerView = replay?.request.policy === policy && replay.request.scenario === scenario ? replay.view : undefined;

  useEffect(() => {
    const controller = new AbortController();
    void explore(request, controller.signal).then((view) => {
      if (!controller.signal.aborted) {
        setSelected(null);
        setReplay({ request, view });
      }
    }, (failure: unknown) => {
      if (!controller.signal.aborted) setReplay({
        request, error: failure instanceof Error ? failure.message : "Could not load the Algorithm Explorer.",
      });
    });
    return () => controller.abort();
  }, [request]);

  function change(update: SandboxChange) {
    if (pending) return;
    setRequest((before) => before === request ? changeSandbox(before, update) : before);
  }

  return <main className="explorer">
    <section className="topology explorer-topology" aria-labelledby="explorer-heading">
      <div className="section-heading">
        <div>
          <h2 id="explorer-heading">Algorithm Explorer</h2>
          <p>Synthetic inputs. Not live traffic and not evaluation results.</p>
        </div>
        {workerView && <span className="readout">Clock {workerView.clock_s} s</span>}
      </div>

      <div className="explorer-toolbar">
        <fieldset aria-disabled={pending}>
          <legend>Routing method</legend>
          <div className="method-options">
            {(Object.keys(methodLabels) as Policy[]).map((key) => <button key={key} type="button"
              title={methods[key].name} aria-label={methodLabels[key] + " · " + methods[key].name}
              aria-pressed={key === policy} onClick={() => { if (key !== policy) change({ type: "policy", policy: key }); }}>
              {methodLabels[key]}
            </button>)}
          </div>
        </fieldset>
        <div className="explorer-fields fields">
          <label>Scenario<select aria-disabled={pending} value={scenario}
            onChange={(event) => change({ type: "scenario", scenario: event.target.value as Scenario })}>
            {(Object.keys(scenarios) as Scenario[]).map((key) => <option key={key} value={key}>{scenarios[key].label}</option>)}
          </select></label>
          <label>Request class<select value={requestClass} onChange={(event) => setRequestClass(event.target.value as RequestClass)}>
            {Object.entries(classes).map(([key, label]) => <option key={key} value={key}>{label}</option>)}
          </select></label>
        </div>
        <div className="actions">
          <button type="button" className="primary" aria-disabled={pending || capped}
            onClick={() => change({ type: "next", class: requestClass })}>Next request</button>
          {(policy === "lrt-decay" || policy === "halb") && <button type="button" aria-disabled={pending || capped}
            onClick={() => change({ type: "advance" })}>Advance 6 s</button>}
          <button type="button" aria-disabled={pending} onClick={() => change({ type: "reset" })}>Reset</button>
        </div>
      </div>
      {capped && <p className="attention" role="status">Reset to continue</p>}

      <div className="explorer-tree">
        <div className="explorer-proxy-row">
          <div className="explorer-result" role="status">
            {entry && <>
              <strong>{entry.kind === "decision" ? (entry.picked ? "Why this pick?" : "Why no pick?") : "What changed?"}</strong>
              <p>{entry.summary}</p>
            </>}
          </div>
          <div className="node explorer-proxy">
            <NodeIcon kind="proxy" /><span className="node-title">Proxy</span>
            <span className="muted">{methods[policy].name}</span>
          </div>
        </div>
        <div className="explorer-workers">
          {workerNames.map((name) => <WorkerCard key={name} name={name} policy={policy} picked={entry?.picked === name}
            worker={workerView?.workers.find((worker) => worker.name === name)}
            disabled={capped || pending} act={change} />)}
        </div>
      </div>

      {pending && <p className="muted" role="status">Updating the sandbox…</p>}
      {current?.error && <div className="actions"><p className="attention" role="alert">{current.error}</p>
        <button type="button" onClick={() => setRequest({ ...request })}>Try again</button></div>}
      <details className="explain">
        <summary>What it is</summary>
        <dl>
          <dt>{methods[policy].name}</dt><dd>{methods[policy].picks}</dd>
          <dt>{scenarios[scenario].label}</dt><dd>{scenarios[scenario].what}
            {observesLatency(policy) && (scenario === "recovery" || scenario === "mixed") &&
              " Every worker starts with a latency sample for each request class. Worker 2's samples were slow."}
          </dd>
        </dl>
      </details>
    </section>
    {entry && <div className="workbench">
      {(entry.rows.length > 0 || entry.notes.length > 0 || entry.sampled.length > 1) && <Explanation entry={entry} />}
      <section className="inspector" aria-labelledby="history-heading">
        <h2 id="history-heading">History</h2>
        <ol className="explorer-history" reversed>
          {history.slice().reverse().map((item) => <li key={item.step}>
            <button type="button" aria-pressed={item.step === entry.step} onClick={() => setSelected(item.step)}>
              {item.step} · {item.kind === "decision"
                ? `${item.class ? classes[item.class] : "Request"} → ${item.picked ? workerLabel(item.picked) : "No pick"}`
                : item.summary}
            </button>
          </li>)}
        </ol>
      </section>
    </div>}
  </main>;
}
