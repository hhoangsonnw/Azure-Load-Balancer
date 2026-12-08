import { useEffect, useRef, useState } from "react";
import { createRoot } from "react-dom/client";
import { Explorer } from "./Explorer";
import { Explain, Inspector, methods } from "./Inspector";
import { canSubmit, observes, resetStages, restarting, routeSample, send, stateAfterReply, workerLabel } from "./lab";
import type { Command, Lab, Policy } from "./lab";
import { timeText, Topology } from "./Topology";
import type { Selection } from "./Topology";

type Reading = { lab: Lab | null; sequence: number; dots: number[]; lastRead: string | null; error: string };
type Operation = { command: Command; restart: string; after: number | null; note: string };
const tabs = ["Live Lab", "Algorithm Explorer"] as const;

function Reset({ disabled, submit }: { disabled: boolean; submit: (command: Command) => void }) {
  const dialog = useRef<HTMLDialogElement>(null);
  const cancel = useRef<HTMLButtonElement>(null);
  const confirm = useRef<HTMLButtonElement>(null);
  return <>
    <button type="button" disabled={disabled} onClick={(event) => {
      event.currentTarget.focus();
      dialog.current?.showModal();
      cancel.current?.focus();
    }}>Reset lab</button>
    <dialog ref={dialog} aria-labelledby="reset-heading" aria-describedby="reset-details" onKeyDown={(event) => {
      if (event.key !== "Tab") return;
      if (event.shiftKey && document.activeElement === cancel.current) {
        event.preventDefault();
        confirm.current?.focus();
      } else if (!event.shiftKey && document.activeElement === confirm.current) {
        event.preventDefault();
        cancel.current?.focus();
      }
    }}>
      <h2 id="reset-heading">Reset the lab?</h2>
      <div id="reset-details">
        <p>This restores the default settings from <code>make lab</code>.</p>
        <ul>
          <li>Stop traffic.</li>
          <li>Restart the proxy with Round Robin and passive health off.</li>
          <li>Start all workers at full capacity, with faults and not-ready settings cleared.</li>
        </ul>
      </div>
      <div className="actions">
        <button ref={cancel} type="button" onClick={() => dialog.current?.close()}>Cancel</button>
        <button ref={confirm} className="primary" type="button" onClick={() => {
          dialog.current?.close();
          submit({ path: "/api/reset", body: { confirm: true } });
        }}>Reset lab</button>
      </div>
    </dialog>
  </>;
}

function Header({ lab, reset, tab, selectTab }: {
  lab: Lab | null;
  reset?: React.ReactNode;
  tab: number;
  selectTab: (tab: number) => void;
}) {
  return <header className="masthead">
    <div className="brand">
      <svg className="brand-mark" viewBox="0 0 32 32" aria-hidden="true">
        <path d="M16 5 5 11.5 16 18l11-6.5L16 5ZM5 16l11 6.5L27 16M5 21l11 6.5L27 21" />
      </svg>
      <div><h1>CloudAdapt <span>Lab</span></h1><p>Local demo, not an evaluation</p></div>
    </div>
    <div className="masthead-actions" hidden={tab !== 0}>
      <span className="lab-status"><span className={lab?.ownership.held ? "live-mark" : "idle-mark"} aria-hidden="true" />
        {lab?.ownership.held ? "Lab connected" : "Lab unavailable"}</span>
      {reset}
    </div>
    <div className="masthead-tabs actions" role="tablist" aria-label="Lab views">
      {tabs.map((label, index) => <button key={label} type="button" role="tab"
        id={"lab-tab-" + index} aria-controls={"lab-panel-" + index} aria-selected={index === tab}
        tabIndex={index === tab ? 0 : -1} onClick={(event) => {
          selectTab(index);
          event.currentTarget.focus();
        }} onKeyDown={(event) => {
          let next: number;
          switch (event.key) {
            case "ArrowLeft": next = (index + tabs.length - 1) % tabs.length; break;
            case "ArrowRight": next = (index + 1) % tabs.length; break;
            case "Home": next = 0; break;
            case "End": next = tabs.length - 1; break;
            default: return;
          }
          event.preventDefault();
          selectTab(next);
          document.getElementById("lab-tab-" + next)?.focus();
        }}>{label}</button>)}
    </div>
  </header>;
}

function ControlBar({ lab, disabled, submit }: {
  lab: Lab | null; disabled: boolean; submit: (command: Command) => void;
}) {
  const policy = lab?.proxy.policy;
  const passive = lab?.proxy.passive;
  const unknown = policy == null || passive == null;
  return <section className="control-bar" aria-label="Proxy controls">
    <fieldset disabled={disabled || unknown} aria-describedby={unknown ? "proxy-unavailable" : undefined}>
      <legend>Routing method</legend>
      <div className="method-options">
        {(Object.keys(methods) as Policy[]).map((key) => <button key={key} type="button"
          aria-pressed={key === policy} onClick={() => {
            if (passive != null && key !== policy) submit({ path: "/api/proxy", body: { policy: key, passive } });
          }}>{methods[key].name}</button>)}
      </div>
      <label className="passive-switch">
        <input type="checkbox" role="switch" checked={passive === true}
          aria-label="Passive health" onChange={(event) => {
            if (policy != null) submit({ path: "/api/proxy", body: { policy, passive: event.target.checked } });
          }} />
        <span>Passive health <strong>{passive == null ? "No data" : passive ? "On" : "Off"}</strong></span>
      </label>
    </fieldset>
    {unknown && <p className="muted" id="proxy-unavailable">Waiting for the proxy’s current settings.</p>}
  </section>;
}

const ownershipFix = {
  conflict: "Close the other lab UI or wait for the measured run to finish.",
  lab_not_running: "Run make lab from this checkout, then try again.",
  other_checkout: "Stop the lab from the checkout that started it. Then run make lab here.",
  docker_unavailable: "Start Docker and make sure it can reach the lab, then try again.",
  "": "Check that the lab is running from this checkout, then try again.",
};

function Footer({ lab }: { lab: Lab | null }) {
  const links = [
    { name: "Grafana", url: "http://127.0.0.1:13000", observed: lab?.monitoring.grafana },
    { name: "Prometheus", url: "http://127.0.0.1:19090", observed: lab?.monitoring.prometheus },
    { name: "Raw numbers", url: "http://127.0.0.1:18080/metrics", observed: lab?.proxy.metrics_ok },
  ];
  return <footer className="foot">
    <details className="events">
      <summary>Event timeline <span>{lab == null ? "No data" : lab.events.length}</span></summary>
      {lab == null ? <p>No data</p> : lab.events.length === 0 ? <p>No events observed yet.</p> :
        <ol>{lab.events.slice().reverse().map((event, index) => <li key={index}>
          <time dateTime={event.time}>{timeText(event.time)}</time><strong>{event.source}</strong><span>{event.text}</span>
        </li>)}</ol>}
      <Explain title="About events and monitoring"
        what="The timeline shows events the helper observed. The raw numbers are the proxy’s metrics."
        change="Traffic, faults and health settings can add events. Opening a monitoring tool leaves the lab settings as they are."
        watch="Use event times to line up a change with shifts in share, reply time and errors." />
    </details>
    <nav aria-label="Monitoring and documentation">
      {links.map(({ name, url, observed }) => <span key={name}>
        <a href={url} target="_blank" rel="noreferrer">{name} ↗</a>
        <small>{observed == null ? "No data" : observed ? "Available" : "Unavailable"}</small>
      </span>)}
      <a href="https://github.com/hhoangsonnw/Azure-Load-Balancer#readme" target="_blank" rel="noreferrer">Project docs ↗</a>
    </nav>
  </footer>;
}

function App() {
  const [tab, setTab] = useState(0);
  const [explorerOpened, setExplorerOpened] = useState(false);
  const [reading, setReading] = useState<Reading>({ lab: null, sequence: 0, dots: [], lastRead: null, error: "" });
  const [selection, setSelection] = useState<Selection>("traffic");
  const [operation, setOperation] = useState<Operation | null>(null);
  const [note, setNote] = useState("");
  const [error, setError] = useState("");
  const pollSequence = useRef(0);
  const pendingCommand = useRef<Command | null>(null);
  const lab = reading.lab;
  const progressLab = operation ? stateAfterReply(reading, operation.after) : lab;
  const stopCommand: Command = { path: "/api/traffic", body: { rate: 0, mix: lab?.traffic.mix ?? "mixed" } };

  useEffect(() => {
    const controller = new AbortController();
    let timer: number | undefined;
    async function poll() {
      const sequence = ++pollSequence.current;
      try {
        const response = await fetch("/api/state", { signal: controller.signal, cache: "no-store" });
        if (!response.ok) throw new Error("Lab state unavailable");
        const current: Lab = await response.json();
        if (controller.signal.aborted) return;
        setReading((before) => ({
          lab: current, sequence,
          dots: routeSample(before.lab, current),
          lastRead: current.proxy.metrics_ok && current.read_at ? current.read_at : before.lastRead,
          error: "",
        }));
      } catch {
        if (controller.signal.aborted) return;
        setReading((before) => ({
          ...before, lab: null, sequence, dots: [], error: "Could not read the lab helper. Retrying.",
        }));
      } finally {
        if (!controller.signal.aborted) timer = window.setTimeout(poll, 1000);
      }
    }
    void poll();
    return () => {
      controller.abort();
      window.clearTimeout(timer);
    };
  }, []);

  useEffect(() => {
    if (!operation || !progressLab || !observes(progressLab, operation.command)) return;
    setNote(operation.note || "Change observed.");
    setOperation(null);
    pendingCommand.current = null;
  }, [operation, progressLab]);

  async function submit(command: Command) {
    const previous = pendingCommand.current;
    if (!canSubmit(lab, previous !== null, command)) return;
    if (command.path === "/api/traffic" && command.body.rate === 0) {
      setError("");
      try {
        setNote(await send(command));
        if (previous?.path === "/api/traffic" && pendingCommand.current === previous) {
          pendingCommand.current = null;
          setOperation(null);
        }
      } catch (failure) {
        setError(failure instanceof Error ? failure.message : "Could not stop traffic.");
      }
      return;
    }
    pendingCommand.current = command;
    const restart = restarting(lab, command);
    setError("");
    setNote("");
    setOperation({ command, restart, after: null, note: "" });
    try {
      const result = await send(command);
      if (pendingCommand.current === command) setOperation({ command, restart, after: pollSequence.current, note: result });
    } catch (failure) {
      if (pendingCommand.current !== command) return;
      setError(failure instanceof Error ? failure.message : "The change failed.");
      setOperation(null);
      pendingCommand.current = null;
    }
  }

  function stopWaiting() {
    setOperation(null);
    setNote("Stopped waiting for the change. The page still shows observed settings.");
    pendingCommand.current = null;
  }

  const pending = operation && (operation.after == null
    ? operation.restart ? "Restarting " + operation.restart + ". Some requests can fail during the restart." : "Sending change…"
    : "Change accepted. Waiting for the lab to show it.");
  const actionDisabled = lab == null || !lab.ownership.held || !!lab.busy || operation !== null;
  const observedRestarts = [progressLab?.proxy.process === "restarting" && "the proxy",
    ...(progressLab?.workers ?? []).filter(({ process }) => process === "restarting").map(({ name }) => workerLabel(name))].filter(Boolean);
  const activity = observedRestarts.length > 0
    ? "Restarting " + observedRestarts.join(", ") + ". Some requests can fail during the restart."
    : pending || (lab?.busy && "Lab busy · " + lab.busy);
  const status = [activity, reading.error].filter(Boolean).join(" ") || note;

  const feedback = <>
    <div role="status">
      {status && <p className="feedback">{status}</p>}
      {operation?.command.path === "/api/reset" && <ul className="reset-steps">
        {resetStages(progressLab).map(([stage, observed]) => <li key={stage}>{stage} · {observed ? "Observed" : "Waiting"}</li>)}
      </ul>}
    </div>
    {(error || lab?.last_error) && <p role="alert" className="feedback attention">{error || lab?.last_error}</p>}
    {operation?.after != null && lab != null && !lab.busy &&
      <button type="button" onClick={stopWaiting}>Stop waiting for observation</button>}
  </>;

  return <div className="shell">
    <Header lab={lab} tab={tab} reset={(!lab || lab.ownership.held) && <Reset disabled={actionDisabled} submit={submit} />}
      selectTab={(next) => {
        setTab(next);
        if (next === 1) setExplorerOpened(true);
      }} />
    <div role="tabpanel" id="lab-panel-0" aria-labelledby="lab-tab-0" tabIndex={0} hidden={tab !== 0}>
      {lab && !lab.ownership.held ? <main className="conflict">
        <h2>The lab is unavailable</h2>
        <p>{ownershipFix[lab.ownership.problem]}</p>
        {lab.ownership.detail && <p className="muted">{lab.ownership.detail}</p>}
        {feedback}
        <button className="primary" type="button" disabled={operation !== null || !!lab.busy}
          onClick={() => void submit({ path: "/api/retry", body: {} })}>Try again</button>
        <button type="button" onClick={() => void submit(stopCommand)}>Stop traffic</button>
      </main> : <main>
        <ControlBar lab={lab} disabled={actionDisabled} submit={(command) => {
          setSelection("proxy");
          void submit(command);
        }} />
        {feedback}
        {lab?.reset_needed && !status && <p className="feedback muted">Lab settings differ from the defaults.</p>}
        <div className="workbench">
          <Topology lab={lab} dots={reading.dots} selection={selection} select={setSelection} lastRead={reading.lastRead} />
          <Inspector lab={lab} selection={selection} disabled={actionDisabled} submit={submit}
            stopTraffic={canSubmit(lab, operation !== null, stopCommand) ? () => void submit(stopCommand) : undefined} />
        </div>
        <Footer lab={lab} />
      </main>}
    </div>
    <div role="tabpanel" id="lab-panel-1" aria-labelledby="lab-tab-1" tabIndex={0} hidden={tab !== 1}>
      {explorerOpened && <Explorer />}
    </div>
  </div>;
}

createRoot(document.getElementById("root")!).render(<App />);
