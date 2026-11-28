#!/usr/bin/env python3
"""Check IDs and traceability in docs/agent. Prints OK or a list of problems; exit 1 on problems.

Checks:
  1. Each ID (EP, NFR, AC, PB, EV, OQ, OR) is defined exactly once, in its home file.
  2. Every ID referenced anywhere in docs/agent or CLAUDE.md is defined.
  3. Every NFR has a row in traceability table B; every AC is used by at least one PB.
  4. Every PB has a valid status, an estimate of 1-4 h, at least one AC, and known dependencies
     that appear earlier in the backlog.
  5. Consistency: each NFR listed on an AC row lists that AC in traceability table B.
  R1-R4. Table widths, trace coverage, completion records, and evidence for done items.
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
PIPE_RE = re.compile(r"\\.|(\|)")
SEPARATOR_RE = re.compile(r":?-+:?")
NUMBER_RE = re.compile(r"[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][+-]?[0-9]+)?")
problems = []


def cells(line):
    line = line.strip()
    pipes = [m.start() for m in PIPE_RE.finditer(line) if m.group(1)]
    if not pipes:
        return []
    if pipes[0] != 0:
        pipes.insert(0, -1)
    if len(pipes) == 1 or pipes[-1] != len(line) - 1:
        pipes.append(len(line))
    return [line[left + 1:right].strip() for left, right in zip(pipes, pipes[1:])]


def separator(row):
    return row and all(SEPARATOR_RE.fullmatch(cell) for cell in row)


def rows(text):
    """Yield table rows (list of stripped cells), skipping header separators."""
    for line in text.splitlines():
        row = cells(line)
        if row and not separator(row):
            yield row


def tables(text):
    """Yield each header and its numbered rows, including the separator row."""
    lines = [cells(line) for line in text.splitlines()]
    index = 1
    while index < len(lines):
        if lines[index - 1] and separator(lines[index]):
            header = lines[index - 1]
            body = []
            while index < len(lines) and lines[index]:
                body.append((index + 1, lines[index]))
                index += 1
            yield header, body
        index += 1


def ids_in(text):
    return {f"{a}-{b}" for a, b in ID_RE.findall(text)}


texts = {f.name: f.read_text(encoding="utf-8") for f in sorted(DOCS.glob("*.md"))}
claude_md = ROOT / "CLAUDE.md"
if claude_md.exists():
    texts["CLAUDE.md"] = claude_md.read_text(encoding="utf-8")

# R1. The evidence log is an append-only history with legacy rows.
for fname, text in texts.items():
    if fname in {"07_Evidence_Log.md", "CLAUDE.md"}:
        continue
    for header, body in tables(text):
        for line, row in body:
            if len(row) != len(header):
                problems.append(f"{fname}:{line}: table row has {len(row)} cells, expected {len(header)}")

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
        if nfr in b_rows and len(b_rows[nfr]) > 1 and ac not in ids_in(b_rows[nfr][1]):
            problems.append(f"{ac} cites {nfr}, but table B row {nfr} does not list {ac}")

# 4. backlog
done = {pb for pb, r in defined.items() if pb.startswith("PB-") and len(r) > 4 and r[4] == "done"}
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
    if pb in done and (len(r) < 8 or not NUMBER_RE.fullmatch(r[7])):
        problems.append(f"{pb}: done item requires a numeric Actual")
    used_acs |= ids_in(acs)
    for dep in sorted(ids_in(deps)):
        if dep not in order[:-1]:
            problems.append(f"{pb}: depends on {dep}, which is not an earlier backlog item")
        if pb in done and dep not in done:
            problems.append(f"{pb}: done item depends on {dep}, which is not done")
for ac in (k for k in defined if k.startswith("AC-")):
    if ac not in used_acs:
        problems.append(f"{ac} is not used by any backlog item")

# R2 and R4. Count IDs in their traceability columns and require evidence for done items.
traced = set()
for header, body in tables(trace):
    for line, row in body[1:]:
        for column in ("AC", "PB"):
            if column not in header or header.index(column) >= len(row):
                continue
            refs = {ref for ref in ids_in(row[header.index(column)]) if ref.startswith(column + "-")}
            traced.update(refs)
            if column == "PB" and refs & done and (len(row) < len(header) or not row[-1]):
                problems.append(f"05_Traceability.md:{line}: missing Evidence for {', '.join(sorted(refs & done))}")
for item, row in defined.items():
    if item.startswith("AC-") or (item.startswith("PB-") and len(row) > 4 and row[4] != "retired"):
        if item not in traced:
            problems.append(f"{item} is missing from 05_Traceability.md")

if problems:
    print("PROBLEMS:")
    for p in problems:
        print(" -", p)
    sys.exit(1)
print(f"OK ({sum(1 for k in defined if k.startswith('NFR-'))} NFR, "
      f"{sum(1 for k in defined if k.startswith('AC-'))} AC, {len(order)} PB, "
      f"{sum(1 for k in defined if k.startswith('EV-'))} EV, "
      f"{sum(1 for k in defined if k.startswith('OQ-'))} OQ)")
