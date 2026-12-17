use cloudadapt::config_hash::config_hash;
use cloudadapt::pyrand::{round_half_even_3, PyRandom};
use cloudadapt::root::find_repo_root;
use cloudadapt::shlex_util::{join, quote, split};
use cloudadapt::time_util::{parse_iso8601_order, parse_rfc3339, parse_rfc3339_ns_fast};

#[test]
fn pyrand_string_shuffles_match_cpython() {
    let cases = [
        (
            "pb25-1-3100",
            ["lrt", "rr", "lr", "p2c", "wrr", "lrt-decay", "halb"],
        ),
        (
            "pb26-e03-1",
            ["lrt", "halb", "wrr", "p2c", "lr", "rr", "lrt-decay"],
        ),
        (
            "pb27-1",
            ["lrt-decay", "halb", "lrt", "wrr", "p2c", "rr", "lr"],
        ),
        (
            "101:pf1",
            ["lrt-decay", "rr", "p2c", "lrt", "wrr", "lr", "halb"],
        ),
        (
            "201:pf6",
            ["lrt", "halb", "rr", "lrt-decay", "wrr", "lr", "p2c"],
        ),
    ];
    for (seed, expected) in cases {
        let mut p = vec!["rr", "wrr", "lr", "lrt", "p2c", "halb", "lrt-decay"];
        PyRandom::from_str(seed).shuffle(&mut p);
        assert_eq!(p, expected, "shuffle mismatch for seed {seed}");
    }
}

#[test]
fn pyrand_fault_parameters_match_cpython() {
    let cases = [
        (101u64, 1.162, 1.948),
        (201, 0.134, 3.256),
        (205, 0.869, 7.245),
        (301, 0.797, 7.994),
        (401, 0.995, 4.277),
        (501, 1.279, 6.287),
    ];
    for (seed, exp_o, exp_u) in cases {
        let mut r = PyRandom::from_u64(seed);
        let o = round_half_even_3(r.uniform(0.0, 2.0));
        let u = round_half_even_3(r.uniform(0.0, 10.0));
        assert_eq!((o, u), (exp_o, exp_u), "seed {seed}");
    }
}

#[test]
fn config_hash_matches_go_runrecord() {
    let root = find_repo_root();
    let cases = [
        (
            "config/proxy.compose.json",
            "config/worker.json",
            "a4e356ffcbba43dc4f2916f3b921494ea149d84b7a1cb5a70883a9630b4ea3f7",
        ),
        (
            "config/frozen/proxy-lrt-decay.json",
            "config/worker.json",
            "35a64a4a8d2e56c9d54977c3769cf3463368c01b13841c2cd38e8ca5d1b981f3",
        ),
        (
            "config/frozen/proxy-weak-a.json",
            "config/worker.json",
            "0779810b75b1760fb4428a6e680192f24835563e0d2673975b1e328f8d97f7e3",
        ),
    ];
    for (proxy, worker, expected) in cases {
        let got = config_hash(&root, proxy, worker).expect("config_hash");
        assert_eq!(got, expected, "mismatch for {proxy} + {worker}");
    }
}

#[test]
fn shlex_roundtrip() {
    assert_eq!(quote(""), "''");
    assert_eq!(quote("simple/path.sh"), "simple/path.sh");
    assert_eq!(quote("a b'c"), "'a b'\"'\"'c'");
    let joined = join(["env", "SCENARIO=pb51-pf4", "a b'c"]);
    assert_eq!(
        split(&joined).unwrap(),
        vec!["env", "SCENARIO=pb51-pf4", "a b'c"]
    );
}

#[test]
fn time_parsing() {
    let t1 = parse_rfc3339("2026-01-01T00:00:25.100Z").unwrap();
    let t2 = parse_rfc3339("2026-01-01T00:00:25.1Z").unwrap();
    assert_eq!(t1, t2);
    let t3 = parse_rfc3339("2026-01-01T01:00:25.1+01:00").unwrap();
    assert_eq!(t1, t3);
    assert!(parse_rfc3339("bad").is_err());
    assert!(parse_rfc3339_ns_fast("2026-01-01T00:00:25.100Z").is_ok());

    let o1 = parse_iso8601_order("2026-12-16T10:00:00Z").unwrap();
    let o2 = parse_iso8601_order("2026-12-16T12:00:00+02:00").unwrap();
    assert_eq!(o1, o2);
}
