use serde_json::Value;
use sha2::{Digest, Sha256};
use std::collections::BTreeMap;
use std::fmt::Write as _;
use std::path::{Path, PathBuf};

fn valid_config_relpath(path: &str) -> bool {
    if !path.starts_with("config/") {
        return false;
    }
    for part in path.split('/') {
        if part == ".."
            || part.starts_with(".env")
            || part.contains(".tfstate")
            || part.ends_with(".tfvars")
            || part.ends_with(".tfvars.json")
        {
            return false;
        }
    }
    true
}

pub fn config_path(root: &Path, name: &str) -> Result<PathBuf, String> {
    let invalid = format!("config path {name:?} must name a file under config/");
    if !valid_config_relpath(name) {
        return Err(invalid);
    }
    let physical_root = std::fs::canonicalize(root).map_err(|e| e.to_string())?;
    let resolved = std::fs::canonicalize(physical_root.join(name)).map_err(|e| e.to_string())?;
    let relative = resolved
        .strip_prefix(&physical_root)
        .map_err(|_| invalid.clone())?;
    let rel_str = relative.to_string_lossy();
    if !valid_config_relpath(&rel_str) {
        return Err(invalid);
    }
    let meta = std::fs::metadata(&resolved).map_err(|e| e.to_string())?;
    if !meta.is_file() {
        return Err(invalid);
    }
    Ok(resolved)
}

/// Exact port of internal/jsonkeys.Check for raw JSON bytes.
pub fn jsonkeys_check(data: &[u8], routes_case_sensitive: bool) -> Result<(), String> {
    let text = match std::str::from_utf8(data) {
        Ok(s) => s,
        Err(_) => return Ok(()),
    };
    let bytes = text.as_bytes();
    let mut pos = skip_ws(bytes, 0);
    match check_value_strict(bytes, &mut pos, true, false, routes_case_sensitive) {
        Ok(()) => Ok(()),
        Err(CheckErr::Duplicate(k)) => Err(format!("repeated JSON key {k:?}")),
        Err(CheckErr::Syntax) => Ok(()),
    }
}

enum CheckErr {
    Duplicate(String),
    Syntax,
}

fn skip_ws(bytes: &[u8], mut pos: usize) -> usize {
    while pos < bytes.len() && matches!(bytes[pos], b' ' | b'\t' | b'\r' | b'\n') {
        pos += 1;
    }
    pos
}

fn parse_json_string(bytes: &[u8], pos: &mut usize) -> Result<String, CheckErr> {
    if *pos >= bytes.len() || bytes[*pos] != b'"' {
        return Err(CheckErr::Syntax);
    }
    let start = *pos;
    *pos += 1;
    while *pos < bytes.len() {
        let b = bytes[*pos];
        if b == b'"' {
            *pos += 1;
            let raw = std::str::from_utf8(&bytes[start..*pos]).map_err(|_| CheckErr::Syntax)?;
            return serde_json::from_str::<String>(raw).map_err(|_| CheckErr::Syntax);
        }
        if b == b'\\' {
            *pos += 2;
        } else {
            *pos += 1;
        }
    }
    Err(CheckErr::Syntax)
}

fn check_value_strict(
    bytes: &[u8],
    pos: &mut usize,
    top_level: bool,
    routes_object: bool,
    routes_case_sensitive: bool,
) -> Result<(), CheckErr> {
    *pos = skip_ws(bytes, *pos);
    if *pos >= bytes.len() {
        return Err(CheckErr::Syntax);
    }
    match bytes[*pos] {
        b'{' => {
            *pos += 1;
            *pos = skip_ws(bytes, *pos);
            let mut seen: Vec<String> = Vec::new();
            if *pos < bytes.len() && bytes[*pos] == b'}' {
                *pos += 1;
                return Ok(());
            }
            loop {
                *pos = skip_ws(bytes, *pos);
                let key = parse_json_string(bytes, pos)?;
                for prev in &seen {
                    let matches = if routes_object && routes_case_sensitive {
                        prev == &key
                    } else {
                        prev.to_lowercase() == key.to_lowercase()
                    };
                    if matches {
                        return Err(CheckErr::Duplicate(key));
                    }
                }
                seen.push(key.clone());
                *pos = skip_ws(bytes, *pos);
                if *pos >= bytes.len() || bytes[*pos] != b':' {
                    return Err(CheckErr::Syntax);
                }
                *pos += 1;
                let is_routes =
                    top_level && key.eq_ignore_ascii_case("routes") && routes_case_sensitive;
                check_value_strict(bytes, pos, false, is_routes, routes_case_sensitive)?;
                *pos = skip_ws(bytes, *pos);
                if *pos >= bytes.len() {
                    return Err(CheckErr::Syntax);
                }
                if bytes[*pos] == b',' {
                    *pos += 1;
                } else if bytes[*pos] == b'}' {
                    *pos += 1;
                    return Ok(());
                } else {
                    return Err(CheckErr::Syntax);
                }
            }
        }
        b'[' => {
            *pos += 1;
            *pos = skip_ws(bytes, *pos);
            if *pos < bytes.len() && bytes[*pos] == b']' {
                *pos += 1;
                return Ok(());
            }
            loop {
                check_value_strict(bytes, pos, false, false, routes_case_sensitive)?;
                *pos = skip_ws(bytes, *pos);
                if *pos >= bytes.len() {
                    return Err(CheckErr::Syntax);
                }
                if bytes[*pos] == b',' {
                    *pos += 1;
                } else if bytes[*pos] == b']' {
                    *pos += 1;
                    return Ok(());
                } else {
                    return Err(CheckErr::Syntax);
                }
            }
        }
        b'"' => {
            let _ = parse_json_string(bytes, pos)?;
            Ok(())
        }
        _ => {
            let start = *pos;
            while *pos < bytes.len()
                && !matches!(
                    bytes[*pos],
                    b',' | b'}' | b']' | b' ' | b'\t' | b'\r' | b'\n'
                )
            {
                *pos += 1;
            }
            let slice = std::str::from_utf8(&bytes[start..*pos]).map_err(|_| CheckErr::Syntax)?;
            if serde_json::from_str::<Value>(slice).is_err() {
                return Err(CheckErr::Syntax);
            }
            Ok(())
        }
    }
}

/// Write a serde_json::Value in Go `encoding/json` canonical form:
/// sorted object keys, no whitespace, HTML-escaping `<`, `>`, `&` as `\u003c`, `\u003e`, `\u0026`.
fn write_go_string(s: &str, out: &mut String) {
    out.push('"');
    for ch in s.chars() {
        match ch {
            '"' => out.push_str("\\\""),
            '\\' => out.push_str("\\\\"),
            '\x08' => out.push_str("\\b"),
            '\x0c' => out.push_str("\\f"),
            '\n' => out.push_str("\\n"),
            '\r' => out.push_str("\\r"),
            '\t' => out.push_str("\\t"),
            '<' => out.push_str("\\u003c"),
            '>' => out.push_str("\\u003e"),
            '&' => out.push_str("\\u0026"),
            '\u{2028}' => out.push_str("\\u2028"),
            '\u{2029}' => out.push_str("\\u2029"),
            c if (c as u32) < 0x20 => {
                let _ = write!(out, "\\u{:04x}", c as u32);
            }
            c => out.push(c),
        }
    }
    out.push('"');
}

fn write_go_json(val: &Value, out: &mut String) {
    match val {
        Value::Null => out.push_str("null"),
        Value::Bool(b) => out.push_str(if *b { "true" } else { "false" }),
        Value::Number(n) => out.push_str(&n.to_string()),
        Value::String(s) => write_go_string(s, out),
        Value::Array(arr) => {
            out.push('[');
            for (i, item) in arr.iter().enumerate() {
                if i > 0 {
                    out.push(',');
                }
                write_go_json(item, out);
            }
            out.push(']');
        }
        Value::Object(obj) => {
            let mut sorted: BTreeMap<&str, &Value> = BTreeMap::new();
            for (k, v) in obj {
                sorted.insert(k.as_str(), v);
            }
            out.push('{');
            for (i, (k, v)) in sorted.iter().enumerate() {
                if i > 0 {
                    out.push(',');
                }
                write_go_string(k, out);
                out.push(':');
                write_go_json(v, out);
            }
            out.push('}');
        }
    }
}

pub fn config_hash(root: &Path, proxy: &str, worker: &str) -> Result<String, String> {
    let mut configs = serde_json::Map::new();
    for (key, rel) in [("proxy", proxy), ("worker", worker)] {
        let resolved = config_path(root, rel).map_err(|e| format!("{key} config: {e}"))?;
        let data = std::fs::read(&resolved).map_err(|e| format!("{}: {e}", resolved.display()))?;
        jsonkeys_check(&data, key == "proxy")
            .map_err(|e| format!("{}: {e}", resolved.display()))?;
        let value: Value =
            serde_json::from_slice(&data).map_err(|e| format!("{}: {e}", resolved.display()))?;
        configs.insert(key.to_string(), value);
    }
    let mut encoded = String::new();
    write_go_json(&Value::Object(configs), &mut encoded);
    let sum = Sha256::digest(encoded.as_bytes());
    let mut hex = String::with_capacity(64);
    for b in sum {
        let _ = write!(hex, "{b:02x}");
    }
    Ok(hex)
}
