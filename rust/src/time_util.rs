use rust_decimal::Decimal;
use std::cmp::Ordering;
use std::str::FromStr;

#[derive(Clone, Debug, Eq, PartialEq)]
pub enum ExactTime {
    Ns(i128),
    Exact(Decimal),
}

impl ExactTime {
    pub fn add_seconds(&self, secs: i64) -> Self {
        match self {
            ExactTime::Ns(ns) => ExactTime::Ns(*ns + (secs as i128) * 1_000_000_000),
            ExactTime::Exact(d) => ExactTime::Exact(*d + Decimal::from(secs)),
        }
    }

    pub fn to_decimal(&self) -> Decimal {
        match self {
            ExactTime::Ns(ns) => {
                let sign = if *ns < 0 { -1i128 } else { 1i128 };
                let abs = ns.unsigned_abs();
                let secs = abs / 1_000_000_000;
                let rem = abs % 1_000_000_000;
                let mut d = Decimal::from_i128_with_scale(sign * (secs as i128), 0);
                if rem > 0 {
                    d += Decimal::from_i128_with_scale(sign * (rem as i128), 9);
                }
                d
            }
            ExactTime::Exact(d) => *d,
        }
    }

    pub fn sub_f64_seconds(&self, other: &Self) -> f64 {
        match (self, other) {
            (ExactTime::Ns(a), ExactTime::Ns(b)) => (*a - *b) as f64 / 1_000_000_000.0,
            _ => {
                use std::str::FromStr as _;
                let diff = self.to_decimal() - other.to_decimal();
                f64::from_str(&diff.to_string()).unwrap_or(0.0)
            }
        }
    }

    pub fn sub_seconds_decimal(&self, other: &Self) -> Decimal {
        match (self, other) {
            (ExactTime::Ns(a), ExactTime::Ns(b)) => Decimal::from_i128_with_scale(*a - *b, 9),
            _ => self.to_decimal() - other.to_decimal(),
        }
    }
}

impl Ord for ExactTime {
    fn cmp(&self, other: &Self) -> Ordering {
        match (self, other) {
            (ExactTime::Ns(a), ExactTime::Ns(b)) => a.cmp(b),
            _ => self.to_decimal().cmp(&other.to_decimal()),
        }
    }
}

impl PartialOrd for ExactTime {
    fn partial_cmp(&self, other: &Self) -> Option<Ordering> {
        Some(self.cmp(other))
    }
}

#[inline]
fn parse_2_digits(b: &[u8]) -> Option<u32> {
    if b.len() < 2 || !b[0].is_ascii_digit() || !b[1].is_ascii_digit() {
        return None;
    }
    Some(((b[0] - b'0') as u32) * 10 + (b[1] - b'0') as u32)
}

#[inline]
fn parse_4_digits(b: &[u8]) -> Option<i32> {
    if b.len() < 4 || !b[..4].iter().all(|c| c.is_ascii_digit()) {
        return None;
    }
    Some(
        ((b[0] - b'0') as i32) * 1000
            + ((b[1] - b'0') as i32) * 100
            + ((b[2] - b'0') as i32) * 10
            + (b[3] - b'0') as i32,
    )
}

#[inline]
fn is_leap(y: i32) -> bool {
    (y % 4 == 0 && y % 100 != 0) || (y % 400 == 0)
}

#[inline]
fn days_in_month(y: i32, m: u32) -> Option<u32> {
    Some(match m {
        1 | 3 | 5 | 7 | 8 | 10 | 12 => 31,
        4 | 6 | 9 | 11 => 30,
        2 => {
            if is_leap(y) {
                29
            } else {
                28
            }
        }
        _ => return None,
    })
}

/// Howard Hinnant's civil-from-days inverse: days since 1970-01-01.
#[inline]
fn days_from_civil(y: i32, m: u32, d: u32) -> i64 {
    let y = y as i64 - if m <= 2 { 1 } else { 0 };
    let era = y.div_euclid(400);
    let yoe = y.rem_euclid(400);
    let m_adj = m as i64 + if m > 2 { -3 } else { 9 };
    let doy = (153 * m_adj + 2) / 5 + d as i64 - 1;
    let doe = yoe * 365 + yoe / 4 - yoe / 100 + doy;
    era * 146_097 + doe - 719_468
}

/// Parse RFC3339 timestamp matching pb50.parse_time:
/// `(.*T\d\d:\d\d:\d\d)(?:\.(\d+))?(Z|[+-]\d\d:\d\d)`
pub fn parse_rfc3339(value: &str) -> Result<ExactTime, String> {
    let bytes = value.as_bytes();
    // Minimum length: YYYY-MM-DDTHH:MM:SSZ = 20
    if bytes.len() < 20 {
        return Err(format!("invalid RFC3339 event time: {value}"));
    }
    let y = parse_4_digits(&bytes[0..4])
        .ok_or_else(|| format!("invalid RFC3339 event time: {value}"))?;
    if bytes[4] != b'-' {
        return Err(format!("invalid RFC3339 event time: {value}"));
    }
    let m = parse_2_digits(&bytes[5..7])
        .ok_or_else(|| format!("invalid RFC3339 event time: {value}"))?;
    if bytes[7] != b'-' {
        return Err(format!("invalid RFC3339 event time: {value}"));
    }
    let d = parse_2_digits(&bytes[8..10])
        .ok_or_else(|| format!("invalid RFC3339 event time: {value}"))?;
    let max_d =
        days_in_month(y, m).ok_or_else(|| format!("invalid RFC3339 event time: {value}"))?;
    if d < 1 || d > max_d || bytes[10] != b'T' {
        return Err(format!("invalid RFC3339 event time: {value}"));
    }
    let hh = parse_2_digits(&bytes[11..13])
        .ok_or_else(|| format!("invalid RFC3339 event time: {value}"))?;
    if bytes[13] != b':' {
        return Err(format!("invalid RFC3339 event time: {value}"));
    }
    let mm = parse_2_digits(&bytes[14..16])
        .ok_or_else(|| format!("invalid RFC3339 event time: {value}"))?;
    if bytes[16] != b':' {
        return Err(format!("invalid RFC3339 event time: {value}"));
    }
    let ss = parse_2_digits(&bytes[17..19])
        .ok_or_else(|| format!("invalid RFC3339 event time: {value}"))?;
    if hh >= 24 || mm >= 60 || ss >= 60 {
        return Err(format!("invalid RFC3339 event time: {value}"));
    }

    let mut pos = 19;
    let mut frac_slice: &[u8] = b"";
    if pos < bytes.len() && bytes[pos] == b'.' {
        pos += 1;
        let start = pos;
        while pos < bytes.len() && bytes[pos].is_ascii_digit() {
            pos += 1;
        }
        if pos == start {
            return Err(format!("invalid RFC3339 event time: {value}"));
        }
        frac_slice = &bytes[start..pos];
    }

    let tz_slice = &bytes[pos..];
    let offset_secs: i64 = if tz_slice == b"Z" {
        0
    } else if tz_slice.len() == 6
        && (tz_slice[0] == b'+' || tz_slice[0] == b'-')
        && tz_slice[3] == b':'
    {
        let oh = parse_2_digits(&tz_slice[1..3])
            .ok_or_else(|| format!("invalid RFC3339 event time: {value}"))?;
        let om = parse_2_digits(&tz_slice[4..6])
            .ok_or_else(|| format!("invalid RFC3339 event time: {value}"))?;
        if oh >= 24 || om >= 60 {
            return Err(format!("invalid RFC3339 event time: {value}"));
        }
        let secs = (oh as i64) * 3600 + (om as i64) * 60;
        if tz_slice[0] == b'-' {
            -secs
        } else {
            secs
        }
    } else {
        return Err(format!("invalid RFC3339 event time: {value}"));
    };

    let days = days_from_civil(y, m, d);
    let unix_secs =
        days * 86_400 + (hh as i64) * 3600 + (mm as i64) * 60 + (ss as i64) - offset_secs;

    if frac_slice.len() <= 9 {
        let mut nanos: i128 = 0;
        for &b in frac_slice {
            nanos = nanos * 10 + (b - b'0') as i128;
        }
        for _ in frac_slice.len()..9 {
            nanos *= 10;
        }
        Ok(ExactTime::Ns((unix_secs as i128) * 1_000_000_000 + nanos))
    } else {
        let frac_str = std::str::from_utf8(frac_slice).unwrap();
        let frac = Decimal::from_str(&format!("0.{frac_str}"))
            .map_err(|_| format!("invalid RFC3339 event time: {value}"))?;
        Ok(ExactTime::Exact(Decimal::from(unix_secs) + frac))
    }
}

/// Fast zero-alloc RFC3339 parser returning Unix nanoseconds (`i128`) directly.
/// Falls back to None only when fractional seconds exceed 9 digits or invalid.
#[inline]
pub fn parse_rfc3339_ns_fast(value: &str) -> Result<i128, String> {
    match parse_rfc3339(value)? {
        ExactTime::Ns(ns) => Ok(ns),
        ExactTime::Exact(d) => {
            use std::str::FromStr as _;
            let scaled = (d * Decimal::from(1_000_000_000i64)).trunc();
            i128::from_str(&scaled.to_string()).map_err(|e| e.to_string())
        }
    }
}

#[derive(Clone, Debug, Eq, PartialEq)]
pub struct IsoTimestamp {
    pub unix_ns: i128,
    pub aware: bool,
}

/// Match Python 3.11+ `datetime.fromisoformat` for `check_order`.
pub fn parse_iso8601_order(value: &str) -> Result<IsoTimestamp, String> {
    let bytes = value.as_bytes();
    if bytes.len() < 10 {
        return Err(format!("not ISO-8601: {value}"));
    }
    let y = parse_4_digits(&bytes[0..4]).ok_or_else(|| format!("not ISO-8601: {value}"))?;
    if bytes[4] != b'-' {
        return Err(format!("not ISO-8601: {value}"));
    }
    let m = parse_2_digits(&bytes[5..7]).ok_or_else(|| format!("not ISO-8601: {value}"))?;
    if bytes[7] != b'-' {
        return Err(format!("not ISO-8601: {value}"));
    }
    let d = parse_2_digits(&bytes[8..10]).ok_or_else(|| format!("not ISO-8601: {value}"))?;
    let max_d = days_in_month(y, m).ok_or_else(|| format!("not ISO-8601: {value}"))?;
    if d < 1 || d > max_d {
        return Err(format!("not ISO-8601: {value}"));
    }

    let mut hh = 0u32;
    let mut mm = 0u32;
    let mut ss = 0u32;
    let mut nanos: i128 = 0;
    let mut aware = false;
    let mut offset_secs: i64 = 0;

    let mut pos = 10;
    if pos < bytes.len() {
        if bytes[pos] != b'T' && bytes[pos] != b't' && bytes[pos] != b' ' {
            return Err(format!("not ISO-8601: {value}"));
        }
        pos += 1;
        if pos + 2 > bytes.len() {
            return Err(format!("not ISO-8601: {value}"));
        }
        hh =
            parse_2_digits(&bytes[pos..pos + 2]).ok_or_else(|| format!("not ISO-8601: {value}"))?;
        if hh >= 24 {
            return Err(format!("not ISO-8601: {value}"));
        }
        pos += 2;
        if pos < bytes.len() && bytes[pos] == b':' {
            pos += 1;
            mm = parse_2_digits(&bytes[pos..pos + 2])
                .ok_or_else(|| format!("not ISO-8601: {value}"))?;
            if mm >= 60 {
                return Err(format!("not ISO-8601: {value}"));
            }
            pos += 2;
            if pos < bytes.len() && bytes[pos] == b':' {
                pos += 1;
                ss = parse_2_digits(&bytes[pos..pos + 2])
                    .ok_or_else(|| format!("not ISO-8601: {value}"))?;
                if ss >= 60 {
                    return Err(format!("not ISO-8601: {value}"));
                }
                pos += 2;
                if pos < bytes.len() && (bytes[pos] == b'.' || bytes[pos] == b',') {
                    pos += 1;
                    let start = pos;
                    while pos < bytes.len() && bytes[pos].is_ascii_digit() {
                        pos += 1;
                    }
                    if pos == start {
                        return Err(format!("not ISO-8601: {value}"));
                    }
                    let frac = &bytes[start..pos];
                    let take = frac.len().min(9);
                    for &b in &frac[..take] {
                        nanos = nanos * 10 + (b - b'0') as i128;
                    }
                    for _ in take..9 {
                        nanos *= 10;
                    }
                }
            }
        }
        if pos < bytes.len() {
            let tz = &bytes[pos..];
            aware = true;
            if tz == b"Z" || tz == b"z" {
                offset_secs = 0;
            } else if tz.len() >= 3 && (tz[0] == b'+' || tz[0] == b'-') {
                let oh =
                    parse_2_digits(&tz[1..3]).ok_or_else(|| format!("not ISO-8601: {value}"))?;
                let mut tpos = 3;
                let mut om = 0u32;
                let mut os = 0u32;
                if tpos < tz.len() {
                    if tz[tpos] == b':' {
                        tpos += 1;
                    }
                    om = parse_2_digits(&tz[tpos..tpos + 2])
                        .ok_or_else(|| format!("not ISO-8601: {value}"))?;
                    tpos += 2;
                    if tpos < tz.len() {
                        if tz[tpos] == b':' {
                            tpos += 1;
                        }
                        os = parse_2_digits(&tz[tpos..tpos + 2])
                            .ok_or_else(|| format!("not ISO-8601: {value}"))?;
                        tpos += 2;
                    }
                }
                if tpos != tz.len() || oh >= 24 || om >= 60 || os >= 60 {
                    return Err(format!("not ISO-8601: {value}"));
                }
                let s = (oh as i64) * 3600 + (om as i64) * 60 + (os as i64);
                offset_secs = if tz[0] == b'-' { -s } else { s };
            } else {
                return Err(format!("not ISO-8601: {value}"));
            }
        }
    }

    let days = days_from_civil(y, m, d);
    let unix_secs =
        days * 86_400 + (hh as i64) * 3600 + (mm as i64) * 60 + (ss as i64) - offset_secs;
    Ok(IsoTimestamp {
        unix_ns: (unix_secs as i128) * 1_000_000_000 + nanos,
        aware,
    })
}
