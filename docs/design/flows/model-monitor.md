# Model activity monitor

## Purpose and boundary

Approved target, not a claim of current implementation, deployment or acceptance. A Mac client Settings entry opens an independent live-only Zoe model monitor window. The monitor observes bounded model activity events; it does not provide voice, which remains gateway-owned. It uses the authenticated `/v1/ws` connection shared with [Client MCP](client-mcp.md), under the existing owner authorization of the WebSocket upgrade. Monitor and MCP have separate per-channel demand: opening or closing the monitor must not change MCP subscription/use or its connection demand. It sends no credentials in frames. The transport contract is [Client WebSocket](client-ws.md).

The monitor is observational, not a complete trace. It does not promise true token streaming for models that do not stream, raw provider envelopes, or complete event coverage. It does not change the durable `GET /v1/events` contract. Events must not expose protocol or authorization material or configuration credentials. Existing components do not include arbitrary tool arguments or tool output. Prompt and model text can still contain sensitive information; redaction is best-effort and is not a guarantee that sensitive content is removed.

## Inputs and outputs

The monitor uses channel `model_monitor`. Client frames are:

```json
{"channel":"model_monitor","type":"subscribe","subscription_id":"..."}
{"channel":"model_monitor","type":"unsubscribe","subscription_id":"..."}
```

Server frames are:

```json
{"channel":"model_monitor","type":"subscribed|unsubscribed|event|gap|error","subscription_id":"...","sequence":1,"event":{"component":"...","call_id":"...","time":"RFC3339","type":"request|response|error|tool_call|tool_result","payload":{},"truncated":false,"incomplete":false,"conversation_id":"...","conversation_start":true,"request_messages":[{"role":"user","text":"..."}]},"error":{"code":"..."}}
```

Fields not applicable to a frame type are omitted. `event.payload` is optional JSON. `truncated` means an observation exceeded a capture limit; `incomplete` means the source could not observe all applicable content. Both may apply. `error` carries a code. An accepted subscription is acknowledged with `subscribed` before its events. Event `sequence` starts at 1 for each subscription and increases within it. The client visibly highlights a `gap` and any sequence discontinuity; it must not imply missing events can be recovered.

Conversation metadata is optional across all components. An opaque `conversation_id` is scoped to the component; `conversation_start` appears on a request only when the producer knows it starts without continuing earlier model state. A retry, task change, elapsed time, or matching text does not establish a boundary. Unknown boundaries stay unknown. `request_messages`, when present, is a complete ordered, filtered representation of the observed request messages suitable for exact comparison; it must stay within the existing observation budgets. The monitor never changes model input or makes additional model calls to produce this metadata.

Subscriptions with `include_opencode_context: true` also receive `opencode_context` events. Older clients do not receive them. The host OpenCode plugin observes actual provider sends and replies for sessions bound to current Zoe runs. It publishes ordered instruction and message text, including tool-call and tool-result text only when part of the observed model input or output. It does not publish provider envelopes, tool schemas, credentials, transport headers, generation settings, usage, or binary attachments. Apply credential filtering and the existing Worker text limit. Unsupported or incomplete observations are marked rather than reconstructed from stored session history; a reference to previous context does not imply earlier context was resent.

OpenCode requests may instead carry `request_spans`: ordered `{role,start,end,complete}` entries pointing into `payload.text` by half-open UTF-8 byte offsets. A span covers message content, not its role label. Only a verified prefix of the observed blocks is indexed; a partial span can only be the last span. If boundaries cannot be verified after filtering, omit them. Do not duplicate request text in metadata or raise the capture limits.

A subscription with `server_request_delta: true` opts into server-computed display deltas; a supporting server echoes the flag in `subscribed`. A request may carry `request_delta: {"base_sequence":1,"skip":2,"kind":"spans"}`. `base_sequence` identifies the prior successfully delivered request in the same component and conversation under that subscription; `skip` counts the leading complete blocks the server verified to be repeated, in `request_spans` (`kind: "spans"`) or `request_messages` (`kind: "messages"`). The server keeps bounded, subscription-local comparison state, invalidates it across delivery gaps, and never sends a delta without its matching message metadata. Neither the original `payload` nor its capture flags change.

## Required behavior

Opening the monitor subscribes; closing its window unsubscribes. Minimizing the window does not unsubscribe. Authorization is limited to the authenticated owner's existing WebSocket upgrade scope; no additional scope or credential is introduced. Channel failure does not change voice or the durable event stream.

## Presentation

Overview is the first tab; component tabs follow in a stable order, in two rows, scrolling horizontally when the window is narrow. Selecting a tab does not change its contents.

The OpenCode tab alone shows `opencode_context`, pairing `Request` and `Reply` by call ID. Its events do not appear in Overview or the Worker tab.

The live state (connecting, subscribing, live, idle) is shown in the native window title. The window body shows only states the user must act on or that explain missing data: reconnecting with a gap, ended with Retry, and rejected instance key. Gap markers, server-truncation markers, and the monitor-error and dropped-entry notices remain visible.

Each event card shows one metadata row: `Request` or `Reply` as words (replies left, requests right), the component name as a pill, the time, and a short call ID that is unique among the displayed call IDs; the full call ID is available on hover and to accessibility. Metadata text is selectable for standard copy; the metadata has no copy action. The payload has its own copy action, which copies the complete formatted JSON and shows a brief confirmation only after the copy succeeds.

Mark a known fresh request with a new-conversation separator; continuations stay in that conversation, and unknown starts do not get a separator. For complete structured request messages, the server marks repeated blocks only when the prior request is an exact ordered prefix. A client using server deltas renders the observed request snapshot when no usable delta is present; it does not compare request text. Render a delta only if its baseline is still retained in the same subscription with no intervening gap or local Clear. The original observed payload remains available for expansion and copying. Hiding repeated context is not truncation. Show actual truncation and incomplete capture separately; a gap marker is neither and never starts a conversation.

For OpenCode requests with verified spans, the server compares only the exact common leading complete blocks of consecutive requests in the same conversation. A partial or unindexed tail does not invalidate earlier verified blocks; always show the remaining observed text. A shortened reply does not invalidate the request baseline. Never imply that new content outside the capture limit was received. Parse complete tool JSON per block; keep a partial tool JSON block literal rather than parsing fragments within it.

Recall appears in Overview and its own tab. Its request and reply use the same call ID and show the actual [Recall](memory.md) query and the successful retrieval text prepared for voice, subject to the monitor's usual filtering and limits. A successful empty search has an empty reply. Fallback speech is not a retrieval result, and a monitor reply does not acknowledge playback.

Payload display is readable text, not a copy format. Quotes, newlines, and literal backslashes in prose are preserved. Show valid JSON objects and arrays as structure, including independently recognizable JSON within OpenCode message and tool text. Do not reinterpret malformed fragments or ordinary prose. Decoding is bounded to two nested string levels and 64 KiB of input per text. The expand control exposes the full observed display; the copy action always uses the complete original payload.

## Persistence and idempotency

The feed is bounded and live-only: persist no monitor events or subscription history and replay none. The window may retain entries already displayed while that same instance and window remain open, with any gap visible. Closing the window, changing credentials, or changing instance clears private monitor UI data. Subscription identity is not an idempotency or replay mechanism.

The macOS monitor window's Clear action resets all retained events, gaps, and display baselines without changing subscription demand. While the window is open, including when minimized, `GET http://127.0.0.1:47873/v1/model-monitor` returns a snapshot of all retained events across tabs in arrival order, with duplicate gap markers merged and per-buffer dropped counts. Pass `?component=opencode_context` or another exact component ID to select its events and applicable gaps; unknown IDs match no events. Each event contains the original observed `payload`, not the display preview, delta, or formatted text. Upstream capture limits and redaction still apply. Clear also clears the snapshot; closing stops the listener. The endpoint uses no credentials and is readable by any local process; it must not bind an external address, enable CORS, or cache responses.

## Failure and recovery

On WebSocket disconnect, discard queued transport frames, mark a visible gap, and resubscribe after reconnect while the same window remains open. Ordinary source or writer loss is nonterminal: report a visible gap and continue the subscription if delivery can resume. If the server retires a subscription because bounded delivery fails, it sends `gap` followed by `error` with code `subscription_ended`; that subscription does not automatically restart. The user may retry manually or close and reopen the monitor.

Diagnose monitor loss with bounded, coalesced metadata-only logs. Runner distinguishes queue overflow, upload timeout, network failure, and HTTP rejection; the server distinguishes ingress rejection, source queue overflow, and writer admission drops; the client distinguishes connection interruption, sequence discontinuity, and an explicit server gap. Log fixed reason codes, counts, applicable correlation IDs, and status or expected/received sequence where relevant. Never log observed text, tool content, credentials, or raw messages or transport bodies.

## Implementation locations

The existing WebSocket endpoint and routing are implemented in [client WebSocket control](../../../internal/control/client_ws.go); authentication is enforced by [control auth](../../../internal/control/auth.go). This identifies current transport code only, not a monitor implementation.

## Verification obligations

Verify Settings opens an independent monitor window, subscription acknowledgement precedes events, sequence and gap presentation, unsubscribe on close, reconnect gap and resubscription, bounded live-only behavior, owner-only upgrade authorization, and unchanged voice and durable `/v1/events` behavior. Verify fresh versus unknown boundaries, append-only display and fallback across gaps or changed snapshots, unchanged copy, independent truncation and incomplete markers, and metadata-only loss diagnostics. The UI must not claim token streaming, raw Worker provider requests, or complete coverage. Follow the [acceptance boundary](../../development.md#evidence-and-acceptance).

For OpenCode, verify consecutive requests with a long tool result, a cropped tool block, UTF-8 boundaries, and unchanged full view and copy.
