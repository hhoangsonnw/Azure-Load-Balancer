import { workerLabel, workerNames } from "./lab";
import type { Lab, Worker, WorkerName } from "./lab";

export type Selection = "traffic" | "proxy" | WorkerName;

export const processLabels = { running: "Running", stopped: "Stopped", restarting: "Restarting", unknown: "No data" };
export const readinessLabels = { healthy: "Healthy", recovering: "Recovering", unhealthy: "Unhealthy" };
export const passiveLabels = { off: "Off", normal: "Normal", set_aside: "Set aside", being_tried: "Being tried" };
export const getsLabels = { yes: "Gets requests", test_only: "One test request at a time", no: "Gets no requests", fail_open: "Gets requests by fail-open" };
export const faultLabels = { none: "None", slow: "Slow", errors: "Errors" };

export function value<T extends string>(field: T | null | undefined, labels: Record<T, string>) {
  return field == null ? "No data" : labels[field];
}

export function numberText(amount: number | null | undefined, suffix = "") {
  return amount == null ? "No data" : amount.toLocaleString(undefined, { maximumFractionDigits: 2 }) + suffix;
}

export function timeText(time: string) {
  return new Date(time).toLocaleTimeString();
}

export function faultText(worker: Worker | undefined) {
  if (worker?.fault_active == null) return "No data";
  return worker.fault_active ? value(worker.fault_mode, faultLabels) : "None active";
}

function NodeIcon({ kind }: { kind: "traffic" | "proxy" | "worker" }) {
  const lines = {
    traffic: "M2 12h4l3-7 4 14 3-7h6",
    proxy: "M3 12h7m0 0 6-7h5m-11 7 6 7h5",
    worker: "M4 5h16v5H4zm0 9h16v5H4zm3-6.5h1m-1 9h1",
  };
  return <svg className="node-icon" viewBox="0 0 24 24" aria-hidden="true">
    <path d={lines[kind]} />
  </svg>;
}

const branches = [
  "M0 150 H30 Q62 150 62 118 V82 Q62 50 94 50 H140",
  "M0 150 H140",
  "M0 150 H30 Q62 150 62 182 V218 Q62 250 94 250 H140",
];
const downBranches = [
  "M230 0 V7 Q230 26 211 26 H70 Q50 26 50 46 V60",
  "M230 0 V7 Q230 26 211 26 H172 Q150 26 150 48 V60",
  "M230 0 V7 Q230 26 243 26 Q250 26 250 46 V60",
];

function Routes({ paths, dots, down = false }: { paths: string[]; dots: number[]; down?: boolean }) {
  return <svg className={down ? "routes routes-down" : "routes routes-across"}
    viewBox={down ? "0 0 300 60" : "0 0 140 300"} preserveAspectRatio="none" aria-hidden="true">
    {paths.map((path, index) => <g key={path}>
      <path className="route-line" d={path} />
      {Array.from({ length: dots[index] ?? 0 }, (_, dot) => <circle className="route-dot" key={dot} r="3">
        <animateMotion path={path} dur=".62s" begin={String(dot * 0.055) + "s"} />
        <animate attributeName="opacity" values="0;1;1;0" keyTimes="0;.12;.82;1"
          dur=".62s" begin={String(dot * 0.055) + "s"} />
      </circle>)}
    </g>)}
  </svg>;
}

export function Topology({ lab, dots, selection, select, lastRead }: {
  lab: Lab | null;
  dots: number[];
  selection: Selection;
  select: (selection: Selection) => void;
  lastRead: string | null;
}) {
  const rate = lab?.traffic.rate;
  const metrics = lab?.proxy.metrics_ok === true;
  return <section className="topology" aria-labelledby="topology-heading">
    <div className="section-heading">
      <div>
        <h2 id="topology-heading">Live topology</h2>
        <p>Select a node for settings and observed numbers.</p>
      </div>
      <span className={metrics ? "readout" : "readout attention"}>
        {metrics ? <><span className="live-mark" aria-hidden="true" />{lab.proxy.window_s == null
          ? "Reading proxy metrics" : numberText(lab.proxy.window_s, " s") + " measurement window"}</>
          : <>Proxy metrics unavailable · {lastRead == null ? "No successful read yet" :
            <>Last read <time dateTime={lastRead}>{timeText(lastRead)}</time></>}</>}
      </span>
    </div>
    <div className="network">
      <button type="button" className="node traffic-node" aria-pressed={selection === "traffic"}
        onClick={() => select("traffic")}>
        <NodeIcon kind="traffic" />
        <span className="node-title">Traffic source</span>
        <span className="muted">{rate === 0 ? "Off" : numberText(rate, " requests/s")}</span>
      </button>
      <div className="inlet" aria-hidden="true" />
      <button type="button" className="node proxy-node" aria-pressed={selection === "proxy"}
        onClick={() => select("proxy")}>
        <NodeIcon kind="proxy" />
        <span className="node-title">Proxy</span>
        <span className="muted">{value(lab?.proxy.process, processLabels)}</span>
      </button>
      <Routes key={"across" + lab?.read_at} paths={branches} dots={metrics ? dots : []} />
      <Routes key={"down" + lab?.read_at} paths={downBranches} dots={metrics ? dots : []} down />
      <div className="workers">
        {workerNames.map((name) => {
          const worker = lab?.workers.find((item) => item.name === name);
          const tags = [
            worker?.process && worker.process !== "running" && value(worker.process, processLabels),
            worker?.readiness && worker.readiness !== "healthy" && value(worker.readiness, readinessLabels),
            worker?.not_ready_set && "Not ready set",
            worker?.fault_active && "Fault: " + faultText(worker),
            worker?.passive && worker.passive !== "normal" && worker.passive !== "off" && value(worker.passive, passiveLabels),
          ].filter((tag): tag is string => !!tag);
          return <button type="button" className="node worker-node" key={name} aria-pressed={selection === name}
            onClick={() => select(name)}>
            <span className="worker-heading"><NodeIcon kind="worker" /><span className="node-title">{workerLabel(name)}</span></span>
            <span className="worker-eligibility">
              <span>{value(worker?.gets, getsLabels)}</span>
              <span className="share">{worker?.share == null ? "No data" : numberText(worker.share * 100, "%")}</span>
            </span>
            {worker?.gets_reason && <span className="muted gets-reason">{worker.gets_reason}</span>}
            {worker?.share != null && <meter min={0} max={1} value={worker.share} aria-label={workerLabel(name) + " observed share"} />}
            {tags.length > 0 && <span className="worker-marks">
              {tags.map((tag) => <span key={tag}>{tag}</span>)}
            </span>}
          </button>;
        })}
      </div>
    </div>
    <p className="flow-key">
      <span className="motion-key"><span className="live-mark" aria-hidden="true" />Dots sample increases in routed requests.</span>
      <span>Bars show each worker’s observed share.</span>
    </p>
  </section>;
}
