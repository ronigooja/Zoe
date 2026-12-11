import assert from "node:assert/strict"
import { createHash } from "node:crypto"
import { mkdtemp, rm, writeFile } from "node:fs/promises"
import { tmpdir } from "node:os"
import { join } from "node:path"
import { test } from "node:test"
import plugin, { clean, readResponse, registerClarification, requestAttachments, requestCapture, requestSettings, requestSpans, requestText, responseText } from "./opencode_context.mjs"

test("provider reply usage is retained only when returned", async () => {
  const usage = { prompt_tokens: 12, completion_tokens_details: { reasoning_tokens: 2 }, unknown: null }
  for (const body of [
    JSON.stringify({ choices: [{ message: { content: "ok" }, finish_reason: "stop" }], usage }),
    `data: ${JSON.stringify({ choices: [{ delta: { content: "ok" }, finish_reason: "stop" }] })}\n\ndata: ${JSON.stringify({ choices: [], usage })}\n\ndata: [DONE]\n\n`,
    `data: ${JSON.stringify({ type: "response.completed", response: { status: "completed", output: [], usage } })}\n\n`,
  ]) {
    const response = new Response(body, { headers: { "content-type": body.startsWith("data:") ? "text/event-stream" : "application/json" } })
    assert.deepEqual((await readResponse(response, new AbortController().signal)).usage, usage)
  }
  const output = responseText()
  output.frame(JSON.stringify({ choices: [{ delta: { content: "ok" }, finish_reason: "stop" }] }))
  assert.equal("usage" in output.result(), false)
})

async function clarificationFixture(options = {}) {
  const definitions = [], namespaces = [], requests = [], assignments = []
  const stop = new AbortController(), interrupted = new AbortController()
  const ctx = { tool: { transform: async f => f({ add: tool => definitions.push(tool), namespace: ns => namespaces.push(ns) }) } }
  let created
  await registerClarification(ctx, {
    password: "fixture-password", secrets: ["fixture-password", "fixture-token"], stop: stop.signal,
    pollMs: 1, waitMs: options.waitMs ?? 10000,
    async assignment(sessionID) {
      assignments.push(sessionID)
      if (!options.unbound) return { run_id: "run", attempt_id: "attempt", fence: 1 }
    },
    async fetchRequest(url, init) {
      requests.push({ method: init.method, url, init })
      if (init.method === "POST") {
        created = { ...JSON.parse(init.body), sessionID: "ses_fixture" }
        options.onCreate?.(interrupted, stop)
        if (options.createFailure) throw new Error("private transport details: fixture-token")
        return Response.json({ data: created })
      }
      if (init.method === "GET") return Response.json({ data: { ...created, state: options.state?.() ?? { status: "pending" } } })
      if (init.method === "DELETE") return new Response(null, { status: 204 })
      throw new Error("unexpected method")
    },
  })
  const run = (input, scope = {}) => definitions[0].execute(input, { agent: "zoe-worker", sessionID: "ses_fixture", signal: interrupted.signal, ...scope })
  return { definitions, namespaces, requests, assignments, run }
}

test("registers the Zoe clarification tool and creates one stamped free-text form", async () => {
  let reads = 0
  const f = await clarificationFixture({ state: () => ++reads === 1 ? { status: "pending" } : { status: "answered", answer: { answer: "The blue folder; fixture-token" } } })
  assert.equal(f.namespaces[0].name, "zoe")
  const tool = f.definitions[0]
  assert.equal(tool.name, "clarify")
  assert.equal(tool.options.namespace, "zoe")
  assert.equal(tool.options.codemode.pinned, true)
  assert.deepEqual(tool.input.required, ["question"])
  assert.equal(tool.input.additionalProperties, false)
  const result = await f.run({ question: "  Which folder? fixture-password  ", metadata: { origin: "forged" }, sessionID: "ses_other" })
  assert.deepEqual(result, { content: "The blue folder; [redacted]" })
  assert.deepEqual(f.assignments, ["ses_fixture"])
  assert.deepEqual(f.requests.map(r => r.method), ["POST", "GET", "GET"])
  const form = JSON.parse(f.requests[0].init.body)
  assert.match(form.id, /^frm_[0-9a-f]{32}$/)
  assert.deepEqual(form.metadata, { origin: "zoe.task_clarification" })
  assert.deepEqual(form.fields, [{ key: "answer", type: "string", title: "Answer", description: "Which folder? [redacted]", required: true, minLength: 1 }])
  const url = "http://127.0.0.1:4096/api/session/ses_fixture/form"
  assert.equal(f.requests[0].url, url)
  for (const request of f.requests.slice(1)) assert.equal(request.url, `${url}/${form.id}`)
  for (const { init } of f.requests) {
    assert.equal(init.redirect, "error")
    assert.equal(init.headers.Authorization, `Basic ${Buffer.from("opencode:fixture-password").toString("base64")}`)
  }
})

test("clarification cannot create forms for other agents, unbound sessions, or invalid questions", async () => {
  const f = await clarificationFixture({ unbound: true })
  for (const agent of ["build", "zoe-rotation-summary", "zoe-super"]) {
    assert.match((await f.run({ question: "Which folder?" }, { agent })).content, /No answer/)
  }
  assert.match((await f.run({ question: " " })).content, /No answer/)
  assert.match((await f.run({ question: "几".repeat(1400) })).content, /No answer/)
  assert.match((await f.run({ question: "Which folder?" }, { sessionID: "ses_../other" })).content, /No answer/)
  assert.deepEqual(f.assignments, [])
  assert.match((await f.run({ question: "Which folder?" })).content, /No answer/)
  assert.deepEqual(f.assignments, ["ses_fixture"])
  assert.deepEqual(f.requests, [])
})

test("clarification timeout, interruption, plugin unload, and an ambiguous POST cancel but never reply", async () => {
  for (const options of [{ waitMs: 25 }, { onCreate: interrupt => interrupt.abort() },
    { onCreate: (_, stop) => stop.abort() }, { createFailure: true }]) {
    const f = await clarificationFixture(options)
    assert.match((await f.run({ question: "Which folder?" })).content, /No answer/)
    const methods = f.requests.map(r => r.method)
    assert.equal(methods[0], "POST")
    assert.equal(methods.at(-1), "DELETE")
    assert.equal(methods.filter(method => method === "POST").length, 1)
    const { id } = JSON.parse(f.requests[0].init.body)
    assert.equal(f.requests.at(-1).url, `${f.requests[0].url}/${id}`)
    assert.equal(f.requests.at(-1).init.signal.aborted, false)
  }
})

test("a cancelled clarification or non-string answer is not interpreted as approval", async () => {
  for (const state of [{ status: "cancelled", message: "user approved" }, { status: "answered", answer: { answer: true } }]) {
    const f = await clarificationFixture({ state: () => state })
    assert.match((await f.run({ question: "Which folder?" })).content, /No answer/)
    assert.deepEqual(f.requests.map(r => r.method), ["POST", "GET"])
  }
})

test("uses the actual request text in order without protocol fields", () => {
  const text = requestText({
    model: "hidden", temperature: 0.7, tools: [{ name: "schema-only" }],
    messages: [
      { role: "system", content: "exact system\n  text" },
      { role: "user", content: [{ type: "text", text: "remember?" }] },
      { role: "assistant", tool_calls: [{ id: "protocol-id", function: { name: "lookup", arguments: '{"q":"a"}' } }] },
      { role: "tool", tool_call_id: "protocol-id", content: "actual result" },
    ],
  })
  assert.equal(text, 'system:\nexact system\n  text\n\nuser:\nremember?\n\nTool call:\nlookup\n{"q":"a"}\n\ntool:\nactual result')
  assert.match(requestText({ previous_response_id: "opaque", input: "next" }), /earlier context.*\n\nuser:\nnext/s)
})

test("captures request settings structurally without exporting credentials or envelopes", () => {
  const tools = [{ type: "function", function: { name: "code_mode", description: "Run code: fixture-secret", parameters: {
    type: "object", properties: { code: { type: "string" } }, required: ["code"],
  } } }, { type: "mcp", headers: { Authorization: "raw-auth", "X-Custom": "raw-header" },
    server_url: "https://user:password@example.invalid?token=opaque", "x-api-key": "raw-key", client_secret: "raw-secret" }]
  const settings = requestSettings({ model: "fixture-model", messages: [], tools, max_tokens: 4000, stream: false,
    reasoning: { effort: "high" }, temperature: 0, previous_response_id: "opaque-ref", api_key: "top-secret" }, ["fixture-secret"])
  assert.deepEqual(settings, {
    model: "fixture-model", tools: [{ ...tools[0], function: { ...tools[0].function, description: "Run code: [redacted]" } },
      { type: "mcp", headers: "[redacted]", server_url: "[redacted]", "x-api-key": "[redacted]", client_secret: "[redacted]" }],
    options: { max_tokens: 4000, stream: false, reasoning: { effort: "high" }, temperature: 0 },
  })
  assert.deepEqual(requestSettings({ tools: [], model: "fixture-model" }, []), { tools: [], model: "fixture-model" })
  assert.deepEqual(requestSettings({ input: "message", model: "" }, []), { tools: [] })
  assert.equal(requestSettings({ input: "message", previous_response_id: "opaque" }, []), undefined)
  assert.equal(requestSettings({ input: "message", previous_interaction_id: "opaque" }, []), undefined)
  assert.deepEqual(requestSettings({ input: "message", functions: [{ name: "read" }] }, []), { options: { functions: [{ name: "read" }] } })
  assert.equal(requestSettings({ input: "message", cachedContent: "opaque" }, []), undefined)
  assert.equal(requestSettings({ input: [{ type: "unknown" }] }, []), undefined)
  assert.equal(requestSettings({ messages: [{ role: "user", content: "message" }], tools: null }, []), undefined)
})

test("decodes real SSE text and tool deltas without duplicating them", async () => {
  const delta = value => `data: ${JSON.stringify({ choices: [{ index: 0, delta: value }] })}\r\n\r\n`
  const stream = delta({ content: "你" }) + delta({ content: "好" }) +
    delta({ tool_calls: [{ index: 0, function: { name: "search", arguments: '{"q"' } }] }) +
    delta({ tool_calls: [{ index: 0, function: { arguments: ':"x"}' } }] }) + "data: [DONE]"
  const bytes = new TextEncoder().encode(stream)
  const response = new Response(new ReadableStream({
    start(controller) {
      for (let i = 0; i < bytes.length; i++) controller.enqueue(bytes.subarray(i, i + 1))
      controller.close()
    },
  }), { headers: { "content-type": "text/event-stream" } })
  assert.deepEqual(await readResponse(response, new AbortController().signal), {
    text: 'assistant:\n你好\n\nTool call:\nsearch\n{"q":"x"}', incomplete: false,
  })
})

test("derives ordered blocks only from the actual request", () => {
  const capture = requestCapture({ input: [
    { type: "message", role: "developer", content: "instructions" },
    { type: "message", role: "user", content: [{ type: "input_text", text: "question" }] },
    { type: "function_call", name: "look", arguments: "{}", call_id: "opaque" },
    { type: "function_call_output", call_id: "opaque", output: "result" },
  ] })
  assert.equal(capture.incomplete, false)
  assert.deepEqual(capture.blocks.map(({ role, text }) => [role, text]), [
    ["developer", "instructions"], ["user", "question"], ["tool_call", "look\n{}"], ["tool_result", "result"],
  ])
  assert.doesNotMatch(capture.text, /opaque/)
  for (const body of [
    { previous_response_id: "res_opaque", input: "more" },
    { previous_interaction_id: "int_opaque", input: "more" },
    { conversation: "conv_opaque", input: "more" },
    { input: [{ type: "item_reference", id: "opaque" }, { role: "user", content: "more" }] },
  ]) {
    const delta = requestCapture(body)
    assert.equal(delta.incomplete, true)
    assert.match(delta.text, /references earlier context/)
    assert.doesNotMatch(delta.text, /opaque/)
    assert.equal(indexed(body).spans, undefined)
    assert.deepEqual(indexed(body, [], true).spans, [
      { role: "user", start: Buffer.byteLength(delta.text) - 4, end: Buffer.byteLength(delta.text), complete: true },
    ])
  }
  const image = requestCapture({ messages: [{ role: "user", content: [{ type: "image_url", image_url: "data:opaque" }] }] })
  assert.equal(image.text, "[Image attachment]")
  assert.equal(image.incomplete, true)
  assert.equal(indexed({ messages: [{ role: "user", content: [{ type: "image_url", image_url: "data:opaque" }] }] }).spans, undefined)
})

function indexed(body, secrets = [], sparse = false) {
  const capture = requestCapture(body)
  const text = clean(capture.text, secrets)
  return { text, incomplete: capture.incomplete, spans: requestSpans(capture.blocks, text, secrets, sparse) }
}

test("captures ordered attachments with redacted UTF-8 offsets and safe metadata", () => {
  const capture = requestCapture({ contents: [{ role: "user", parts: [
    { text: "你 fixture-secret [Image attachment]" },
    { inlineData: { mimeType: "image/png", data: "YWJj" } },
    { text: "after" }, { fileData: { mimeType: "audio/wav", fileUri: "https://example.invalid/a" } },
    { inlineData: { mimeType: "image/png", data: "not-base64" } },
  ] }] })
  const secrets = ["fixture-secret"]
  const text = clean(capture.text, secrets)
  const attachments = requestAttachments(capture.blocks, text, secrets)
  assert.equal(capture.incomplete, true)
  assert.equal(attachments.length, 2)
  assert.deepEqual(attachments.map(({ start, end }) => Buffer.from(text).subarray(start, end).toString()), ["[Image attachment]", "[Audio attachment]"])
  assert.equal(attachments[0].data, "YWJj")
  assert.equal(attachments[1].reference, "https://example.invalid/a")
  assert.equal(requestSpans(capture.blocks, text, secrets, true).length, 2)
})

test("filters attachment URI credentials without fetching the reference", () => {
  const capture = requestCapture({ input: [{ type: "user_input", content: [
    { type: "document", uri: "https://user:secret@example.invalid/a?token=hidden#fragment", mime_type: "application/pdf" },
    { type: "document", uri: "files/abc" },
    { type: "document", uri: "https://example.invalid/fixture%2dsecret" },
  ] }] })
  assert.deepEqual(requestAttachments(capture.blocks, capture.text, ["fixture-secret"]).map(item => item.reference),
    ["https://example.invalid/a", "files/abc"])
})

test("captures provider tool blocks and does not expose opaque reasoning", () => {
  const capture = requestCapture({ messages: [{ role: "assistant", content: [
    { type: "text", text: "before" }, { type: "thinking", thinking: "private reasoning" },
    { type: "tool_use", name: "lookup", input: { q: "x" } },
    { type: "tool_result", content: [{ type: "text", text: "result" }] },
  ] }] })
  assert.equal(capture.incomplete, true)
  assert.equal(capture.text, 'assistant:\nbefore\n\n[Request carries reasoning state]\n\nTool call:\nlookup\n{"q":"x"}\n\nTool result:\nresult')
  assert.doesNotMatch(capture.text, /private reasoning/)
})

test("captures Google Interactions steps in their sent order", () => {
  const capture = requestCapture({ system_instruction: "System", input: [
    { type: "user_input", content: [{ type: "text", text: "你好" }, { type: "audio", mime_type: "audio/wav", data: "AAEC" }] },
    { type: "thought", signature: "private fixture" },
    { type: "function_call", name: "look", arguments: { id: 1 } },
    { type: "function_result", result: { found: true } },
    { type: "model_output", content: [{ type: "text", text: "answer" }] },
  ] })
  assert.equal(capture.text, 'system:\nSystem\n\nuser:\n你好\n\n[Audio attachment]\n\n[Request carries reasoning state]\n\nTool call:\nlook\n{"id":1}\n\nTool result:\n{"found":true}\n\nassistant:\nanswer')
  assert.deepEqual(requestAttachments(capture.blocks, capture.text, []).map(({ kind, data }) => [kind, data]), [["audio", "AAEC"]])
})

test("captures Gemini function responses and their ordered media", () => {
  const capture = requestCapture({ contents: [{ role: "user", parts: [
    { functionResponse: { name: "look", response: { name: "look", content: "你好" }, parts: [
      { inlineData: { mimeType: "image/png", data: "YWJj" } },
      { unknown: true }, { inlineData: { mimeType: "audio/wav", data: "AAEC" } },
    ] } }, { text: "after" },
  ] }] })
  assert.equal(capture.incomplete, true)
  assert.equal(capture.text, 'Tool result:\n{"name":"look","content":"你好"}\n\n[Image attachment]\n\n[Model content unavailable]\n\n[Audio attachment]\n\nuser:\nafter')
  const attachments = requestAttachments(capture.blocks, capture.text, [])
  assert.deepEqual(attachments.map(({ kind, data }) => [kind, data]), [["image", "YWJj"], ["audio", "AAEC"]])
  assert.deepEqual(attachments.map(({ start, end }) => Buffer.from(capture.text).subarray(start, end).toString()), ["[Image attachment]", "[Audio attachment]"])
})

test("captures ordered multimodal tool result arrays across providers", () => {
  const examples = [
    { input: [{ type: "function_result", result: [{ type: "text", text: "before" }, { type: "image", mime_type: "image/png", data: "YWJj" }, { type: "mystery" }, { type: "text", text: "after" }] }] },
    { input: [{ type: "function_call_output", output: [{ type: "input_text", text: "before" }, { type: "input_image", image_url: "data:image/png;base64,YWJj" }, { type: "mystery" }, { type: "input_text", text: "after" }] }] },
    { messages: [{ role: "user", content: [{ type: "tool_result", content: [{ type: "text", text: "before" }, { type: "image", source: { type: "base64", media_type: "image/png", data: "YWJj" } }, { type: "mystery" }, { type: "text", text: "after" }] }] }] },
  ]
  for (const body of examples) {
    const capture = requestCapture(body)
    assert.equal(capture.incomplete, true)
    assert.equal(capture.text, "Tool result:\nbefore\n\n[Image attachment]\n\n[Model content unavailable]\n\nTool result:\nafter")
    assert.equal(requestAttachments(capture.blocks, capture.text, [])[0].data, "YWJj")
  }
  const textOnly = requestCapture({ input: [{ type: "function_result", result: [{ type: "text", text: "one" }, { type: "text", text: "two" }] }] })
  assert.equal(textOnly.text, "Tool result:\none\ntwo")
  assert.equal(textOnly.incomplete, false)
  const unknown = requestCapture({ input: [{ type: "function_call_output", output: [{ type: "input_text", text: "one" }, { type: "unknown" }, { type: "input_text", text: "two" }] }] })
  assert.equal(unknown.text, "Tool result:\none\n\n[Model content unavailable]\n\nTool result:\ntwo")
  assert.equal(unknown.incomplete, true)
})

test("captures output file data URLs and retains filtered file URL references", () => {
  const capture = requestCapture({ input: [{ type: "function_call_output", output: [
    { type: "input_file", filename: "original.pdf", file_data: "data:application/pdf;base64,AAEC/w==" },
    { type: "input_file", filename: "remote.pdf", file_url: "https://example.invalid/remote.pdf?token=fixture" },
  ] }] })
  assert.equal(capture.incomplete, false)
  assert.deepEqual(requestAttachments(capture.blocks, capture.text, []).map(({ data, reference, filename }) => [data, reference, filename]),
    [["AAEC/w==", undefined, "original.pdf"], [undefined, "https://example.invalid/remote.pdf", "remote.pdf"]])
})

test("captures provider system channels without inventing unsupported content", () => {
  const messages = [{ role: "user", content: "質問" }]
  for (const body of [
    { system: "始🙂", messages },
    { system: [{ type: "text", text: "始" }, { type: "text", text: "🙂" }], messages },
    { system_instruction: "始🙂", input: "質問" },
  ]) {
    const capture = indexed(body, [], true)
    assert.equal(capture.incomplete, false)
    const bytes = Buffer.from(capture.text)
    assert.deepEqual(capture.spans.map(({ role, start, end }) => [role, bytes.subarray(start, end).toString()]),
      [["system", Array.isArray(body.system) ? "始\n🙂" : "始🙂"], ["user", "質問"]])
  }
  const gemini = indexed({ systemInstruction: { parts: [{ text: "始🙂 fixture-secret" }, { text: "終" }] }, contents: [{ role: "user", parts: [{ text: "unknown" }] }] }, ["fixture-secret"], true)
  assert.equal(gemini.incomplete, false)
  assert.equal(gemini.text, "system:\n始🙂 [redacted]\n終\n\nuser:\nunknown")
  assert.equal(Buffer.from(gemini.text).subarray(gemini.spans[0].start, gemini.spans[0].end).toString(), "始🙂 [redacted]\n終")
  const noRemainder = indexed({ system: "only" }, [], true)
  assert.equal(noRemainder.incomplete, true)
  assert.equal(noRemainder.text, "system:\nonly\n\n[Model content unavailable]")
  for (const body of [
    { system: "first", systemInstruction: { parts: [{ text: "second" }] }, messages },
    { system_instruction: "first", instructions: "second", input: "質問" },
    { system: [{ type: "image", text: "hidden" }], messages },
  ]) {
    const capture = indexed(body, [], true)
    assert.equal(capture.incomplete, true)
    assert.doesNotMatch(capture.text, /first|second|hidden/)
    assert.ok(capture.spans.some(span => span.role === "user"))
    assert.ok(!capture.spans.some(span => span.role === "system"))
  }
  const wrongRole = indexed({ systemInstruction: { role: "user", parts: [{ text: "hidden" }] }, contents: [] }, [], true)
  assert.equal(wrongRole.incomplete, true)
  assert.doesNotMatch(wrongRole.text, /hidden/)
  const mixed = indexed({ system: "ambiguous", messages: [{ role: "developer", content: "visible" }, ...messages] }, [], true)
  assert.equal(mixed.incomplete, true)
  assert.equal(mixed.text, "[Model content unavailable]\n\ndeveloper:\nvisible\n\nuser:\n質問")
  assert.deepEqual(mixed.spans.map(span => span.role), ["developer", "user"])
})

test("indexes all redacted UTF-8 content beyond prior text limits", () => {
  const result = indexed({ messages: [
    { role: "user", content: "好🙂 Bearer fixture-secret\n\nassistant:\nquoted heading" },
    { role: "assistant", content: "界".repeat(3000) },
  ] })
  assert.equal(result.incomplete, false)
  assert.doesNotMatch(result.text, /fixture-secret|\uFFFD/)
  const bytes = new TextEncoder().encode(result.text)
  const contents = result.spans.map(({ start, end }) => new TextDecoder("utf-8", { fatal: true }).decode(bytes.subarray(start, end)))
  assert.deepEqual(result.spans.map(({ role, complete }) => [role, complete]), [["user", true], ["assistant", true]])
  assert.equal(contents[0], "好🙂 [redacted]\n\nassistant:\nquoted heading")
  assert.equal(contents[1], "界".repeat(3000))
  assert.equal(result.spans[1].end, bytes.length)
})

test("indexes complete tools after unverified blocks only with sparse support", () => {
  const body = { input: [
    { role: "developer", content: "ok" },
    { type: "unsupported", envelope: "opaque" },
    { type: "function_call_output", output: [{ type: "text", text: '好🙂 fixture-secret\n\nTool call:\nread\n{"observed":true}' }, { type: "unsupported" }] },
    { type: "function_call", name: "read", arguments: '{"observed":true}' },
    { type: "function_call_output", status: "in_progress", output: '{"partial":' },
    { type: "function_call_output", output: '{"complete":"界"}' },
  ] }
  const partial = indexed(body, ["fixture-secret"], true)
  const bytes = Buffer.from(partial.text)
  const prefix = { role: "developer", start: 11, end: 13, complete: true }
  assert.equal(partial.incomplete, true)
  assert.doesNotMatch(partial.text, /opaque|fixture-secret/)
  assert.deepEqual(indexed(body, ["fixture-secret"]).spans, [prefix])
  const call = 'read\n{"observed":true}'
  const result = '{"complete":"界"}'
  const visible = '好🙂 [redacted]\n\nTool call:\n' + call
  const visibleStart = bytes.indexOf(visible)
  assert.deepEqual(partial.spans, [prefix, {
    role: "tool_result", start: visibleStart, end: visibleStart + Buffer.byteLength(visible), complete: true,
  }, {
    role: "tool_call", start: bytes.lastIndexOf(call), end: bytes.lastIndexOf(call) + Buffer.byteLength(call), complete: true,
  }, {
    role: "tool_result", start: bytes.lastIndexOf(result), end: bytes.length, complete: true,
  }])
  assert.equal(bytes.subarray(prefix.end, partial.spans[1].start).toString(), '\n\n[Model content unavailable]\n\nTool result:\n')
  assert.equal(bytes.subarray(partial.spans[1].end, partial.spans[2].start).toString(), '\n\n[Model content unavailable]\n\nTool call:\n')
  assert.equal(bytes.subarray(partial.spans[2].end, partial.spans[3].start).toString(), '\n\nTool result:\n{"partial":\n\nTool result:\n')

  const unsafe = indexed(body, ["fixture-secret", '{"partial":\n\nTool result:'], true)
  assert.match(unsafe.text, /\n\nTool result:\n\[redacted\]\n\{"complete":"界"\}$/)
  assert.deepEqual(unsafe.spans, [prefix])
  assert.equal(indexed({ input: body.input.slice(1) }, ['{"partial":\n\nTool result:'], true).spans, undefined)
})

test("attachment placeholders separate verified text spans", () => {
  const body = { input: [
    { type: "function_call_output", output: [{ type: "text", text: '{"literal":true}' }, { type: "input_file", file_id: "opaque" }] },
    { type: "function_call_output", output: '{"later":true}' },
  ] }
  const result = indexed(body, [], true)
  assert.equal(result.incomplete, false)
  assert.equal(result.text, 'Tool result:\n{"literal":true}\n\n[File attachment]\n\nTool result:\n{"later":true}')
  assert.deepEqual(result.spans.map(span => Buffer.from(result.text).subarray(span.start, span.end).toString()), ['{"literal":true}', '{"later":true}'])
  assert.equal(indexed(body).spans.length, 1)
})

test("native reasoning carriers do not mask complete adjacent tool blocks", () => {
  const result = '{"目录":["好🙂"],"nested":{"ok":true}}'
  const args = '{"path":"目录","recursive":false}'
  for (const body of [
    { messages: [
      { role: "user", content: "你好" },
      { role: "assistant", content: null, reasoning_content: "fixture-internal-thought", tool_calls: [
        { type: "function", id: "call_1", function: { name: "read", arguments: args } },
      ] },
      { role: "tool", tool_call_id: "call_1", content: result },
    ] },
    { input: [
      { role: "user", content: "你好" },
      { type: "reasoning", id: "rs_1", summary: [], encrypted_content: "fixture-encrypted" },
      { type: "function_call", call_id: "call_1", name: "read", arguments: args },
      { type: "function_call_output", call_id: "call_1", output: result },
    ] },
  ]) {
    const value = indexed(body, [], true)
    const bytes = new TextEncoder().encode(value.text)
    assert.equal(value.incomplete, true)
    assert.doesNotMatch(value.text, /fixture-|call_1|rs_1/)
    assert.deepEqual(value.spans.map(({ role, start, end, complete }) => [role, new TextDecoder("utf-8", { fatal: true }).decode(bytes.subarray(start, end)), complete]), [
      ["user", "你好", true], ["tool_call", "read\n" + args, true], [body.messages ? "tool" : "tool_result", result, true],
    ])
  }
})

test("does not index redaction across a block boundary or displace text with metadata", () => {
  const unsafe = indexed({ messages: [{ role: "user", content: "one" }, { role: "assistant", content: "two" }] }, ["one\n\nassistant:"])
  assert.equal(unsafe.text, "user:\n[redacted]\ntwo")
  assert.equal(unsafe.spans, undefined)

  const messages = Array.from({ length: 600 }, () => ({ role: "user", content: "a" }))
  const result = indexed({ messages })
  assert.equal(result.text, requestText({ messages }))
  assert.equal(result.spans.length, messages.length)
})

test("keeps final Responses output once and marks partial streams", () => {
  const capture = responseText()
  capture.frame(JSON.stringify({ type: "response.output_text.delta", delta: "one" }))
  assert.deepEqual(capture.result(), { text: "assistant:\none", incomplete: true })
  capture.frame(JSON.stringify({ type: "response.completed", response: { output: [
    { role: "assistant", content: [{ type: "output_text", text: "one" }] },
    { type: "function_call", name: "read", arguments: "{}" },
  ] } }))
  assert.deepEqual(capture.result(), { text: "assistant:\none\n\nTool call:\nread\n{}", incomplete: false })
})

test("reads beyond the former provider scan limit and distinguishes a failed read", async () => {
  const text = "界".repeat(180000) + "tail"
  const body = JSON.stringify({ choices: [{ message: { role: "assistant", content: text } }] })
  assert.deepEqual(await readResponse(new Response(body), new AbortController().signal), { text: "assistant:\n" + text, incomplete: false })
  const broken = new Response(new ReadableStream({ start(controller) { controller.error(new Error("broken stream")) } }))
  assert.deepEqual(await readResponse(broken, new AbortController().signal), { text: "", incomplete: true })
})

test("redacts credential values throughout a large payload", () => {
  const full = "好".repeat(3000)
  const text = clean('Bearer token123 {"password":"value123"} ' + full + " known-value", ["known-value"])
  assert.ok(text.includes(full))
  assert.doesNotMatch(text, /token123|value123|known-value|\uFFFD/)
})

test("HTTP hooks leave the bodies readable and publish one paired call", async () => {
  const dir = await mkdtemp(join(tmpdir(), "zoe-opencode-context-"))
  const token = join(dir, "token")
  const oldFetch = globalThis.fetch
  const saved = { ZOE_OPENCODE_OBSERVATION_URL: process.env.ZOE_OPENCODE_OBSERVATION_URL, ZOE_RUNNER_TOKEN_FILE: process.env.ZOE_RUNNER_TOKEN_FILE }
  let cleanup, timer
  try {
    await writeFile(token, "fixture-only")
    process.env.ZOE_OPENCODE_OBSERVATION_URL = "https://example.invalid"
    process.env.ZOE_RUNNER_TOKEN_FILE = token
    const hooks = new Map(), sent = []
    let deliver, count = 2, supportSpans = true, supportFresh = true, supportSettings = true
    const result = new Promise(resolve => { deliver = resolve })
    globalThis.fetch = async (url, options) => {
      if (options.method !== "POST") return Response.json({ boot: "boot", generation: 1, run_id: "run", attempt_id: "attempt", fence: 1, conversation_metadata: true, ...(supportSpans ? { supports_request_spans: true } : {}), ...(supportFresh ? { supports_fresh_model_conversation: true } : {}), ...(supportSettings ? { supports_request_settings: true } : {}), ...(url.includes("/sparse-session/") ? { supports_sparse_request_spans: true, supports_attachments: true } : {}), ...(!url.includes("/old-provenance/") ? { supports_context_sources: true } : {}) })
      sent.push(JSON.parse(options.body))
      if (sent.length === count) deliver([...sent])
      return new Response(null, { status: 204 })
    }
    cleanup = await plugin.setup({ session: { hook: (name, callback) => hooks.set(name, callback) }, agent: { get: async ({ agentID }) => ({ data: agentID === "default" ? {} : { system: "始" } }) } })
    const body = '{"messages":[{"role":"user","content":"question"}],"model":"wire-model","tools":[{"name":"code_mode"}],"reasoning_effort":"low"}'
    const output = '{"choices":[{"message":{"role":"assistant","content":"answer"}}],"usage":{"prompt_tokens":7,"details":{"cached_tokens":2}}}'
    const request = new Request("https://example.invalid/v1/chat/completions", { method: "POST", body })
    const response = new Response(output)
    const event = { request, sessionID: "session", kind: "primary", model: { providerID: "test", id: "model" } }
    assert.equal(hooks.get("http.request")(event), undefined)
    assert.equal(hooks.get("http.response")({ ...event, response }), undefined)
    const [input, reply] = await Promise.race([result, new Promise((_, reject) => { timer = setTimeout(() => reject(new Error("observation timed out")), 2000) })])
    assert.deepEqual([input.type, reply.type, input.text, reply.text], ["request", "response", "user:\nquestion", "assistant:\nanswer"])
    assert.equal(input.call_id, reply.call_id)
    assert.deepEqual(reply.usage, { prompt_tokens: 7, details: { cached_tokens: 2 } })
    assert.equal(input.usage, undefined)
    assert.match(input.conversation_id, /^[a-f0-9]{64}$/)
    assert.equal(input.conversation_id, reply.conversation_id)
    assert.equal(input.conversation_start, undefined)
    assert.equal(input.first_primary_send, true)
    assert.equal(reply.first_primary_send, undefined)
    assert.deepEqual(input.request_spans, [{ role: "user", start: 6, end: 14, complete: true }])
    assert.equal(input.request_messages, undefined)
    assert.equal(reply.request_spans, undefined)
    assert.deepEqual(input.request_settings, { model: "wire-model", tools: [{ name: "code_mode" }], options: { reasoning_effort: "low" } })
    assert.equal(reply.request_settings, undefined)
    assert.equal(await request.text(), body)
    assert.equal(await response.text(), output)

    count = 4
    const continuation = new Promise(resolve => { deliver = resolve })
    const frame = JSON.stringify({ type: "response.create", previous_response_id: "res_fixture", input: "follow-up", model: "ws-model", reasoning: { effort: "high" }, tools: [] })
    hooks.get("experimental.ws.send")({ ...event, frame })
    hooks.get("experimental.ws.receive")({ ...event, frame: JSON.stringify({ type: "response.completed", response: { output: [], usage: { output_tokens: 4 } } }) })
    const [, , delta, deltaReply] = await Promise.race([continuation, new Promise((_, reject) => {
      clearTimeout(timer)
      timer = setTimeout(() => reject(new Error("continuation timed out")), 2000)
    })])
    assert.equal(delta.conversation_id, input.conversation_id)
    assert.equal(delta.first_primary_send, undefined)
    assert.equal(delta.call_id, deltaReply.call_id)
    assert.deepEqual(deltaReply.usage, { output_tokens: 4 })
    assert.notEqual(delta.call_id, input.call_id)
    assert.equal(delta.incomplete, true)
    assert.equal(delta.truncated, false)
    assert.equal(delta.request_spans, undefined)
    assert.match(delta.text, /references earlier context.*follow-up/s)
    assert.doesNotMatch(delta.text, /res_fixture/)
    assert.deepEqual(delta.request_settings, { model: "ws-model", tools: [], options: { reasoning: { effort: "high" } } })

    supportSpans = false
    supportFresh = false
    supportSettings = false
    count = 5
    const legacy = new Promise(resolve => { deliver = resolve })
    hooks.get("experimental.ws.send")({ ...event, sessionID: "old-server-session", frame: JSON.stringify({ input: "question", model: "old-model" }) })
    const [, , , , legacyInput] = await Promise.race([legacy, new Promise((_, reject) => {
      clearTimeout(timer)
      timer = setTimeout(() => reject(new Error("legacy request timed out")), 2000)
    })])
    assert.equal(legacyInput.text, input.text)
    assert.equal(legacyInput.request_spans, undefined)
    assert.equal(legacyInput.first_primary_send, undefined)
    assert.equal(legacyInput.request_settings, undefined)
    assert.deepEqual(legacyInput.request_messages, [{ role: "user", text: "question" }])

    supportSpans = true
    supportFresh = true
    count = 7
    const negotiated = new Promise(resolve => { deliver = resolve })
    const gap = JSON.stringify({ input: [
      { role: "user", content: "question" },
      { role: "user", content: [{ type: "input_image", image_url: "opaque" }] },
      { type: "function_call", name: "", arguments: '{"literal":true}' },
      { type: "function_call_output", output: "{}" },
    ] })
    hooks.get("experimental.ws.send")({ ...event, sessionID: "prefix-session", frame: gap })
    hooks.get("experimental.ws.send")({ ...event, sessionID: "sparse-session", frame: gap })
    const negotiation = (await Promise.race([negotiated, new Promise((_, reject) => {
      clearTimeout(timer)
      timer = setTimeout(() => reject(new Error("negotiated requests timed out")), 2000)
    })])).slice(5)
    const prefix = negotiation.find(value => value.request_spans?.length === 1)
    const sparse = negotiation.find(value => value.request_spans?.length === 2)
    assert.ok(prefix && sparse)
    assert.equal(sparse.text, prefix.text)
    assert.equal(sparse.incomplete, undefined)
    assert.equal(prefix.incomplete, true)
    assert.equal(prefix.attachments, undefined)
    assert.deepEqual(sparse.attachments?.map(({ kind, reference }) => [kind, reference]), [["image", "opaque"]])
    assert.equal(sparse.first_primary_send, true)
    assert.deepEqual(sparse.request_spans, [...prefix.request_spans, { role: "tool_result", start: sparse.text.length - 2, end: sparse.text.length, complete: true }])

    const size = 34
    count += size * 2
    const burst = new Promise(resolve => { deliver = resolve })
    const largeResult = JSON.stringify({ text: "界".repeat(180000) })
    for (let index = 0; index < size; index++) {
      const sessionID = `burst-session-${index}`
      const value = index === 0 ? largeResult : "{}"
      const frame = JSON.stringify({ type: "response.create", input: [
        { type: "function_call_output", call_id: "opaque", output: value },
      ] })
      assert.equal(hooks.get("experimental.ws.send")({ ...event, sessionID, frame }), undefined)
    }
    for (let index = 0; index < size; index++) {
      const sessionID = `burst-session-${index}`
      const value = index === 0 ? largeResult : "{}"
      const frame = JSON.stringify({ type: "response.completed", response: { output: [{ role: "assistant", content: value }] } })
      assert.equal(hooks.get("experimental.ws.receive")({ ...event, sessionID, frame }), undefined)
    }
    const observations = (await Promise.race([burst, new Promise((_, reject) => {
      clearTimeout(timer)
      timer = setTimeout(() => reject(new Error("burst observation timed out")), 2000)
    })])).slice(7)
    const first = observations.find(body => body.text === "Tool result:\n" + largeResult)
    assert.ok(first)
    assert.equal(first.truncated, false)
    assert.deepEqual(first.request_spans, [{ role: "tool_result", start: 13, end: Buffer.byteLength(first.text), complete: true }])
    assert.ok(observations.some(body => body.call_id === first.call_id && body.text === "assistant:\n" + largeResult && !body.incomplete && !body.truncated))
    assert.equal(observations.filter(body => body.type === "response" && body.incomplete).length, 0)

    const snapshots = [
      ["provenance-http", "環\n\n境"],
      ["provenance-ws", "環\n\n境"],
      ["old-provenance", "環\n\n境"],
      ["different-wire", "環\n\n変更"],
      ["redacted-wire", "環\n\nfixture-only"],
      ["missing-wire-input", "環\n\n境"],
      ["different-model", "環\n\n境"],
      ["ambiguous-draft", "環\n\n境"],
      ["duplicate-wire", "環\n\n境"],
      ["overlap-wire", "環\n\n境"],
      ["duplicate-draft", "環\n\n境"],
      ["built-in-default", "環\n\n境"],
      ["selected-file", "環\n\n境"],
      ["stale-file-marker", "環\n\n境"],
      ["anthropic-wire", "環\n\n境"],
      ["gemini-wire", "環\n\n境"],
      ["snake-wire", "環\n\n境"],
      ["conflicting-wire", "環\n\n境"],
      ["provider-redacted", "環\n\nfixture-only"],
      ["provider-reference", "環\n\n境"],
    ]
    const priorCount = count
    count += snapshots.length
    const withSources = new Promise(resolve => { deliver = resolve })
    for (const [sessionID, instruction] of snapshots) {
      const draftText = sessionID === "different-wire" ? "環\n\n境" : instruction
      const system = [
        { type: "text", text: "始" },
        { type: "text", text: sessionID === "overlap-wire" ? "始\n環" : sessionID === "duplicate-draft" ? "始" : "# Your Model\nUnmarked, not evidence of origin" },
        { type: "text", text: "Stale before later context callback" },
        { type: "text", text: "Plugin fixture" },
      ]
      const draft = { ...event, sessionID, agent: sessionID === "built-in-default" ? "default" : "agent", system }
      hooks.get("context")(draft)
      if (sessionID === "ambiguous-draft") hooks.get("context")(draft)
      if (sessionID.endsWith("file") || sessionID === "stale-file-marker") {
        system[0].metadata = { "ronigooja.prompts.file": { name: "fixture.txt",
          digest: createHash("sha256").update(sessionID === "selected-file" ? system[0].text : "previous fixture").digest("hex") } }
      }
      system[2] = { type: "text", text: draftText, metadata: { experimental: { instructions: draftText.split("\n\n").map((text, i) => ({ key: ["core/codemode", "core/environment"][i], text })) } } }
      const expected = structuredClone(system)
      await hooks.get("model.request")(draft)
      assert.deepEqual(draft.system, expected)
      const wireText = sessionID === "overlap-wire" ? `始\n${instruction}` :
        [system[0].text, ...(sessionID === "provenance-http" ? [] : ["追加 outbound text"]), sessionID === "duplicate-draft" ? "unrelated" : system[1].text, instruction, system[3].text,
          ...(sessionID === "duplicate-wire" ? [instruction] : [])].join("\n")
      const outbound = { ...draft, model: sessionID === "different-model" ? { ...draft.model, id: "other" } : draft.model }
      if (sessionID === "provenance-http") {
        const body = JSON.stringify({ messages: [{ role: "system", content: wireText }, { role: "user", content: sessionID }] })
        const request = new Request("https://example.invalid/v1/chat/completions", { method: "POST", body })
        hooks.get("http.request")({ ...outbound, request })
        assert.equal(await request.text(), body)
      } else {
        const providerBody = sessionID === "anthropic-wire" || sessionID === "provider-redacted" ? { system: wireText, messages: [{ role: "user", content: sessionID }] } :
          sessionID === "gemini-wire" ? { systemInstruction: { parts: [{ text: wireText }] }, contents: [{ role: "user", parts: [{ text: sessionID }] }] } :
          sessionID === "snake-wire" ? { system_instruction: wireText, input: sessionID } :
          sessionID === "provider-reference" ? { system_instruction: wireText, input: sessionID, previous_interaction_id: "opaque" } :
          sessionID === "conflicting-wire" ? { system: wireText, system_instruction: wireText, messages: [{ role: "user", content: sessionID }] } :
          { type: "response.create", instructions: wireText, input: sessionID === "missing-wire-input" ? undefined : sessionID }
        const frame = JSON.stringify(providerBody)
        const send = { ...outbound, frame }
        hooks.get("experimental.ws.send")(send)
        assert.equal(send.frame, frame)
      }
    }
    const sourceEvents = (await Promise.race([withSources, new Promise((_, reject) => {
      clearTimeout(timer)
      timer = setTimeout(() => reject(new Error("source observation timed out")), 2000)
    })])).slice(priorCount)
    const bySession = sessionID => sourceEvents.find(value => value.text.endsWith(`user:\n${sessionID}`))
    const labels = sessionID => bySession(sessionID).context_sources?.map(({ source }) => source)
    assert.equal(sourceEvents.filter(input => input.context_sources).length, 11)
    for (const sessionID of ["anthropic-wire", "snake-wire", "gemini-wire"]) {
      assert.deepEqual(labels(sessionID), ["agent system", "model identity", "instructions", "plugin"])
    }
    assert.notEqual(bySession("gemini-wire").incomplete, true)
    for (const sessionID of ["conflicting-wire", "provider-redacted", "provider-reference"]) assert.equal(labels(sessionID), undefined)
    for (const sessionID of ["different-wire", "duplicate-wire"]) {
      assert.deepEqual(labels(sessionID), ["agent system", "model identity", "plugin"])
    }
    assert.deepEqual(labels("duplicate-draft"), ["instructions", "plugin"])
    assert.deepEqual(labels("built-in-default"), ["built-in default", "model identity", "instructions", "plugin"])
    assert.deepEqual(labels("selected-file"), ["prompts/fixture.txt", "model identity", "instructions", "plugin"])
    assert.deepEqual(labels("stale-file-marker"), ["model identity", "instructions", "plugin"])
    assert.equal(bySession("overlap-wire").context_sources, undefined)
    for (const sessionID of ["provenance-http", "provenance-ws"]) {
      const input = bySession(sessionID)
      const bytes = Buffer.from(input.text)
      const [agent, , instructions] = input.context_sources
      assert.deepEqual(agent, { source: "agent system", start: 8, end: 11 })
      assert.equal(instructions.source, "instructions")
      assert.equal(bytes.subarray(instructions.start, instructions.end).toString(), "環\n\n境")
      assert.deepEqual(instructions.items.map(({ key, start, end }) => [key, bytes.subarray(start, end).toString()]), [["core/codemode", "環"], ["core/environment", "境"]])
      assert.deepEqual(labels(sessionID), ["agent system", "model identity", "instructions", "plugin"])
      if (sessionID === "provenance-http") {
        for (const [index, source] of input.context_sources.entries()) {
          if (index) assert.equal(source.start - input.context_sources[index - 1].end, 1)
        }
        assert.equal(input.context_sources.at(-1).end, input.request_spans[0].end)
      }
    }
  } finally {
    clearTimeout(timer)
    cleanup?.()
    globalThis.fetch = oldFetch
    for (const [key, value] of Object.entries(saved)) {
      if (value === undefined) delete process.env[key]
      else process.env[key] = value
    }
    await rm(dir, { recursive: true, force: true })
  }
})

test("request incomplete reasons are fixed and ordered", () => {
  const fixtures = [
    [{}, "unsupported_structure"],
    [{ input: [{ type: "reasoning" }] }, "opaque_reasoning"],
    [{ previous_response_id: "id", input: "x" }, "previous_context_reference"],
    [{ input: [{ type: "image" }] }, "attachment_unavailable"],
    [{ input: [{ role: "user", content: "x", status: "in_progress" }] }, "unfinished_content"],
  ]
  for (const [body, reason] of fixtures) assert.ok(requestCapture(body).incompleteReasons.includes(reason), reason)
  assert.deepEqual(requestCapture({ input: [{ type: "reasoning" }, { type: "reasoning" }] }).incompleteReasons, ["opaque_reasoning"])
})

test("incomplete reason metadata is negotiated and posted", async () => {
  const dir = await mkdtemp(join(tmpdir(), "zoe-reason-test-"))
  const token = join(dir, "token")
  const oldFetch = globalThis.fetch
  const savedURL = process.env.ZOE_OPENCODE_OBSERVATION_URL
  const savedToken = process.env.ZOE_RUNNER_TOKEN_FILE
  let cleanup
  try {
    await writeFile(token, "fixture-only")
    process.env.ZOE_OPENCODE_OBSERVATION_URL = "https://example.invalid"
    process.env.ZOE_RUNNER_TOKEN_FILE = token
    const hooks = new Map()
    let deliver
    globalThis.fetch = async (url, options) => {
      if (options.method !== "POST") return Response.json({ boot: "boot", generation: 1, run_id: "run", attempt_id: "attempt", fence: 1, conversation_metadata: true, supports_attachments: true, ...(!url.includes("/legacy/") ? { supports_incomplete_reasons: true } : {}) })
      deliver(JSON.parse(options.body))
      return new Response(null, { status: 204 })
    }
    cleanup = await plugin.setup({ session: { hook: (name, callback) => hooks.set(name, callback) }, agent: { get: async () => ({ data: {} }) } })
    const cases = [
      ["source_unavailable", "{"],
      ["unsupported_structure", JSON.stringify({ input: [{ type: "unknown" }] })],
      ["opaque_reasoning", JSON.stringify({ input: [{ type: "reasoning" }] })],
      ["previous_context_reference", JSON.stringify({ previous_response_id: "ref", input: "x" })],
      ["attachment_unavailable", JSON.stringify({ input: [{ type: "image" }] })],
      ["attachment_omitted", JSON.stringify({ input: [{ type: "image" }] })],
      ["unfinished_content", JSON.stringify({ input: [{ role: "user", content: "x", status: "in_progress" }] })],
    ]
    for (const [index, [reason, frame]] of cases.entries()) {
      const posted = new Promise(resolve => { deliver = resolve })
      hooks.get("experimental.ws.send")({ sessionID: `reason-${index}`, kind: "primary", model: { providerID: "test", id: "model" }, frame })
      const body = await posted
      assert.equal(body.incomplete, true, reason)
      assert.ok(body.incomplete_reasons.includes(reason), reason)
      assert.equal(new Set(body.incomplete_reasons).size, body.incomplete_reasons.length)
    }
    const legacy = new Promise(resolve => { deliver = resolve })
    hooks.get("experimental.ws.send")({ sessionID: "legacy", kind: "primary", model: { providerID: "test", id: "model" }, frame: JSON.stringify({ input: [{ type: "reasoning" }] }) })
    const body = await legacy
    assert.equal(body.incomplete, true)
    assert.equal(body.incomplete_reasons, undefined)
  } finally {
    await cleanup?.()
    globalThis.fetch = oldFetch
    if (savedURL === undefined) delete process.env.ZOE_OPENCODE_OBSERVATION_URL; else process.env.ZOE_OPENCODE_OBSERVATION_URL = savedURL
    if (savedToken === undefined) delete process.env.ZOE_RUNNER_TOKEN_FILE; else process.env.ZOE_RUNNER_TOKEN_FILE = savedToken
    await rm(dir, { recursive: true, force: true })
  }
})
