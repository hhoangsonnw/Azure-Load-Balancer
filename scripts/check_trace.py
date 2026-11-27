#!/usr/bin/env python3
"""Check IDs and traceability in docs/agent. Prints OK or a list of problems; exit 1 on problems.

Checks:
  1. Each ID (EP, NFR, AC, PB, EV, OQ, OR) is defined exactly once, in its home file.
  2. Every ID referenced anywhere in docs/agent or CLAUDE.md is defined.
  3. Every NFR has a row in traceability table B; every AC is used by at least one PB.
  4. Every PB has a valid status, an estimate of 1-4 h, at least one AC, and known dependencies
     that appear earlier in the backlog.
  5. Consistency: each NFR listed on an AC row lists that AC in traceability table B.
"""
import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
DOCS = ROOT / "docs" / "agent"
HOME = {
    "EP": "01_Epics.md", "NFR": "02_NFR.md", "AC": "03_Acceptance_Criteria.md",
    "PB": "04_Product_Backlog.md", "OQ": "06_Current_State.md", "EV": "07_Evidence_Log.md",
    "OR": "09_Owner_Rules.md",
}
ID_RE = re.compile(r"\b(EP|NFR|AC|PB|EV|OQ|OR)-(\d{2,3})\b")
STATUSES = {"todo", "doing", "done", "blocked", "outline", "retired"}
problems = []


def rows(text):
    """Yield table rows (list of stripped cells), skipping header separators."""
    for line in text.splitlines():
        if line.startswith("|") and not re.match(r"^\|\s*-", line):
            yield [c.strip() for c in line.strip().strip("|").split("|")]


def ids_in(text):
    return {f"{a}-{b}" for a, b in ID_RE.findall(text)}


texts = {f.name: f.read_text(encoding="utf-8") for f in sorted(DOCS.glob("*.md"))}
claude_md = ROOT / "CLAUDE.md"
if claude_md.exists():
    texts["CLAUDE.md"] = claude_md.read_text(encoding="utf-8")

# 1. definitions: first cell of a table row in the home file
defined = {}
for prefix, fname in HOME.items():
    if fname not in texts:
        problems.append(f"missing file {fname}")
        continue
    for r in rows(texts[fname]):
        m = ID_RE.fullmatch(r[0]) if r else None
        if m and m.group(1) == prefix:
            if r[0] in defined:
                problems.append(f"{r[0]} defined twice in {fname}")
            defined[r[0]] = r

# 2. references
for fname, text in texts.items():
    for ref in sorted(ids_in(text)):
        if ref not in defined:
            problems.append(f"{fname}: reference to undefined {ref}")

# 3 and 5. traceability table B and AC usage
trace = texts.get("05_Traceability.md", "")
part_b = trace.split("## B.", 1)[1] if "## B." in trace else ""
b_rows = {r[0]: r for r in rows(part_b) if r and r[0].startswith("NFR-")}
for nfr in (k for k in defined if k.startswith("NFR-")):
    if nfr not in b_rows:
        problems.append(f"{nfr} has no row in traceability table B")
for ac, r in ((k, v) for k, v in defined.items() if k.startswith("AC-")):
    for nfr in ids_in(r[-1]):
        if nfr.startswith("NFR-") and nfr in b_rows and ac not in ids_in(b_rows[nfr][1]):
            problems.append(f"{ac} cites {nfr}, but table B row {nfr} does not list {ac}")

# 4. backlog
order, used_acs = [], set()
for pb, r in ((k, v) for k, v in defined.items() if k.startswith("PB-")):
    order.append(pb)
    if len(r) < 7:
        problems.append(f"{pb}: row has too few columns")
        continue
    _, epic, _, est, status, acs, deps = r[:7]
    if status not in STATUSES:
        problems.append(f"{pb}: invalid status '{status}'")
    if status != "retired":
        if not est.isdigit() or not 1 <= int(est) <= 4:
            problems.append(f"{pb}: estimate '{est}' is not 1-4 h")
        if not ids_in(acs):
            problems.append(f"{pb}: no AC")
        if not epic.startswith("EP-"):
            problems.append(f"{pb}: no epic")
    used_acs |= ids_in(acs)
    for dep in ids_in(deps):
        if dep not in order[:-1]:
            problems.append(f"{pb}: depends on {dep}, which is not an earlier backlog item")
for ac in (k for k in defined if k.startswith("AC-")):
    if ac not in used_acs:
        problems.append(f"{ac} is not used by any backlog item")

if problems:
    print("PROBLEMS:")
    for p in problems:
        print(" -", p)
    sys.exit(1)
print(f"OK ({sum(1 for k in defined if k.startswith('NFR-'))} NFR, "
      f"{sum(1 for k in defined if k.startswith('AC-'))} AC, {len(order)} PB, "
      f"{sum(1 for k in defined if k.startswith('EV-'))} EV, "
      f"{sum(1 for k in defined if k.startswith('OQ-'))} OQ)")
