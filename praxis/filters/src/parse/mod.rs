pub mod a2a;
pub mod decode;
pub mod inference;
pub(crate) mod jsonrpc;
pub mod mcp;
pub mod model;
pub mod sse;

/// The cap on a buffered decoded body and on one SSE frame.
/// It is `maxBodySize` in core/listener/forwardproxy/server.go.
pub const MAX_BODY_SIZE: usize = 10 << 20;

#[cfg(test)]
mod tests {
    use http::HeaderMap;

    /// serde_json's private `RawValue` key is an ordinary key to Go, so each
    /// parser keeps a body that holds one.
    #[test]
    fn parsers_read_the_serde_json_raw_value_key() {
        const KEY: &str = r#""$serde_json::private::RawValue":"x""#;
        let h = HeaderMap::new();
        let chat = format!(
            r#"{{"model":"gpt-4o","metadata":{{{KEY}}},"messages":[{{"role":"user","content":"hi"}}]}}"#
        );
        let ext = super::inference::parse_request("/v1/chat/completions", &h, chat.as_bytes());
        assert_eq!(ext.map(|e| e.model).as_deref(), Some("gpt-4o"));
        let send = format!(
            r#"{{"jsonrpc":"2.0","id":1,"method":"message/send","params":{{"message":{{"metadata":{{{KEY}}},"parts":[]}}}}}}"#
        );
        assert!(super::a2a::parse_request(&h, send.as_bytes()).is_some());
        let call = format!(
            r#"{{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{{"name":"t","arguments":{{{KEY}}}}}}}"#
        );
        let ext = super::mcp::parse_request("POST", "/mcp", &h, call.as_bytes());
        assert_eq!(ext.map(|e| e.method).as_deref(), Some("tools/call"));
    }
}
