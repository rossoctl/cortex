//! Decoding with the rules of Go's encoding/json, for the structs that the Go
//! parser decodes into. serde's derive differs from Go in ways that change
//! the result: Go matches keys case-insensitively, lets a later duplicate key
//! win (and merges a duplicate object into the one before it), takes `null` as
//! "no change", and replaces an unpaired surrogate escape with U+FFFD.
//!
//! Each Go struct gets a decode function that walks the object's entries in
//! order and decodes each matched value into the field, as Go does. Every
//! error is a `Bad`: the Go callers treat a syntax error and a type error the
//! same way.
//!
//! The values are spans of the body (`Raw`) that this module's own scanner
//! checks and splits, so every key reads as Go reads it, serde_json's private
//! `$serde_json::private::RawValue` included.

use serde_json::{Map, Value};

/// A Go decode error.
#[derive(Debug)]
pub(crate) struct Bad;

pub(crate) type R<T = ()> = Result<T, Bad>;

/// Go's scanner refuses a body nested deeper than this (`maxNestingDepth`).
const MAX_NESTING_DEPTH: usize = 10000;

/// The text of one JSON value from a body that `parse` checked, with no
/// whitespace around it.
#[derive(Debug)]
#[repr(transparent)]
pub(crate) struct Raw(str);

impl Raw {
    fn new(text: &str) -> &Raw {
        // SAFETY: Raw is a transparent wrapper around str.
        unsafe { &*(text as *const str as *const Raw) }
    }

    pub(crate) fn get(&self) -> &str {
        &self.0
    }
}

/// Checks the syntax of a whole body, as Go does before it decodes.
pub(crate) fn parse(text: &str) -> R<&Raw> {
    let b = text.as_bytes();
    let start = skip_ws(b, 0);
    let end = check(b, start)?;
    if skip_ws(b, end) != b.len() {
        return Err(Bad);
    }
    Ok(Raw::new(&text[start..end]))
}

fn skip_ws(b: &[u8], mut i: usize) -> usize {
    while matches!(b.get(i), Some(b' ' | b'\t' | b'\n' | b'\r')) {
        i += 1;
    }
    i
}

/// Checks the value that starts at `b[i]` with the rules of Go's scanner and
/// returns where it ends. A loop, not recursion, so depth costs no stack.
fn check(b: &[u8], mut i: usize) -> R<usize> {
    let mut open = Vec::new();
    loop {
        match b.get(i) {
            Some(&c @ (b'{' | b'[')) => {
                open.push(c);
                if open.len() > MAX_NESTING_DEPTH {
                    return Err(Bad);
                }
                i = skip_ws(b, i + 1);
                if b.get(i) == Some(&(c + 2)) {
                    // `{}` or `[]`: `}` and `]` are two past `{` and `[`.
                    open.pop();
                    i += 1;
                } else {
                    if c == b'{' {
                        i = key_end(b, i)?;
                    }
                    continue;
                }
            }
            Some(b'"') => i = string_end(b, i)?,
            Some(b't') => i = literal_end(b, i, b"true")?,
            Some(b'f') => i = literal_end(b, i, b"false")?,
            Some(b'n') => i = literal_end(b, i, b"null")?,
            Some(b'-' | b'0'..=b'9') => i = number_end(b, i)?,
            _ => return Err(Bad),
        }
        // A value ended: close what it ends, or move past a comma to the next value.
        loop {
            let Some(&c) = open.last() else {
                return Ok(i);
            };
            i = skip_ws(b, i);
            match b.get(i) {
                Some(b',') => {
                    i = skip_ws(b, i + 1);
                    if c == b'{' {
                        i = key_end(b, i)?;
                    }
                    break;
                }
                Some(&e) if e == c + 2 => {
                    open.pop();
                    i += 1;
                }
                _ => return Err(Bad),
            }
        }
    }
}

/// Past an object key at `b[i]`, its colon and the whitespace up to the value.
fn key_end(b: &[u8], i: usize) -> R<usize> {
    if b.get(i) != Some(&b'"') {
        return Err(Bad);
    }
    let i = skip_ws(b, string_end(b, i)?);
    if b.get(i) != Some(&b':') {
        return Err(Bad);
    }
    Ok(skip_ws(b, i + 1))
}

/// Past the string literal at `b[i]`. Go refuses a control character and any
/// escape other than `\" \\ \/ \b \f \n \r \t \uXXXX`.
fn string_end(b: &[u8], mut i: usize) -> R<usize> {
    i += 1;
    loop {
        match b.get(i) {
            Some(b'"') => return Ok(i + 1),
            Some(b'\\') => match b.get(i + 1) {
                Some(b'"' | b'\\' | b'/' | b'b' | b'f' | b'n' | b'r' | b't') => i += 2,
                Some(b'u')
                    if b.get(i + 2..i + 6)
                        .is_some_and(|h| h.iter().all(u8::is_ascii_hexdigit)) =>
                {
                    i += 6
                }
                _ => return Err(Bad),
            },
            Some(0x20..) => i += 1,
            _ => return Err(Bad),
        }
    }
}

fn literal_end(b: &[u8], i: usize, word: &[u8]) -> R<usize> {
    if b[i..].starts_with(word) {
        Ok(i + word.len())
    } else {
        Err(Bad)
    }
}

/// Past the number at `b[i]`: `-?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?`.
fn number_end(b: &[u8], mut i: usize) -> R<usize> {
    let digits = |i: usize| {
        (i..)
            .find(|&j| !b.get(j).is_some_and(u8::is_ascii_digit))
            .unwrap_or(i)
    };
    if b.get(i) == Some(&b'-') {
        i += 1;
    }
    match b.get(i) {
        Some(b'0') => i += 1,
        Some(b'1'..=b'9') => i = digits(i),
        _ => return Err(Bad),
    }
    if b.get(i) == Some(&b'.') {
        let j = digits(i + 1);
        if j == i + 1 {
            return Err(Bad);
        }
        i = j;
    }
    if matches!(b.get(i), Some(b'e' | b'E')) {
        i += 1;
        if matches!(b.get(i), Some(b'+' | b'-')) {
            i += 1;
        }
        let j = digits(i);
        if j == i {
            return Err(Bad);
        }
        i = j;
    }
    Ok(i)
}

/// The entries of the object or array `raw`, in order: each key's literal
/// (empty in an array) with its value.
fn entries(raw: &Raw) -> R<Vec<(&str, &Raw)>> {
    let (text, b) = (raw.get(), raw.get().as_bytes());
    let mut out = Vec::new();
    let mut i = skip_ws(b, 1);
    if matches!(b.get(i), Some(b'}' | b']')) {
        return Ok(out);
    }
    loop {
        let key = if b[0] == b'{' {
            let k = &text[i..string_end(b, i)?];
            i = key_end(b, i)?;
            k
        } else {
            ""
        };
        let end = check(b, i)?;
        out.push((key, Raw::new(&text[i..end])));
        i = skip_ws(b, end);
        if b.get(i) != Some(&b',') {
            return Ok(out);
        }
        i = skip_ws(b, i + 1);
    }
}

fn first(raw: &Raw) -> u8 {
    raw.get().as_bytes()[0]
}

pub(crate) fn is_null(raw: &Raw) -> bool {
    raw.get() == "null"
}

/// The entries of an object, in order, keys unquoted as Go does. `None` for
/// null (Go leaves the target as it is). A value of another type is an error.
pub(crate) fn object(raw: &Raw) -> R<Option<Vec<(String, &Raw)>>> {
    match first(raw) {
        b'n' => Ok(None),
        b'{' => Ok(Some(
            entries(raw)?
                .into_iter()
                .map(|(k, v)| (unquote(k), v))
                .collect(),
        )),
        _ => Err(Bad),
    }
}

/// Decodes an array into a new slice. `None` for null (Go sets the slice to nil).
pub(crate) fn slice<'a, T>(
    raw: &'a Raw,
    mut elem: impl FnMut(&'a Raw) -> R<T>,
) -> R<Option<Vec<T>>> {
    match first(raw) {
        b'n' => Ok(None),
        b'[' => entries(raw)?
            .into_iter()
            .map(|(_, v)| elem(v))
            .collect::<R<Vec<T>>>()
            .map(Some),
        _ => Err(Bad),
    }
}

/// Decodes a pointer-to-struct field: null sets it to nil, an object decodes
/// into the struct it points to, allocated when nil.
pub(crate) fn ptr_into<'a, T: Default>(
    dst: &mut Option<T>,
    raw: &'a Raw,
    decode: impl FnOnce(&'a Raw, &mut T) -> R,
) -> R {
    if is_null(raw) {
        *dst = None;
        return Ok(());
    }
    decode(raw, dst.get_or_insert_with(T::default))
}

/// A JSON string's value. `None` for null. A value of another type is an error.
pub(crate) fn string(raw: &Raw) -> R<Option<String>> {
    match first(raw) {
        b'n' => Ok(None),
        b'"' => Ok(Some(unquote(raw.get()))),
        _ => Err(Bad),
    }
}

pub(crate) fn string_into(dst: &mut String, raw: &Raw) -> R {
    if let Some(s) = string(raw)? {
        *dst = s;
    }
    Ok(())
}

pub(crate) fn bool_into(dst: &mut bool, raw: &Raw) -> R {
    match raw.get() {
        "null" => {}
        "true" => *dst = true,
        "false" => *dst = false,
        _ => return Err(Bad),
    }
    Ok(())
}

fn is_number(raw: &Raw) -> bool {
    matches!(first(raw), b'-' | b'0'..=b'9')
}

/// A Go `*int`: null is nil, and a number must parse as an integer (Go uses
/// strconv.ParseInt, so `1.0` and `1e2` are errors).
pub(crate) fn int(raw: &Raw) -> R<Option<i64>> {
    match raw.get() {
        "null" => Ok(None),
        s if is_number(raw) => s.parse().map(Some).map_err(|_| Bad),
        _ => Err(Bad),
    }
}

pub(crate) fn int_into(dst: &mut i64, raw: &Raw) -> R {
    if let Some(n) = int(raw)? {
        *dst = n;
    }
    Ok(())
}

/// A Go `*float64`: null is nil. Out of range is an error, as in strconv.ParseFloat.
pub(crate) fn float(raw: &Raw) -> R<Option<f64>> {
    match raw.get() {
        "null" => Ok(None),
        s if is_number(raw) => match s.parse::<f64>() {
            Ok(f) if f.is_finite() => Ok(Some(f)),
            _ => Err(Bad),
        },
        _ => Err(Bad),
    }
}

/// A Go `any`: numbers are float64, a duplicate key's last value wins. `None` for null.
///
/// shortcut: a value nested deeper than 128 levels is not decoded, where Go takes it (Go's
/// limit is 10000). For that one, `any` gives `Ok(None)`, so the caller keeps the rest of
/// the extension with this one field unset. A number out of float64 range is `Err`, as in
/// Go. A deep `Value` overflows the stack on drop, so a port of Go's limit needs a
/// non-recursive `Value` first.
pub(crate) fn any(raw: &Raw) -> R<Option<Value>> {
    /// The value at `t[i..]`, which `parse` checked, and where it ends, in one pass.
    /// `Ok(None)` when it is nested deeper than the limit.
    fn decode(t: &str, i: usize, depth: usize) -> R<Option<(Value, usize)>> {
        let b = t.as_bytes();
        Ok(Some(match b[i] {
            c @ (b'{' | b'[') => {
                if depth == 128 {
                    return Ok(None);
                }
                let (mut m, mut a) = (Map::new(), Vec::new());
                let mut j = skip_ws(b, i + 1);
                while b[j] != c + 2 {
                    let key = if c == b'{' {
                        let k = unquote(&t[j..string_end(b, j)?]);
                        j = key_end(b, j)?;
                        Some(k)
                    } else {
                        None
                    };
                    let Some((v, end)) = decode(t, j, depth + 1)? else {
                        return Ok(None);
                    };
                    match key {
                        Some(k) => {
                            m.insert(k, v);
                        }
                        None => a.push(v),
                    }
                    j = skip_ws(b, end);
                    if b[j] == b',' {
                        j = skip_ws(b, j + 1);
                    }
                }
                let v = if c == b'{' {
                    Value::Object(m)
                } else {
                    Value::Array(a)
                };
                (v, j + 1)
            }
            b'"' => {
                let end = string_end(b, i)?;
                (Value::String(unquote(&t[i..end])), end)
            }
            b't' => (Value::Bool(true), i + 4),
            b'f' => (Value::Bool(false), i + 5),
            b'n' => (Value::Null, i + 4),
            _ => {
                let end = number_end(b, i)?;
                (
                    float(Raw::new(&t[i..end]))?.map_or(Value::Null, Value::from),
                    end,
                )
            }
        }))
    }
    Ok(decode(raw.get(), 0, 0)?
        .map(|(v, _)| v)
        .filter(|v| !v.is_null()))
}

/// Reports whether an object key selects the field `name`: Go compares them
/// with bytes.EqualFold. `name` is ASCII, so the only non-ASCII runes that
/// fold to one of its letters are U+017F (s) and U+212A (k).
pub(crate) fn is(key: &str, name: &str) -> bool {
    go_equal_fold(key, name)
}

/// A key for comparing strings when case is ignored. It joins the pairs that
/// strings.EqualFold joins in the test below (s and long s, k and the Kelvin
/// sign, the sigmas, micro and mu, small and capital sharp s). It also joins
/// more pairs, for example `ß` and `ss`, so a check that refuses equal keys
/// refuses more.
pub(crate) fn fold_key(s: &str) -> String {
    s.chars()
        .flat_map(char::to_lowercase)
        .flat_map(char::to_uppercase)
        .flat_map(char::to_lowercase)
        .collect()
}

/// strings.EqualFold, for an ASCII `name`.
pub(crate) fn go_equal_fold(s: &str, name: &str) -> bool {
    let mut n = name.bytes();
    for c in s.chars() {
        let Some(b) = n.next() else { return false };
        let b = b.to_ascii_lowercase();
        let ok = match c {
            '\u{17f}' => b == b's',
            '\u{212a}' => b == b'k',
            c => c.is_ascii() && (c as u8).to_ascii_lowercase() == b,
        };
        if !ok {
            return false;
        }
    }
    n.next().is_none()
}

/// The value of a JSON string literal (with its quotes), as Go's unquote
/// gives it: an unpaired surrogate escape becomes U+FFFD.
pub(crate) fn unquote(lit: &str) -> String {
    let s = &lit[1..lit.len() - 1];
    if !s.contains('\\') {
        return s.to_owned();
    }
    let mut out = String::with_capacity(s.len());
    let mut rest = s;
    while let Some(i) = rest.find('\\') {
        out.push_str(&rest[..i]);
        rest = &rest[i..];
        let c = match rest.as_bytes()[1] {
            b'u' => {
                let r = getu4(rest).unwrap_or(0xfffd);
                rest = &rest[6..];
                if (0xd800..0xe000).contains(&r) {
                    let r2 = getu4(rest);
                    match r2 {
                        Some(r2) if r < 0xdc00 && (0xdc00..0xe000).contains(&r2) => {
                            rest = &rest[6..];
                            out.push(
                                char::from_u32(0x10000 + ((r - 0xd800) << 10 | (r2 - 0xdc00)))
                                    .unwrap_or('\u{fffd}'),
                            );
                        }
                        _ => out.push('\u{fffd}'),
                    }
                    continue;
                }
                out.push(char::from_u32(r).unwrap_or('\u{fffd}'));
                continue;
            }
            b'b' => '\u{8}',
            b'f' => '\u{c}',
            b'n' => '\n',
            b'r' => '\r',
            b't' => '\t',
            c => c as char, // '"', '\\', '/': the syntax check allows no other
        };
        out.push(c);
        rest = &rest[2..];
    }
    out.push_str(rest);
    out
}

/// The code unit of a `\uXXXX` escape at the start of s.
fn getu4(s: &str) -> Option<u32> {
    let h = s.strip_prefix("\\u")?.get(..4)?;
    u32::from_str_radix(h, 16).ok()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn fold_key_joins_what_go_equal_fold_joins() {
        let c = |u: u32| char::from_u32(u).unwrap().to_string();
        // s and long s, k and Kelvin sign, the three sigmas, micro and mu, sharp s.
        let orbits = [
            vec!["S".to_owned(), "s".to_owned(), c(0x17f)],
            vec!["K".to_owned(), "k".to_owned(), c(0x212a)],
            vec![c(0x3a3), c(0x3c3), c(0x3c2)],
            vec![c(0xb5), c(0x39c), c(0x3bc)],
            vec![c(0xdf), c(0x1e9e)],
            vec!["Path".to_owned(), "PATH".to_owned(), "path".to_owned()],
        ];
        for orbit in orbits {
            for s in &orbit {
                assert_eq!(fold_key(s), fold_key(&orbit[0]), "{orbit:?}");
            }
        }
        assert_eq!(fold_key(&c(0xdf)), fold_key("ss"));
        assert_ne!(fold_key("path"), fold_key("paths"));
    }

    #[test]
    fn unquote_matches_go() {
        assert_eq!(
            unquote(r#""\ud800x\udc00😀\n\/""#),
            "\u{fffd}x\u{fffd}\u{1F600}\n/"
        );
        assert_eq!(unquote(r#""\ud800\n""#), "\u{fffd}\n");
    }

    #[test]
    fn equal_fold() {
        assert!(is("Meſſages", "messages"));
        assert!(is("\u{212a}EY", "key"));
        assert!(!is("message", "messages"));
        assert!(!is("messageş", "messages"));
    }

    #[test]
    fn nesting_depth_as_go() {
        let nest = |n: usize| format!("{}{}", "[".repeat(n), "]".repeat(n));
        assert!(parse(&nest(MAX_NESTING_DEPTH)).is_ok());
        assert!(parse(&nest(MAX_NESTING_DEPTH + 1)).is_err());
        assert!(parse(r#"["[[[", "\"{"]"#).is_ok());
        // `any` decodes 128 levels, the limit its shortcut names.
        assert!(any(parse(&nest(128)).unwrap()).unwrap().is_some());
        assert!(any(parse(&nest(129)).unwrap()).unwrap().is_none());
    }

    #[test]
    fn syntax_as_go() {
        for bad in [
            r#""\q""#,
            "\"a\u{1}\"",
            r#""\u12zz""#,
            "01",
            "1.",
            "-",
            "1e",
            "tru",
            "[1,]",
            "[1 2]",
            r#"{"a"1}"#,
            "{1:2}",
            r#"{"a":1,}"#,
            "[] x",
            "",
            " ",
            "\u{feff}1",
            "\u{c}1",
            "[}",
            r#"{"a":1]"#,
            "-01",
            ".5",
            "1E+",
        ] {
            assert!(parse(bad).is_err(), "{bad:?}");
        }
        for good in [
            "-0",
            "0.5e+3",
            r#""\u00e9\/""#,
            r#""\ud800""#,
            r#"{"a":[{}],"b":null}"#,
        ] {
            assert!(parse(good).is_ok(), "{good:?}");
        }
        assert_eq!(parse(" [ ] ").unwrap().get(), "[ ]");
    }

    #[test]
    fn reads_serde_json_raw_value_token_key_as_go() {
        let body = r#"{"a":{"$serde_json::private::RawValue":1},"\u0024serde_json::private::RawValue":[{"$serde_json::private::RawValue":"x"}]}"#;
        let top = object(parse(body).unwrap()).unwrap().unwrap();
        let keys: Vec<&str> = top.iter().map(|(k, _)| k.as_str()).collect();
        assert_eq!(keys, ["a", "$serde_json::private::RawValue"]);
        let inner = object(top[0].1).unwrap().unwrap();
        assert_eq!(inner[0].0, "$serde_json::private::RawValue");
        assert_eq!(int(inner[0].1).unwrap(), Some(1));
        let items = slice(top[1].1, |v| object(v).map(Option::unwrap))
            .unwrap()
            .unwrap();
        assert_eq!(string(items[0][0].1).unwrap().as_deref(), Some("x"));
        let first = r#"{"$serde_json::private::RawValue":"[1]"}"#;
        let v = any(parse(first).unwrap()).unwrap();
        assert_eq!(
            v,
            Some(serde_json::json!({"$serde_json::private::RawValue": "[1]"}))
        );
    }

    #[test]
    fn any_is_float64() {
        let v = any(parse(r#"{"a":1,"a":[2,"\u00e9"]}"#).unwrap())
            .unwrap()
            .unwrap();
        assert_eq!(v, serde_json::json!({"a": [2.0, "\u{e9}"]}));
        assert!(any(parse("null").unwrap()).unwrap().is_none());
    }

    #[test]
    fn any_unpaired_surrogate_is_fffd_as_go() {
        let v = any(parse(r#"{"a":"\ud800","b":"\ud800\ud800\udc00","\udc00k":[1,"x\udc00"],"c":"\\ud800","d":"\ud83d\ude00"}"#).unwrap())
            .unwrap()
            .unwrap();
        assert_eq!(
            v,
            serde_json::json!({
                "a": "\u{fffd}",
                "b": "\u{fffd}\u{10000}",
                "\u{fffd}k": [1.0, "x\u{fffd}"],
                "c": "\\ud800",
                "d": "\u{1F600}",
            })
        );
    }
}
