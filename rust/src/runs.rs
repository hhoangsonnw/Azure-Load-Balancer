use indexmap::IndexMap;
use rust_decimal::Decimal;
use std::fs::File;
use std::io::BufReader;
use std::path::Path;
use std::str::FromStr;

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum Missing {
    Unavailable,
    NotApplicable,
}

impl Missing {
    pub fn as_str(&self) -> &'static str {
        match self {
            Missing::Unavailable => "unavailable",
            Missing::NotApplicable => "not_applicable",
        }
    }
}

#[derive(Clone, Debug, Eq, PartialEq)]
pub enum FieldValue {
    Str(String),
    Int(i64),
    Dec(Decimal),
    Missing(Missing),
}

impl FieldValue {
    pub fn as_str(&self) -> Option<&str> {
        match self {
            FieldValue::Str(s) => Some(s.as_str()),
            FieldValue::Missing(m) => Some(m.as_str()),
            _ => None,
        }
    }

    pub fn as_int(&self) -> Option<i64> {
        match self {
            FieldValue::Int(v) => Some(*v),
            _ => None,
        }
    }

    pub fn as_decimal(&self) -> Option<Decimal> {
        match self {
            FieldValue::Dec(d) => Some(*d),
            FieldValue::Int(v) => Some(Decimal::from(*v)),
            _ => None,
        }
    }

    pub fn is_unavailable(&self) -> bool {
        matches!(self, FieldValue::Missing(Missing::Unavailable))
    }

    pub fn to_display_string(&self) -> String {
        match self {
            FieldValue::Str(s) => s.clone(),
            FieldValue::Int(i) => i.to_string(),
            FieldValue::Dec(d) => d.to_string(),
            FieldValue::Missing(m) => m.as_str().to_string(),
        }
    }
}

pub type RunRow = IndexMap<String, FieldValue>;

pub fn parse_decimal(s: &str) -> Result<Decimal, String> {
    if s.contains('e') || s.contains('E') {
        Decimal::from_scientific(s).map_err(|e| format!("invalid decimal {s:?}: {e}"))
    } else {
        Decimal::from_str(s).map_err(|e| format!("invalid decimal {s:?}: {e}"))
    }
}

fn is_integer_field(field: &str) -> bool {
    matches!(field, "offered_rps" | "attempts" | "successes" | "dropped")
}

fn is_decimal_field(field: &str) -> bool {
    matches!(
        field,
        "p50_ms"
            | "p95_ms"
            | "p99_ms"
            | "cpu_sd"
            | "fallback_rate"
            | "credits_min"
            | "detection_s"
            | "repair_s"
            | "cost_usd"
    )
}

pub fn read_runs(path: &Path) -> Result<Vec<RunRow>, std::io::Error> {
    let file = File::open(path)?;
    let mut reader = csv::ReaderBuilder::new()
        .has_headers(true)
        .flexible(true)
        .from_reader(BufReader::with_capacity(64 * 1024, file));

    let headers = match reader.headers() {
        Ok(h) if !h.is_empty() => h.clone(),
        Ok(_) => {
            return Err(std::io::Error::new(
                std::io::ErrorKind::InvalidData,
                "missing CSV header field",
            ))
        }
        Err(e) => return Err(std::io::Error::new(std::io::ErrorKind::InvalidData, e)),
    };

    if headers.iter().any(|h| h.is_empty()) {
        return Err(std::io::Error::new(
            std::io::ErrorKind::InvalidData,
            "missing CSV header field",
        ));
    }

    let mut records = Vec::new();
    let mut record = csv::StringRecord::new();
    while reader
        .read_record(&mut record)
        .map_err(|e| std::io::Error::new(std::io::ErrorKind::InvalidData, e))?
    {
        let start_line = record.position().map(|p| p.line()).unwrap_or(0);
        let extra_lines = record.as_slice().bytes().filter(|&b| b == b'\n').count() as u64;
        let end_line = start_line + extra_lines;

        if record.len() != headers.len() || record.iter().any(|v| v.is_empty()) {
            return Err(std::io::Error::new(
                std::io::ErrorKind::InvalidData,
                format!("malformed row ending on line {end_line}"),
            ));
        }

        let mut row = IndexMap::with_capacity(headers.len());
        for (field, value) in headers.iter().zip(record.iter()) {
            let parsed = if value == "unavailable" {
                FieldValue::Missing(Missing::Unavailable)
            } else if value == "not_applicable" {
                FieldValue::Missing(Missing::NotApplicable)
            } else if is_integer_field(field) {
                let n = value.parse::<i64>().map_err(|e| {
                    std::io::Error::new(
                        std::io::ErrorKind::InvalidData,
                        format!("invalid integer for {field} on line {end_line}: {e}"),
                    )
                })?;
                FieldValue::Int(n)
            } else if is_decimal_field(field) {
                let d = parse_decimal(value).map_err(|e| {
                    std::io::Error::new(
                        std::io::ErrorKind::InvalidData,
                        format!("invalid decimal for {field} on line {end_line}: {e}"),
                    )
                })?;
                FieldValue::Dec(d)
            } else {
                FieldValue::Str(value.to_string())
            };
            row.insert(field.to_string(), parsed);
        }
        records.push(row);
    }

    Ok(records)
}
