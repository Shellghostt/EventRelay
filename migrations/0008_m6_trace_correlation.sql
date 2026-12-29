-- No history is invented for pre-tracing events. Only normalized trace/span IDs
-- and a sampled flag fit; no tracestate, baggage, endpoint or credential data.
CREATE TABLE event_trace_context (
    event_id uuid PRIMARY KEY REFERENCES events(id) ON DELETE CASCADE,
    trace_parent text NOT NULL CHECK (
        octet_length(trace_parent)=55
        AND
        trace_parent ~ '^00-[0-9a-f]{32}-[0-9a-f]{16}-0[01]$'
        AND substring(trace_parent FROM 4 FOR 32) <> repeat('0',32)
        AND substring(trace_parent FROM 37 FOR 16) <> repeat('0',16)
    )
);
