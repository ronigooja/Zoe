# Model activity monitor

## Purpose and boundary

Approved target, not a claim of current implementation, deployment or acceptance. A Mac client Settings entry opens an independent live-only Zoe model monitor window. The monitor observes model activity events; it does not provide voice, which remains gateway-owned. It uses the authenticated `/v1/ws` connection shared with [Client MCP](client-mcp.md), under the existing owner authorization of the WebSocket upgrade. Monitor and MCP have separate per-channel demand: opening or closing the monitor must not change MCP subscription/use or its connection demand. It sends no credentials in frames. The transport contract is [Client WebSocket](client-ws.md).

The monitor is observational, not a complete trace. It does not promise true token streaming for models that do not stream, raw provider envelopes, or complete event coverage. It does not change the durable `GET /v1/events` contract. Events must not expose protocol or authorization material or configuration credentials. Existing components do not include arbitrary tool arguments or tool output. Prompt and model text can still contain sensitive information; redaction is best-effort and is not a guarantee that sensitive content is removed.

## Inputs and outputs

The monitor uses channel `model_monitor`. Client frames are:

```json
{"channel":"model_monitor","type":"subscribe","subscription_id":"..."}
{"channel":"model_monitor","type":"unsubscribe","subscription_id":"..."}
```

Server frames are:

```json
{"channel":"model_monitor","type":"subscribed|unsubscribed|event|gap|error","subscription_id":"...","sequence":1,"event":{"component":"...","call_id":"...","time":"RFC3339","type":"request|response|error|tool_call|tool_result","payload":{},"truncated":false,"incomplete":false,"conversation_id":"...","conversation_start":true},"error":{"code":"..."}}
```

Fields not applicable to a frame type are omitted. `event.payload` is optional JSON. `truncated` means an observation exceeded a capture limit; `incomplete` means the source could not observe all applicable content. Both may apply. `error` carries a code. An accepted subscription is acknowledged with `subscribed` before its events. Event `sequence` starts at 1 for each subscription and increases within it. The client visibly highlights a `gap` and any sequence discontinuity; it must not imply missing events can be recovered.

An event too large for one transport frame is sent as ordered `event_chunk` frames with the same channel and subscription ID, a base64 `data` slice of the serialized event frame, and a `final` boolean. Other channels can interleave. The client assembles these slices only for its current subscription and handles the reconstructed event once on `final`. Discard partial assembly on a gap or subscription end. Chunking does not change the event sequence, payload or capture flags, or raise the shared transport frame limit.

Conversation metadata is optional across all components. An opaque `conversation_id` is scoped to the component; `conversation_start` appears on a request only when the producer knows it starts without continuing earlier model state. A retry, task change, elapsed time, or matching text does not establish a boundary. Unknown boundaries stay unknown. On ingress, `request_messages`, when present, is a complete ordered, filtered representation of the observed request messages suitable for exact comparison. The monitor never changes model input or makes additional model calls to produce this metadata.

For a fresh OpenCode session created by Zoe, Runner supplies the fresh-start fact with the run binding before the initial prompt. The server marks the OpenCode request only when that binding matches the plugin's first actual primary send and the same active observation generation. Neither a recovered binding nor the first request seen after joining an existing conversation starts a new one. For Worker polling, establish an empty baseline before the prompt when Runner knows it is starting an empty session; an empty first poll does not establish a loss.

Subscriptions with `include_opencode_context: true` also receive `opencode_context` events. Older clients do not receive them. The host OpenCode plugin observes actual provider sends and replies for sessions bound to current Zoe runs. It publishes ordered instruction and message text, including tool-call and tool-result text only when part of the observed model input or output. OpenCode request payloads also carry the observed `model`, `tools` definitions, and supported generation parameters in `options`, when present. Apply credential filtering to all fields. Do not publish provider envelopes, credentials, transport headers, or usage. Unsupported or incomplete observations are not reconstructed from stored session history; a reference to previous context does not imply earlier context was resent. Missing structure alone is not incomplete capture when the corresponding text was observed.

OpenCode requests may instead carry `request_spans`: ordered, non-overlapping `{role,start,end,complete}` entries pointing into `payload.text` by half-open UTF-8 byte offsets. A span covers message content, not its role label. Verified complete spans may follow unindexed text; keep the unindexed text literal. A partial indexed span can only be the final span at a known capture cut. If boundaries cannot be verified after filtering, omit them. Do not duplicate request text in metadata.

Capture system text from supported provider fields (`system`, `systemInstruction`, `system_instruction`, `instructions`, and privileged message roles). Do not combine conflicting system channels or assign source labels to ambiguous text. Mark unsupported content incomplete while retaining independently readable content.

Capture readable request content in wire order, including Gemini `contents`, Google Interactions input steps, and Anthropic tool messages. Represent opaque reasoning state with a marker, never its private or encrypted content. An observed request attachment uses one unindexed placeholder block (`[Image attachment]`, `[Audio attachment]`, or `[File attachment]`). `payload.attachments` contains ordered `{start,end,kind,media_type?,filename?,data?|reference?}` entries. Offsets cover the standalone placeholder in the selected text, using half-open UTF-8 byte ranges. `kind` is `image`, `audio`, or `file`; each entry has either canonical padded standard base64 `data` of the original inline bytes, or one filtered wire `reference`. Never resolve references or transcode bytes. Invalid or unsafe attachments remain literal placeholders and mark capture incomplete. The live feed, Copy, and local snapshot carry the same selected attachment data, never operational logs or replay history. In the request message, preview images, allow explicit playback for supported audio, and save original bytes only by user action. Show references as text without fetching them.

On a verified OpenCode conversation start, optional `context_sources` labels ranges within complete outbound system or developer spans. It uses the same UTF-8 offsets and carries labels and optional keyed instruction ranges, not another copy of the text. Copy and the local snapshot still use the original selected payload.

Classify the final OpenCode context draft using the `opencode-prompts` preview rules: its selected file takes precedence for the first block, otherwise use the selected agent definition to distinguish `agent system` from `built-in default`. For later blocks, use the model identity heading, instruction metadata, then the `plugin` fallback. These are display labels, not proof of authorship. The plugin that applies a prompt file can mark the block with `metadata["ronigooja.prompts.file"] = {name, digest}`, using SHA-256 of the applied UTF-8 text. Zoe checks the marker against the draft and never loads or applies a prompt file for display. A stale marker or unknown agent definition does not establish a first-block label. Report only unique, non-overlapping matches at line or text-part boundaries in the leading outbound system projection.

The server alone selects the outbound request `payload`. It removes verified repeated leading blocks and sends only the remainder. If there is no usable comparison baseline or the removal cannot be verified, the server sends the current observed body. Comparison state is per subscription and keyed by component and conversation. It advances only for delivered requests and is invalidated across delivery gaps. Verified fresh starts never use an earlier baseline. Complete structured messages require the previous ordered message list to be an exact prefix. For OpenCode, compare only the contiguous leading complete spans up to the first unindexed byte range or incomplete block; rebase retained spans to the sent text. An attachment placeholder does not establish a message boundary: keep the full text of requests with attachments or attachment placeholders and do not use them as a text baseline. Keep the current model and options even when every text block is removed. A shortened reply does not invalidate the request baseline. Removed text is not sent in comparison metadata, and capture flags do not change. There is no separate full request snapshot exposed by the monitor.

Compare OpenCode `tools` independently of text. Send the complete observed array when there is no usable or unambiguous tool baseline. Suppress unchanged arrays. Otherwise send `tool_changes`: `added` and `modified` contain current definitions, `removed` contains tool identities only, and `order` lists current identities when removals and appending additions do not explain the order. An explicitly empty array or a recognized standalone request with no tool channel establishes an empty set. An absent `tools` field is not evidence of removal if legacy or alternate tools, indirect context, or an unsupported request shape are present. Clients render the selected fields without reconstructing prior tools.

## Required behavior

Opening the monitor subscribes; closing its window unsubscribes. Minimizing the window does not unsubscribe. Authorization is limited to the authenticated owner's existing WebSocket upgrade scope; no additional scope or credential is introduced. Channel failure does not change voice or the durable event stream.

## Presentation

Overview is the first tab; component tabs follow in a stable order, in two rows, scrolling horizontally when the window is narrow. Selecting a tab does not change its contents.

The OpenCode tab alone shows `opencode_context`, pairing `Request` and `Reply` by call ID. Its events do not appear in Overview or the Worker tab.

OpenCode request cards show the observed model and explicitly requested reasoning effort in the metadata row. Omit absent values without inferring defaults. Tool definitions and generation parameters are readable structured request content.

Worker request and reply cards identify the Runner-to-OpenCode prompt and the reply read from OpenCode as source information, not as a capture warning. The underlying event flags are unchanged.

The live state (connecting, subscribing, live, idle) is shown in the native window title. The window body shows only states the user must act on or that explain missing data: reconnecting with a gap, ended with Retry, and rejected instance key. Gap markers, server-truncation markers, and the monitor-error and dropped-entry notices remain visible.

Each event card starts with one metadata row: `Request` or `Reply` as words (replies left, requests right), the component name as a pill, applicable model metadata, the time, and a short call ID that is unique among the displayed call IDs; the full call ID is available on hover and to accessibility. A separate row below it is reserved for notices and is omitted when there are none. Metadata text is selectable for standard copy; the metadata has no copy action. The payload has its own copy action, which copies the complete formatted JSON and shows a brief confirmation only after the copy succeeds.

Mark a known fresh request with a new-conversation separator; continuations stay in that conversation, and unknown starts do not get a separator. The client renders the payload it receives without identifying deltas, maintaining comparison state, removing repeated text, or reconstructing earlier content. Show actual truncation and incomplete capture separately; a gap marker is neither and never starts a conversation.

Never imply that new content outside the capture limit was received. Parse complete OpenCode tool JSON per block; keep a partial tool JSON block literal rather than parsing fragments within it.

Recall appears in Overview and its own tab. Its request and reply use the same call ID and show the actual [Recall](memory.md) query and the successful retrieval text prepared for voice, subject to the monitor's usual filtering and limits. A successful empty search has an empty reply. Fallback speech is not a retrieval result, and a monitor reply does not acknowledge playback.

Payload display is readable text, not a copy format. Quotes, newlines, and literal backslashes in prose are preserved. Show valid JSON objects and arrays as structure, including independently recognizable JSON within OpenCode message and tool text. Do not reinterpret malformed fragments or ordinary prose. Expand reveals the same received body; copy uses that payload.

Only a verified OpenCode conversation start shows initial-context groups inline in the Request card, collapsed by default. Group only system prompt text and outbound tool definitions. Show instruction source keys and tool names as independently expandable children. Present legacy `options.functions` under Tools, preserving separate `tools` and `functions` groups when both are present; do not merge by name. Show `outbound system` only for remaining system or developer text with a verified wire boundary; unindexed text stays literal in its original position. Show the user message directly and keep other messages outside the initial-context groups. The first metadata row shows the model and explicit reasoning effort when present; other request options are not displayed on this card and remain in Copy and the local snapshot. Subsequent requests and unknown starts use the regular payload preview. Do not reconstruct context or change the copied payload or local snapshot format.

## Persistence and idempotency

The feed is live-only: persist no monitor events or subscription history and replay none. Do not impose monitor-specific ceilings on captured content, queued events, comparison state, or window history. Queue monitor events in order rather than discarding them on writer contention. The window retains entries already displayed while that same instance and window remain open, with any gap visible. Closing the window, changing credentials, or changing instance clears private monitor UI data. Subscription identity is not an idempotency or replay mechanism.

The macOS monitor window's Clear action resets all retained events and gaps without changing the subscription or server comparison state. While the window is open, including when minimized, `GET http://127.0.0.1:47873/v1/model-monitor` returns a snapshot of all retained events across tabs in arrival order, with duplicate gap markers merged. Pass `?component=opencode_context` or another exact component ID to select its events and applicable gaps; unknown IDs match no events. Each event contains the server-sent `payload`, not the display preview or formatted text. Redaction still applies. Clear also clears the snapshot; closing stops the listener. The endpoint uses no credentials and is readable by any local process; it must not bind an external address, enable CORS, or cache responses.

## Failure and recovery

On WebSocket disconnect, discard queued transport frames, mark a visible gap, and resubscribe after reconnect while the same window remains open. Report actual source or delivery loss as a visible gap and continue the subscription if delivery can resume. A source gap may carry `component` and a fixed `reason`. Show it only on the affected tab and in Overview if that component belongs there; invalidate only the affected component's comparison state. Transport and unscoped gaps remain visible on all tabs. If the server must retire a subscription and the socket is still usable, it sends `gap` followed by `error` with code `subscription_ended`; that subscription does not automatically restart. The user may retry manually or close and reopen the monitor.

Diagnose monitor loss with bounded, coalesced metadata-only logs. Runner distinguishes queue overflow, upload timeout, network failure, and HTTP rejection; the server distinguishes ingress rejection, source queue overflow, and writer admission drops; the client distinguishes connection interruption, sequence discontinuity, and an explicit server gap. Log fixed reason codes, counts, applicable correlation IDs, and status or expected/received sequence where relevant. Never log observed text, tool content, credentials, or raw messages or transport bodies.

## Implementation locations

The existing WebSocket endpoint and routing are implemented in [client WebSocket control](../../../internal/control/client_ws.go); authentication is enforced by [control auth](../../../internal/control/auth.go). This identifies current transport code only, not a monitor implementation.

## Verification obligations

Verify Settings opens an independent monitor window, subscription acknowledgement precedes events, sequence and gap presentation, unsubscribe on close, reconnect gap and resubscription, lossless chunk assembly across the shared frame boundary, live-only behavior, owner-only upgrade authorization, and unchanged MCP, voice and durable `/v1/events` behavior. Verify fresh versus unknown boundaries, server-selected bodies across gaps and changed requests, no reintroduction of omitted text in expanded display, copy, or local API, independent truncation and incomplete markers, and metadata-only loss diagnostics. The UI must not claim token streaming, raw Worker provider requests, or complete coverage. Follow the [acceptance boundary](../../development.md#evidence-and-acceptance).

For OpenCode, verify that the second of two consecutive request frames in one conversation omits the repeated leading blocks, including with a long tool result, a cropped tool block, and UTF-8 boundaries. Verify that complete tool JSON after an unknown or incomplete block renders structurally without altering the preceding literal text or making it eligible for deduplication.
