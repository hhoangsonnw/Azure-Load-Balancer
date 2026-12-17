use cloudadapt::runs::{read_runs, FieldValue, Missing};
use rust_decimal::Decimal;
use std::str::FromStr;
use tempfile::TempDir;

#[test]
fn missing_tokens_and_measured_values() {
    let dir = TempDir::new().unwrap();
    let path = dir.path().join("runs.csv");
    std::fs::write(
        &path,
        "run_id,attempts,dropped,p50_ms,p95_ms,invalid_reason\n\
         first,10,0,0,unavailable,not_applicable\n\
         second,unavailable,1,0.125,1.23456789,\"code 99; stopped worker\"\n",
    )
    .unwrap();

    let rows = read_runs(&path).unwrap();
    assert_eq!(rows.len(), 2);
    let first = &rows[0];
    let second = &rows[1];

    assert_eq!(first["dropped"], FieldValue::Int(0));
    assert_eq!(first["p50_ms"], FieldValue::Dec(Decimal::from(0)));
    assert_eq!(first["p95_ms"], FieldValue::Missing(Missing::Unavailable));
    assert_eq!(
        first["invalid_reason"],
        FieldValue::Missing(Missing::NotApplicable)
    );
    assert_eq!(
        second["attempts"],
        FieldValue::Missing(Missing::Unavailable)
    );
    assert_eq!(
        second["p95_ms"],
        FieldValue::Dec(Decimal::from_str("1.23456789").unwrap())
    );
    assert_eq!(
        second["invalid_reason"],
        FieldValue::Str("code 99; stopped worker".to_string())
    );
}

#[test]
fn empty_and_missing_fields() {
    let dir = TempDir::new().unwrap();
    let path = dir.path().join("runs.csv");
    for data in ["first,\n", "first\n", "first,0,extra\n"] {
        std::fs::write(&path, format!("run_id,dropped\n{data}")).unwrap();
        let err = read_runs(&path).unwrap_err();
        assert!(
            err.to_string().contains("line 2"),
            "expected 'line 2' in error {err:?} for {data:?}"
        );
    }
}
