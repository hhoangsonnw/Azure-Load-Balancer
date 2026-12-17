use cloudadapt::check_trace::check_trace;
use cloudadapt::root::find_repo_root;
use std::fs;
use std::path::PathBuf;
use tempfile::TempDir;

const TRACE_HEADER: &str = "| Source | Claim or question | AC | PB | Experiment | Evidence |";
const DELIVERY_ROW: &str =
    "| Delivery | Estimates reviewed after P1.1 | AC-12 | PB-12 | — | EV-42 |";

struct Fixture {
    _tmp: TempDir,
    root: PathBuf,
}

impl Fixture {
    fn new() -> Self {
        let src_root = find_repo_root();
        let tmp = TempDir::new().unwrap();
        let root = tmp.path().to_path_buf();
        let dst_docs = root.join("docs").join("agent");
        fs::create_dir_all(&dst_docs).unwrap();
        for entry in fs::read_dir(src_root.join("docs").join("agent")).unwrap() {
            let entry = entry.unwrap();
            let path = entry.path();
            if path.is_file() {
                fs::copy(&path, dst_docs.join(path.file_name().unwrap())).unwrap();
            }
        }
        fs::copy(src_root.join("CLAUDE.md"), root.join("CLAUDE.md")).unwrap();
        Self { _tmp: tmp, root }
    }

    fn docs(&self, name: &str) -> PathBuf {
        self.root.join("docs").join("agent").join(name)
    }

    fn assert_rejected(&self, filename: &str, old: &str, new: &str, expected: &str) {
        let path = self.docs(filename);
        let text = fs::read_to_string(&path).unwrap();
        assert_eq!(text.matches(old).count(), 1, "old={old:?} in {filename}");
        fs::write(&path, text.replacen(old, new, 1)).unwrap();
        let err = check_trace(&self.root).expect_err("expected failure");
        let joined = err.join("\n");
        assert!(
            joined.contains(expected),
            "expected {expected:?} in:\n{joined}"
        );
    }
}

#[test]
fn test_current_docs() {
    let f = Fixture::new();
    let msg = check_trace(&f.root).expect("current docs should pass");
    assert!(msg.starts_with("OK ("), "{msg}");
}

#[test]
fn test_r1_unescaped_pipe_adds_a_cell() {
    let f = Fixture::new();
    f.assert_rejected(
        "03_Acceptance_Criteria.md",
        r"\|TestWorkloadIgnoresRequestControls",
        "|TestWorkloadIgnoresRequestControls",
        "table row has 5 cells, expected 4",
    );
}

#[test]
fn test_r1_checks_rows_without_outer_pipes() {
    let f = Fixture::new();
    f.assert_rejected(
        "05_Traceability.md",
        "| Delivery | Estimates reviewed after P1.1 | AC-12 | PB-12 | — | EV-42 |",
        "Delivery | AC-12 | PB-12 | — | EV-42",
        "table row has 5 cells, expected 6",
    );
}

#[test]
fn test_r2_requires_an_ac_in_trace() {
    let f = Fixture::new();
    f.assert_rejected(
        "05_Traceability.md",
        "| AC-12 | PB-12 |",
        "| — | PB-12 |",
        "AC-12 is missing from 05_Traceability.md",
    );
}

#[test]
fn test_r2_requires_a_nonretired_pb_in_trace() {
    let f = Fixture::new();
    f.assert_rejected(
        "05_Traceability.md",
        "| AC-12 | PB-12 |",
        "| AC-12 | — |",
        "PB-12 is missing from 05_Traceability.md",
    );
}

#[test]
fn test_r3_requires_numeric_actual() {
    let f = Fixture::new();
    f.assert_rejected(
        "04_Product_Backlog.md",
        "| done | AC-01 | — | 0.5 |",
        "| done | AC-01 | — | unknown |",
        "PB-01: done item requires a numeric Actual",
    );
}

#[test]
fn test_r3_requires_done_dependencies() {
    let f = Fixture::new();
    f.assert_rejected(
        "04_Product_Backlog.md",
        "| done | AC-01 | — | 0.5 |",
        "| todo | AC-01 | — | 0.5 |",
        "PB-02: done item depends on PB-01, which is not done",
    );
}

#[test]
fn test_r4_requires_evidence_for_done_pb() {
    let f = Fixture::new();
    f.assert_rejected(
        "05_Traceability.md",
        "| PB-12 | — | EV-42 |",
        "| PB-12 | — | |",
        "missing Evidence for PB-12",
    );
}

#[test]
fn test_blank_line_splits_table_and_leaves_orphan_id() {
    let f = Fixture::new();
    f.assert_rejected(
        "04_Product_Backlog.md",
        "\n| PB-02 | EP-01",
        "\n\n| PB-02 | EP-01",
        "PB-02 row is outside a table",
    );
}

#[test]
fn test_orphan_row_cannot_define_id() {
    let f = Fixture::new();
    f.assert_rejected(
        "04_Product_Backlog.md",
        "\n| PB-02 | EP-01",
        "\n\n| PB-02 | EP-01",
        "reference to undefined PB-02",
    );
}

#[test]
fn test_fenced_table_cannot_supply_coverage() {
    let f = Fixture::new();
    f.assert_rejected(
        "05_Traceability.md",
        DELIVERY_ROW,
        &format!(
            "````markdown\n{TRACE_HEADER}\n|---|---|---|---|---|---|\n```\n{DELIVERY_ROW}\n````"
        ),
        "PB-12 is missing from 05_Traceability.md",
    );
}

#[test]
fn test_fenced_table_cannot_define_evidence() {
    let f = Fixture::new();
    let ev_path = f.docs("07_Evidence_Log.md");
    let text = fs::read_to_string(&ev_path).unwrap();
    let row = text
        .lines()
        .find(|l| l.starts_with("| EV-42 | 2026"))
        .unwrap()
        .to_string();
    f.assert_rejected(
        "07_Evidence_Log.md",
        &row,
        &format!(
            "~~~markdown\n| ID | Date | Type | Related | Entry | Source / command |\n\
             |---|---|---|---|---|---|\n{row}\n~~~\n"
        ),
        "reference to undefined EV-42",
    );
}

#[test]
fn test_tbd_is_not_evidence() {
    let f = Fixture::new();
    f.assert_rejected(
        "05_Traceability.md",
        DELIVERY_ROW,
        &DELIVERY_ROW.replace("EV-42", "TBD"),
        "missing Evidence for PB-12",
    );
}

#[test]
fn test_notes_do_not_fill_empty_evidence() {
    let f = Fixture::new();
    let header_with_notes = format!("{TRACE_HEADER} Notes |");
    let row_with_notes = format!("{} EV-42 |", DELIVERY_ROW.replace("EV-42", ""));
    f.assert_rejected(
        "05_Traceability.md",
        DELIVERY_ROW,
        &format!("\n{header_with_notes}\n|---|---|---|---|---|---|---|\n{row_with_notes}"),
        "missing Evidence for PB-12",
    );
}

#[test]
fn test_shared_row_requires_evidence_for_each_done_pb() {
    let f = Fixture::new();
    f.assert_rejected(
        "05_Traceability.md",
        DELIVERY_ROW,
        &DELIVERY_ROW.replace("PB-12", "PB-11, PB-12"),
        "missing Evidence for PB-11",
    );
}

#[test]
fn test_depends_on_requires_two_digit_pb_ids() {
    let f = Fixture::new();
    f.assert_rejected(
        "04_Product_Backlog.md",
        "| done | AC-02 | PB-01 |",
        "| done | AC-02 | PB-1 |",
        "PB-02: invalid Depends-on 'PB-1'",
    );
}

#[test]
fn test_depends_on_rejects_prose_around_valid_id() {
    let f = Fixture::new();
    f.assert_rejected(
        "04_Product_Backlog.md",
        "| done | AC-02 | PB-01 |",
        "| done | AC-02 | after PB-01 |",
        "PB-02: invalid Depends-on 'after PB-01'",
    );
}

#[test]
fn test_actual_cannot_be_negative() {
    let f = Fixture::new();
    f.assert_rejected(
        "04_Product_Backlog.md",
        "| done | AC-01 | — | 0.5 |",
        "| done | AC-01 | — | -0.5 |",
        "PB-01: done item requires a numeric Actual that is finite and non-negative",
    );
}

#[test]
fn test_actual_must_be_finite() {
    let f = Fixture::new();
    f.assert_rejected(
        "04_Product_Backlog.md",
        "| done | AC-01 | — | 0.5 |",
        "| done | AC-01 | — | 1e999 |",
        "PB-01: done item requires a numeric Actual that is finite and non-negative",
    );
}
