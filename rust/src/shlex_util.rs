pub fn quote(s: &str) -> String {
    if s.is_empty() {
        return "''".to_string();
    }
    if s.bytes().all(|b| {
        b.is_ascii_alphanumeric()
            || matches!(
                b,
                b'_' | b'@' | b'%' | b'+' | b'=' | b':' | b',' | b'.' | b'/' | b'-'
            )
    }) {
        return s.to_string();
    }
    let mut out = String::with_capacity(s.len() + 2);
    out.push('\'');
    for ch in s.chars() {
        if ch == '\'' {
            out.push_str("'\"'\"'");
        } else {
            out.push(ch);
        }
    }
    out.push('\'');
    out
}

pub fn join<'a, I>(split_command: I) -> String
where
    I: IntoIterator<Item = &'a str>,
{
    let mut out = String::new();
    for (idx, arg) in split_command.into_iter().enumerate() {
        if idx > 0 {
            out.push(' ');
        }
        out.push_str(&quote(arg));
    }
    out
}

pub fn split(s: &str) -> Result<Vec<String>, String> {
    let mut tokens = Vec::new();
    let mut current = String::new();
    let mut has_token = false;
    let mut chars = s.chars().peekable();
    enum State {
        Whitespace,
        Unquoted,
        SingleQuote,
        DoubleQuote,
    }
    let mut state = State::Whitespace;

    while let Some(ch) = chars.next() {
        match state {
            State::Whitespace => {
                if ch.is_whitespace() {
                    continue;
                }
                has_token = true;
                match ch {
                    '\'' => state = State::SingleQuote,
                    '"' => state = State::DoubleQuote,
                    '\\' => {
                        if let Some(next) = chars.next() {
                            if next != '\n' {
                                current.push(next);
                            }
                            state = State::Unquoted;
                        } else {
                            return Err("No escaped character".to_string());
                        }
                    }
                    _ => {
                        current.push(ch);
                        state = State::Unquoted;
                    }
                }
            }
            State::Unquoted => {
                if ch.is_whitespace() {
                    tokens.push(std::mem::take(&mut current));
                    has_token = false;
                    state = State::Whitespace;
                } else {
                    match ch {
                        '\'' => state = State::SingleQuote,
                        '"' => state = State::DoubleQuote,
                        '\\' => {
                            if let Some(next) = chars.next() {
                                if next != '\n' {
                                    current.push(next);
                                }
                            } else {
                                return Err("No escaped character".to_string());
                            }
                        }
                        _ => current.push(ch),
                    }
                }
            }
            State::SingleQuote => {
                if ch == '\'' {
                    state = State::Unquoted;
                } else {
                    current.push(ch);
                }
            }
            State::DoubleQuote => {
                if ch == '"' {
                    state = State::Unquoted;
                } else if ch == '\\' {
                    if let Some(&next) = chars.peek() {
                        if matches!(next, '"' | '\\' | '$' | '`' | '\n') {
                            chars.next();
                            if next != '\n' {
                                current.push(next);
                            }
                        } else {
                            current.push('\\');
                        }
                    } else {
                        return Err("No escaped character".to_string());
                    }
                } else {
                    current.push(ch);
                }
            }
        }
    }

    match state {
        State::SingleQuote | State::DoubleQuote => return Err("No closing quotation".to_string()),
        State::Whitespace | State::Unquoted => {}
    }
    if has_token {
        tokens.push(current);
    }
    Ok(tokens)
}
