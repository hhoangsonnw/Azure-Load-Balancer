use indexmap::IndexMap;
use regex::Regex;
use std::collections::{BTreeSet, HashMap, HashSet};
use std::path::Path;
use std::sync::OnceLock;

const HOME: &[(&str, &[&str])] = &[
    ("EP", &["01_Epics.md"]),
    ("NFR", &["02_NFR.md"]),
    ("AC", &["03_Acceptance_Criteria.md"]),
    ("PB", &["04_Product_Backlog.md"]),
    ("OQ", &["06_Current_State.md", "10_Answered_Questions.md"]),
    ("EV", &["07_Evidence_Log.md"]),
    ("OR", &["09_Owner_Rules.md"]),
];

fn id_re() -> &'static Regex {
    static RE: OnceLock<Regex> = OnceLock::new();
    RE.get_or_init(|| Regex::new(r"\b(EP|NFR|AC|PB|EV|OQ|OR)-(\d{2,3})\b").unwrap())
}

fn number_re() -> &'static Regex {
    static RE: OnceLock<Regex> = OnceLock::new();
    RE.get_or_init(|| {
        Regex::new(r"^[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][+-]?[0-9]+)?$").unwrap()
    })
}

fn deps_re() -> &'static Regex {
    static RE: OnceLock<Regex> = OnceLock::new();
    RE.get_or_init(|| Regex::new(r"^PB-[0-9]{2}(?:\s*,\s*PB-[0-9]{2})*$").unwrap())
}

fn is_separator_cell(s: &str) -> bool {
    let mut bytes = s.as_bytes();
    if bytes.is_empty() {
        return false;
    }
    if bytes[0] == b':' {
        bytes = &bytes[1..];
    }
    if !bytes.is_empty() && bytes[bytes.len() - 1] == b':' {
        bytes = &bytes[..bytes.len() - 1];
    }
    !bytes.is_empty() && bytes.iter().all(|&b| b == b'-')
}

fn separator(row: &[String]) -> bool {
    !row.is_empty() && row.iter().all(|cell| is_separator_cell(cell))
}

fn cells(line: &str) -> Vec<String> {
    let line = line.trim();
    let bytes = line.as_bytes();
    let mut pipes: Vec<isize> = Vec::new();
    let mut i = 0;
    while i < bytes.len() {
        if bytes[i] == b'\\' {
            i += 2;
            continue;
        }
        if bytes[i] == b'|' {
            pipes.push(i as isize);
        }
        i += 1;
    }
    if pipes.is_empty() {
        return Vec::new();
    }
    if pipes[0] != 0 {
        pipes.insert(0, -1);
    }
    if pipes.len() == 1 || *pipes.last().unwrap() != (line.len() as isize - 1) {
        pipes.push(line.len() as isize);
    }
    pipes
        .windows(2)
        .map(|w| {
            let left = (w[0] + 1) as usize;
            let right = w[1] as usize;
            line[left..right].trim().to_string()
        })
        .collect()
}

fn parse_fence(line: &str) -> Option<(&str, &str)> {
    let bytes = line.as_bytes();
    let mut spaces = 0;
    while spaces < bytes.len() && spaces < 3 && bytes[spaces] == b' ' {
        spaces += 1;
    }
    let rest = &line[spaces..];
    let first = *rest.as_bytes().first()?;
    if first != b'`' && first != b'~' {
        return None;
    }
    let count = rest.bytes().take_while(|&b| b == first).count();
    if count < 3 {
        return None;
    }
    Some((&rest[..count], &rest[count..]))
}

fn unfenced_lines(text: &str) -> Vec<String> {
    let mut out = Vec::new();
    let mut fence = String::new();
    for line in text.lines() {
        let m = parse_fence(line);
        if !fence.is_empty() {
            if let Some((marker, info)) = m {
                if marker.starts_with(&fence) && info.trim().is_empty() {
                    fence.clear();
                }
            }
            out.push(String::new());
        } else if let Some((marker, info)) = m {
            if marker.starts_with('~') || !info.contains('`') {
                fence = marker.to_string();
                out.push(String::new());
            } else {
                out.push(line.to_string());
            }
        } else {
            out.push(line.to_string());
        }
    }
    out
}

struct Table {
    header: Vec<String>,
    divider: (usize, Vec<String>),
    body: Vec<(usize, Vec<String>)>,
}

fn parse_tables(lines: &[String], fname: &str, problems: &mut Vec<String>) -> Vec<Table> {
    let parsed: Vec<Vec<String>> = lines.iter().map(|l| cells(l)).collect();
    let mut result = Vec::new();
    let mut index = 0;
    while index < lines.len() {
        let row = &parsed[index];
        if !row.is_empty()
            && !separator(row)
            && index + 1 < lines.len()
            && separator(&parsed[index + 1])
        {
            let header = row.clone();
            let divider = (index + 2, parsed[index + 1].clone());
            index += 2;
            let mut body = Vec::new();
            while index < lines.len() && !parsed[index].is_empty() {
                body.push((index + 1, parsed[index].clone()));
                index += 1;
            }
            result.push(Table {
                header,
                divider,
                body,
            });
        } else {
            if !row.is_empty()
                && lines[index].trim_start().starts_with('|')
                && id_re().is_match(&row[0])
            {
                if let Some(m) = id_re().find(&row[0]) {
                    if m.start() == 0 && m.end() == row[0].len() {
                        problems.push(format!(
                            "{fname}:{}: {} row is outside a table",
                            index + 1,
                            row[0]
                        ));
                    }
                }
            }
            index += 1;
        }
    }
    result
}

fn ids_in(text: &str) -> BTreeSet<String> {
    id_re()
        .find_iter(text)
        .map(|m| m.as_str().to_string())
        .collect()
}

fn is_full_id(s: &str) -> Option<&str> {
    let caps = id_re().captures(s)?;
    let full = caps.get(0)?;
    if full.start() == 0 && full.end() == s.len() {
        Some(caps.get(1)?.as_str())
    } else {
        None
    }
}

pub fn check_trace(root: &Path) -> Result<String, Vec<String>> {
    let docs_dir = root.join("docs").join("agent");
    let mut md_files: Vec<_> = match std::fs::read_dir(&docs_dir) {
        Ok(entries) => entries
            .filter_map(|e| e.ok())
            .map(|e| e.path())
            .filter(|p| p.extension().and_then(|s| s.to_str()) == Some("md"))
            .collect(),
        Err(e) => return Err(vec![format!("cannot read {}: {e}", docs_dir.display())]),
    };
    md_files.sort_by(|a, b| a.file_name().cmp(&b.file_name()));

    let mut texts: IndexMap<String, String> = IndexMap::new();
    for path in md_files {
        let name = path.file_name().unwrap().to_string_lossy().into_owned();
        let text = std::fs::read_to_string(&path)
            .map_err(|e| vec![format!("cannot read {}: {e}", path.display())])?;
        texts.insert(name, text);
    }
    let claude_md = root.join("CLAUDE.md");
    if claude_md.exists() {
        let text = std::fs::read_to_string(&claude_md)
            .map_err(|e| vec![format!("cannot read {}: {e}", claude_md.display())])?;
        texts.insert("CLAUDE.md".to_string(), text);
    }

    let mut problems: Vec<String> = Vec::new();
    let mut visible_lines: IndexMap<String, Vec<String>> = IndexMap::new();
    let mut document_tables: IndexMap<String, Vec<Table>> = IndexMap::new();
    for (fname, text) in &texts {
        let lines = unfenced_lines(text);
        let tbls = parse_tables(&lines, fname, &mut problems);
        visible_lines.insert(fname.clone(), lines);
        document_tables.insert(fname.clone(), tbls);
    }

    // R1
    for (fname, file_tables) in &document_tables {
        if fname == "07_Evidence_Log.md" || fname == "CLAUDE.md" {
            continue;
        }
        for table in file_tables {
            for (line, row) in std::iter::once(&table.divider).chain(table.body.iter()) {
                if row.len() != table.header.len() {
                    problems.push(format!(
                        "{fname}:{line}: table row has {} cells, expected {}",
                        row.len(),
                        table.header.len()
                    ));
                }
            }
        }
    }

    // 1. definitions
    let mut defined: IndexMap<String, Vec<String>> = IndexMap::new();
    let mut evidence_related: HashMap<String, BTreeSet<String>> = HashMap::new();
    for &(prefix, files) in HOME {
        for &fname in files {
            if !texts.contains_key(fname) {
                problems.push(format!("missing file {fname}"));
                continue;
            }
            for table in &document_tables[fname] {
                let related_idx = table.header.iter().position(|h| h == "Related");
                for (_, row) in &table.body {
                    let identifier = &row[0];
                    if is_full_id(identifier) == Some(prefix) {
                        if defined.contains_key(identifier) {
                            problems.push(format!("{identifier} defined twice in {fname}"));
                        }
                        defined.insert(identifier.clone(), row.clone());
                        if prefix == "EV" {
                            if let Some(idx) = related_idx {
                                if idx < row.len() {
                                    evidence_related.insert(identifier.clone(), ids_in(&row[idx]));
                                }
                            }
                        }
                    }
                }
            }
        }
    }

    // 2. references
    for (fname, text) in &texts {
        for r in ids_in(text) {
            if !defined.contains_key(&r) {
                problems.push(format!("{fname}: reference to undefined {r}"));
            }
        }
    }

    // 3 and 5. traceability table B and AC usage
    let trace_file = "05_Traceability.md";
    let trace_tables = document_tables
        .get(trace_file)
        .map(|v| v.as_slice())
        .unwrap_or(&[]);
    let part_b = visible_lines
        .get(trace_file)
        .and_then(|lines| lines.iter().position(|l| l.starts_with("## B.")))
        .map(|idx| idx + 1);
    let mut b_rows: HashMap<String, Vec<String>> = HashMap::new();
    if let Some(pb_line) = part_b {
        for table in trace_tables {
            for (line, row) in &table.body {
                if *line > pb_line && row[0].starts_with("NFR-") {
                    b_rows.insert(row[0].clone(), row.clone());
                }
            }
        }
    }
    for nfr in defined.keys().filter(|k| k.starts_with("NFR-")) {
        if !b_rows.contains_key(nfr) {
            problems.push(format!("{nfr} has no row in traceability table B"));
        }
    }
    for (ac, r) in defined.iter().filter(|(k, _)| k.starts_with("AC-")) {
        if let Some(last) = r.last() {
            for nfr in ids_in(last) {
                if let Some(b_row) = b_rows.get(&nfr) {
                    if b_row.len() > 1 && !ids_in(&b_row[1]).contains(ac) {
                        problems.push(format!(
                            "{ac} cites {nfr}, but table B row {nfr} does not list {ac}"
                        ));
                    }
                }
            }
        }
    }

    // 4. backlog
    let done: HashSet<String> = defined
        .iter()
        .filter(|(pb, r)| pb.starts_with("PB-") && r.len() > 4 && r[4] == "done")
        .map(|(pb, _)| pb.clone())
        .collect();
    let mut order: Vec<String> = Vec::new();
    let mut used_acs: HashSet<String> = HashSet::new();
    for (pb, r) in defined.iter().filter(|(k, _)| k.starts_with("PB-")) {
        order.push(pb.clone());
        if r.len() < 7 {
            problems.push(format!("{pb}: row has too few columns"));
            continue;
        }
        let epic = &r[1];
        let est = &r[3];
        let status = &r[4];
        let acs = &r[5];
        let deps = &r[6];
        if !matches!(
            status.as_str(),
            "todo" | "doing" | "done" | "blocked" | "outline" | "retired"
        ) {
            problems.push(format!("{pb}: invalid status '{status}'"));
        }
        if status != "retired" {
            let est_ok = !est.is_empty()
                && est.bytes().all(|b| b.is_ascii_digit())
                && matches!(est.parse::<u32>(), Ok(1..=4));
            if !est_ok {
                problems.push(format!("{pb}: estimate '{est}' is not 1-4 h"));
            }
            if ids_in(acs).is_empty() {
                problems.push(format!("{pb}: no AC"));
            }
            if !epic.starts_with("EP-") {
                problems.push(format!("{pb}: no epic"));
            }
        }
        if done.contains(pb) {
            let actual_ok = r.len() >= 8
                && number_re().is_match(&r[7])
                && matches!(r[7].parse::<f64>(), Ok(v) if v.is_finite() && v >= 0.0);
            if !actual_ok {
                problems.push(format!(
                    "{pb}: done item requires a numeric Actual that is finite and non-negative"
                ));
            }
        }
        for ac in ids_in(acs) {
            used_acs.insert(ac);
        }
        if deps != "—" && !deps_re().is_match(deps) {
            problems.push(format!(
                "{pb}: invalid Depends-on '{deps}'; expected — or comma-separated PB-NN IDs"
            ));
            continue;
        }
        let earlier = &order[..order.len() - 1];
        for dep in ids_in(deps) {
            if !earlier.iter().any(|p| p == &dep) {
                problems.push(format!(
                    "{pb}: depends on {dep}, which is not an earlier backlog item"
                ));
            }
            if done.contains(pb) && !done.contains(&dep) {
                problems.push(format!(
                    "{pb}: done item depends on {dep}, which is not done"
                ));
            }
        }
    }
    for ac in defined.keys().filter(|k| k.starts_with("AC-")) {
        if !used_acs.contains(ac) {
            problems.push(format!("{ac} is not used by any backlog item"));
        }
    }

    // R2 and R4
    let mut traced: HashSet<String> = HashSet::new();
    for table in trace_tables {
        let evidence_index = table
            .header
            .iter()
            .position(|h| h == "Evidence")
            .unwrap_or(table.header.len());
        for (line, row) in &table.body {
            for column in ["AC", "PB"] {
                let col_idx = match table.header.iter().position(|h| h == column) {
                    Some(i) if i < row.len() => i,
                    _ => continue,
                };
                let prefix = format!("{column}-");
                let refs: BTreeSet<String> = ids_in(&row[col_idx])
                    .into_iter()
                    .filter(|r| r.starts_with(&prefix))
                    .collect();
                for r in &refs {
                    traced.insert(r.clone());
                }
                if column == "PB" {
                    let done_refs: Vec<String> =
                        refs.iter().filter(|r| done.contains(*r)).cloned().collect();
                    if !done_refs.is_empty() {
                        let evidence = if evidence_index < row.len() {
                            ids_in(&row[evidence_index])
                        } else {
                            BTreeSet::new()
                        };
                        for pb in done_refs {
                            let ok = evidence.iter().any(|ev| {
                                evidence_related
                                    .get(ev)
                                    .is_some_and(|set| set.contains(&pb))
                            });
                            if !ok {
                                problems.push(format!(
                                    "{trace_file}:{line}: missing Evidence for {pb} (requires a defined EV whose Related column lists {pb})"
                                ));
                            }
                        }
                    }
                }
            }
        }
    }
    for (item, row) in &defined {
        if (item.starts_with("AC-")
            || (item.starts_with("PB-") && row.len() > 4 && row[4] != "retired"))
            && !traced.contains(item)
        {
            problems.push(format!("{item} is missing from 05_Traceability.md"));
        }
    }

    if !problems.is_empty() {
        return Err(problems);
    }

    let count = |prefix: &str| defined.keys().filter(|k| k.starts_with(prefix)).count();
    Ok(format!(
        "OK ({} NFR, {} AC, {} PB, {} EV, {} OQ)",
        count("NFR-"),
        count("AC-"),
        order.len(),
        count("EV-"),
        count("OQ-")
    ))
}
