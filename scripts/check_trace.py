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
import math
import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
DOCS = ROOT / "docs" / "agent"
HOME = {
    "EP": "01_Epics.md", "NFR": "02_NFR.md", "AC": "03_Acceptance_Criteria.md",
    "PB": "04_Product_Backlog.md", "OQ": "06_Current_State.md 10_Answered_Questions.md", "EV": "07_Evidence_Log.md",
    "OR": "09_Owner_Rules.md",
}
ID_RE = re.compile(r"\b(EP|NFR|AC|PB|EV|OQ|OR)-(\d{2,3})\b")
STATUSES = {"todo", "doing", "done", "blocked", "outline", "retired"}
PIPE_RE = re.compile(r"\\.|(\|)")
SEPARATOR_RE = re.compile(r":?-+:?")
FENCE_RE = re.compile(r"^ {0,3}(`{3,}|~{3,})(.*)$")
NUMBER_RE = re.compile(r"[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][+-]?[0-9]+)?")
DEPENDENCIES_RE = re.compile(r"PB-[0-9]{2}(?:\s*,\s*PB-[0-9]{2})*")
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


def unfenced_lines(text):
    """Preserve line numbers and break table continuity at fenced blocks."""
    fence = ""
    for line in text.splitlines():
        match = FENCE_RE.match(line)
        if fence:
            if match and match[1].startswith(fence) and not match[2].strip():
                fence = ""
            yield ""
        elif match and (match[1][0] == "~" or "`" not in match[2]):
            fence = match[1]
            yield ""
        else:
            yield line


def tables(lines, fname):
    """Yield each header, numbered separator, and numbered data rows."""
    parsed = [cells(line) for line in lines]
    index = 0
    while index < len(lines):
        row = parsed[index]
        if row and not separator(row) and index + 1 < len(lines) and separator(parsed[index + 1]):
            header = row
            divider = (index + 2, parsed[index + 1])
            index += 2
            body = []
            while index < len(lines) and parsed[index]:
                body.append((index + 1, parsed[index]))
                index += 1
            yield header, divider, body
        else:
            if row and lines[index].lstrip().startswith("|") and ID_RE.fullmatch(row[0]):
                problems.append(f"{fname}:{index + 1}: {row[0]} row is outside a table")
            index += 1


def ids_in(text):
    return {f"{a}-{b}" for a, b in ID_RE.findall(text)}


texts = {f.name: f.read_text(encoding="utf-8") for f in sorted(DOCS.glob("*.md"))}
claude_md = ROOT / "CLAUDE.md"
if claude_md.exists():
    texts["CLAUDE.md"] = claude_md.read_text(encoding="utf-8")

visible_lines = {fname: list(unfenced_lines(text)) for fname, text in texts.items()}
document_tables = {fname: list(tables(lines, fname)) for fname, lines in visible_lines.items()}

# R1. The evidence log is an append-only history with legacy rows.
for fname, file_tables in document_tables.items():
    if fname in {"07_Evidence_Log.md", "CLAUDE.md"}:
        continue
    for header, divider, body in file_tables:
        for line, row in [divider, *body]:
            if len(row) != len(header):
                problems.append(f"{fname}:{line}: table row has {len(row)} cells, expected {len(header)}")

# 1. definitions: first cell of a table row in the home file
defined = {}
evidence_related = {}
for prefix, fname in [(p, f) for p, home in HOME.items() for f in home.split()]:
    if fname not in texts:
        problems.append(f"missing file {fname}")
        continue
    for header, _, body in document_tables[fname]:
        for _, row in body:
            identifier = row[0]
            match = ID_RE.fullmatch(identifier)
            if match and match[1] == prefix:
                if identifier in defined:
                    problems.append(f"{identifier} defined twice in {fname}")
                defined[identifier] = row
                if prefix == "EV" and "Related" in header and header.index("Related") < len(row):
                    evidence_related[identifier] = ids_in(row[header.index("Related")])

# 2. references
for fname, text in texts.items():
    for ref in sorted(ids_in(text)):
        if ref not in defined:
            problems.append(f"{fname}: reference to undefined {ref}")

# 3 and 5. traceability table B and AC usage
trace_file = "05_Traceability.md"
trace_tables = document_tables.get(trace_file, [])
part_b = next((i for i, line in enumerate(visible_lines.get(trace_file, []), 1)
               if line.startswith("## B.")), None)
b_rows = {row[0]: row for _, _, body in trace_tables for line, row in body
          if part_b is not None and line > part_b and row[0].startswith("NFR-")}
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
    if pb in done and (len(r) < 8 or not NUMBER_RE.fullmatch(r[7])
                       or not 0 <= float(r[7]) < math.inf):
        problems.append(f"{pb}: done item requires a numeric Actual that is finite and non-negative")
    used_acs |= ids_in(acs)
    if deps != "—" and not DEPENDENCIES_RE.fullmatch(deps):
        problems.append(f"{pb}: invalid Depends-on '{deps}'; expected — or comma-separated PB-NN IDs")
        continue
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
for header, _, body in trace_tables:
    evidence_index = header.index("Evidence") if "Evidence" in header else len(header)
    for line, row in body:
        for column in ("AC", "PB"):
            if column not in header or header.index(column) >= len(row):
                continue
            refs = {ref for ref in ids_in(row[header.index(column)]) if ref.startswith(column + "-")}
            traced.update(refs)
            if column == "PB" and refs & done:
                evidence = ids_in(row[evidence_index]) if evidence_index < len(row) else set()
                for pb in sorted(refs & done):
                    if not any(pb in evidence_related.get(ev, ()) for ev in evidence):
                        problems.append(f"{trace_file}:{line}: missing Evidence for {pb} (requires a defined EV whose Related column lists {pb})")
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
