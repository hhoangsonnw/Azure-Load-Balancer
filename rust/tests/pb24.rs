use cloudadapt::pb24::{
    amend_values, climb_names, dec_to_f64, duration, fixed_stage, needs_saturation_decision,
    nonneg_decimal, prefix_overrides, round_half_up, saturation_options, validate_identifier,
    values, ClimbProgress, Records,
};
use cloudadapt::root::find_repo_root;
use rust_decimal::Decimal;
use std::collections::HashMap;
use std::str::FromStr;

#[test]
fn identifier_and_rounding() {
    assert_eq!(validate_identifier("pb24-r1").unwrap(), "pb24-r1");
    assert!(validate_identifier("PB24").is_err());
    assert!(validate_identifier("-bad").is_err());
    assert_eq!(
        round_half_up(Decimal::from_str("2.5").unwrap(), "1").unwrap(),
        Decimal::from(3)
    );
    assert_eq!(
        round_half_up(Decimal::from_str("1.45").unwrap(), "0.1").unwrap(),
        Decimal::from_str("1.5").unwrap()
    );
    assert_eq!(
        round_half_up(Decimal::from(2945), "1E+1").unwrap(),
        Decimal::from(2950)
    );
    assert_eq!(
        nonneg_decimal("0.5").unwrap(),
        Decimal::from_str("0.5").unwrap()
    );
    assert!(nonneg_decimal("-1").is_err());
    assert!((dec_to_f64(Decimal::from_str("1.25").unwrap()) - 1.25).abs() < 1e-12);
}

#[test]
fn duration_and_climb_progress() {
    assert_eq!(duration(20), 530);
    assert_eq!(duration(100), 110);
    assert_eq!(duration(4000), 60);

    let mut p = ClimbProgress::default();
    assert_eq!(p.rate, 100);
    p.advance(true);
    assert_eq!((p.sustainable, p.rate), (100, 1100));
    p.advance(false);
    assert_eq!((p.sustainable, p.coarse_failure, p.rate), (100, 1100, 200));
    p.advance(true);
    assert_eq!((p.sustainable, p.rate), (200, 300));
    p.advance(false);
    assert_eq!(p.rate, 0);

    let mut lin = ClimbProgress {
        rate: 1100,
        linear: true,
        ..Default::default()
    };
    lin.advance(true);
    assert_eq!((lin.sustainable, lin.rate), (1100, 1200));
    lin.advance(false);
    assert_eq!((lin.sustainable, lin.rate), (1100, 0));
}

#[test]
fn fixed_stage_and_options() {
    let lrt = fixed_stage("lrt", "demo", Some("1000"), "idle");
    assert_eq!(lrt.len(), 15);
    let names = climb_names("pb24", &["knee=pb24-retry".to_string()]).unwrap();
    assert_eq!(names["knee"], "pb24-retry-knee");
    assert!(prefix_overrides(&["bad=x".to_string()], &["idle"], "stage").is_err());
    let sat = saturation_options(&["pb24-knee=saturated".to_string()]).unwrap();
    assert_eq!(sat["pb24-knee"], "saturated");
    assert!(saturation_options(&["x=maybe".to_string()]).is_err());
}

#[test]
fn values_on_archived_pb24_campaign() {
    let root = find_repo_root();
    if !root.join("results/pilot/pb24-idle").is_dir() {
        return;
    }
    let mut records = Records::new(root);
    let sp: HashMap<String, String> = [("lrt".to_string(), "pb24r1000".to_string())]
        .into_iter()
        .collect();
    let res = values(&mut records, "pb24", &HashMap::new(), None, None, Some(&sp)).unwrap();
    assert_eq!(res["concurrent_capacity"]["units"], 7);
    assert_eq!(res["ignore_request_class"]["capacity_units"], 16);
    assert_eq!(res["cost_units"]["light"]["units"], 1);
    assert_eq!(res["cost_units"]["cpu"]["units"], 14);
    assert_eq!(res["cost_units"]["io"]["units"], 1);
    assert_eq!(res["e05"]["offered_rps"], 2940);
    assert_eq!(res["lrt"]["factor"], 0.1);

    let _ = needs_saturation_decision;
    let _ = amend_values;
}
