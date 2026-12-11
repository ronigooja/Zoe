import { createHash, randomBytes } from "node:crypto"
import { readFile } from "node:fs/promises"
import { setTimeout as delay } from "node:timers/promises"

const encoder = new TextEncoder()
const roles = new Set(["system", "developer", "user", "assistant", "tool", "function"])
const attachmentTypes = new Set(["image", "image_url", "input_image", "input_file", "file", "input_audio"])
const requestAttachmentTypes = new Set([...attachmentTypes, "audio", "document", "video", "output_image", "output_audio"])
const generationKeys = ["temperature", "top_p", "top_k", "min_p", "typical_p", "top_a", "max_tokens",
  "max_completion_tokens", "max_output_tokens", "max_tokens_to_sample", "min_tokens", "n", "seed", "stop", "stop_sequences",
  "stream", "stream_options", "presence_penalty", "frequency_penalty", "repetition_penalty", "logit_bias", "logprobs",
  "top_logprobs", "tool_choice", "parallel_tool_calls", "response_format", "text", "verbosity", "reasoning_effort",
  "reasoning", "thinking", "thinking_budget", "thinkingBudget", "thinking_level", "thinkingLevel", "enable_thinking",
  "generation_config", "generationConfig", "inference_config", "inferenceConfig", "output_config", "outputConfig", "tool_config", "toolConfig",
  "functions", "function_call", "service_tier", "truncation", "include",
  "modalities", "prediction", "audio", "stop_token_ids", "min_length", "max_length", "length_penalty", "repetition_penalty_range"]
const object = value => value !== null && typeof value === "object" && !Array.isArray(value)
const privateKey = /^(?:headers|(?:x[_-])?api[_-]?key|access[_-]?token|refresh[_-]?token|auth[_-]?token|client[_-]?secret|password|secret|authorization|proxy-authorization|cookie|set-cookie)$/i
const endpointKeys = /^(?:url|server[_-]?url|endpoint|base[_-]?url)$/i

// Match the Worker monitor's credential filtering before text leaves OpenCode.
export function clean(text, secrets) {
  for (const secret of secrets) if (secret) text = text.split(secret).join("[redacted]")
  return text.replace(/(bearer\s+|\b(?:api[_-]?key|access[_-]?token|refresh[_-]?token|password|secret|authorization)\b["'\s]*[:=]["'\s]*)[^\s"',;]+|\b(?:sk|ghp|github_pat)_[a-z0-9_-]{8,}\b|\bsk-[a-z0-9_-]{8,}\b/gi, "[redacted]")
}

function cleanValue(value, secrets) {
  if (typeof value === "string") return clean(value, secrets)
  if (Array.isArray(value)) return value.map(item => cleanValue(item, secrets))
  if (!object(value)) return typeof value === "number" && secrets.includes(String(value)) ? "[redacted]" : value
  return Object.fromEntries(Object.entries(value).map(([key, item]) => {
    if (endpointKeys.test(key) && typeof item === "string") {
      try {
        const url = new URL(item)
        if (url.username || url.password || url.search || url.hash) item = "[redacted]"
      } catch {}
    }
    return [clean(key, secrets), privateKey.test(key) ? "[redacted]" : cleanValue(item, secrets)]
  }))
}

export function requestSettings(body, secrets) {
  if (!object(body)) return undefined
  const options = Object.fromEntries(generationKeys.filter(key => Object.hasOwn(body, key)).map(key => [key, body[key]]))
  const fields = {}
  if (typeof body.model === "string" && body.model !== "") fields.model = body.model
  if (Array.isArray(body.tools)) fields.tools = body.tools
  else if (hasKnownEmptyTools(body)) fields.tools = []
  if (Object.keys(options).length) fields.options = options
  return Object.keys(fields).length ? cleanValue(fields, secrets) : undefined
}

function hasKnownEmptyTools(body) {
  if (referencesContext(body) || (body.type !== undefined && body.type !== "response.create") ||
    ["tools", "functions", "functionDeclarations", "function_declarations", "toolsets", "toolset", "tool_resources", "tool_config", "toolConfig", "cachedContent", "cached_content"].some(key => Object.hasOwn(body, key))) return false
  const messages = Array.isArray(body.messages)
  const responses = Array.isArray(body.input) || typeof body.input === "string"
  if (messages === responses || body.contents != null || body.systemInstruction != null || body.system_instruction != null) return false
  if (messages) return body.type === undefined && body.input == null && body.instructions == null && body.messages.every(item => roles.has(item?.role))
  return body.messages == null && body.system == null && (!Array.isArray(body.input) || body.input.every(item =>
    roles.has(item?.role) || ["reasoning", "function_call", "custom_tool_call", "function_call_output", "custom_tool_call_output"].includes(item?.type)))
}

function textOf(value) {
  if (typeof value === "string") return value
  if (!Array.isArray(value)) return ""
  return value.flatMap(part => {
    if (["text", "input_text", "output_text", "refusal"].includes(part?.type)) {
      const text = part.text ?? part.refusal
      return typeof text === "string" ? [text] : []
    }
    if (attachmentTypes.has(part?.type)) return ["[non-text attachment]"]
    return []
  }).join("\n")
}

function toolText(name, args) {
  if (typeof name !== "string" && typeof args !== "string") return ""
  return [name, args].filter(v => typeof v === "string" && v !== "").join("\n")
}

export function requestText(body) {
  return requestCapture(body).text
}

function referencesContext(body) {
  return body.previous_response_id != null || body.previous_interaction_id != null || body.conversation != null ||
    (Array.isArray(body.input) && body.input.some(item => item?.type === "item_reference"))
}

function structuredText(value) {
  if (typeof value === "string") return value
  if (!Array.isArray(value)) return undefined
  const parts = []
  for (const part of value) {
    if (!part || !["text", "input_text", "output_text", "refusal"].includes(part.type)) return undefined
    const text = part.text ?? part.refusal
    if (typeof text !== "string") return undefined
    parts.push(text)
  }
  return parts.join("\n")
}

function providerSystem(body) {
  const keys = ["system", "systemInstruction", "system_instruction"].filter(key => Object.hasOwn(body, key))
  if (!keys.length) return { present: false }
  if (keys.length !== 1 || body.instructions != null || (keys[0] !== "system" && Array.isArray(body.messages)) ||
    (keys[0] !== "system_instruction" && body.input != null) ||
    (keys[0] !== "systemInstruction" && body.contents != null) ||
    [body.messages, body.input].some(items => Array.isArray(items) && items.some(item => systemRole(item?.role)))) return { present: true }
  const key = keys[0], value = body[key]
  let parts
  if (key === "system_instruction") parts = typeof value === "string" ? [value] : undefined
  else if (key === "system" && typeof value === "string") parts = [value]
  else {
    const items = key === "system" ? value : object(value) && (value.role == null || systemRole(value.role)) ? value.parts : undefined
    if (Array.isArray(items) && items.every(part => object(part) && typeof part.text === "string" &&
      (part.type === undefined || (key === "system" && part.type === "text")))) parts = items.map(part => part.text)
  }
  return { present: true, parts }
}

export function requestCapture(body, system = providerSystem(body ?? {}), toolResultParts = true) {
  const chat = Array.isArray(body?.messages)
  const gemini = !chat && Array.isArray(body?.contents)
  const items = chat ? body.messages : gemini ? body.contents : body?.input
  if (typeof items !== "string" && !Array.isArray(items) && !system.present) return { text: undefined, incomplete: true, incompleteReasons: ["unsupported_structure"] }
  const blocks = []
  let incomplete = false
  const incompleteReasons = []
  const mark = reason => { incomplete = true; if (!incompleteReasons.includes(reason)) incompleteReasons.push(reason) }
  const add = (role, text, label = role, verified = true, systemParts) => blocks.push({ role, text, label, verified, systemParts })
  const unavailable = () => {
    mark("unsupported_structure")
    add(null, "[Model content unavailable]", null, false)
  }
  const reasoning = () => {
    mark("opaque_reasoning")
    add(null, "[Request carries reasoning state]", null, false)
  }
  function attachment(part, forcedKind) {
    const source = part.source ?? part.image_url ?? part.input_audio ?? part.file ?? part.inlineData ?? part.inline_data ?? part.fileData ?? part.file_data ?? part
    const obj = object(source) ? source : {}
    const mime = obj.media_type ?? obj.mime_type ?? obj.mimeType ?? part.media_type ?? part.mime_type
    const type = part.type ?? ""
    const kind = forcedKind ?? (type.includes("image") || mime?.startsWith?.("image/") ? "image" :
      type.includes("audio") || mime?.startsWith?.("audio/") ? "audio" : "file")
    const text = `[${kind[0].toUpperCase()}${kind.slice(1)} attachment]`
    const candidate = typeof source === "string" ? source : obj.url ?? obj.uri ?? obj.file_url ?? obj.file_uri ?? obj.fileUri ?? obj.file_id ?? part.file_url ?? part.file_id
    let data = obj.data ?? obj.file_data ?? part.file_data, reference = candidate, mediaType = mime
    const dataURL = typeof data === "string" && data.startsWith("data:") ? data : candidate
    if (typeof dataURL === "string" && dataURL.startsWith("data:")) {
      const match = /^data:([^;,]+)?;base64,([A-Za-z0-9+/]*={0,2})$/.exec(dataURL)
      data = match?.[2]; mediaType ??= match?.[1]; reference = undefined
    }
    if (typeof data !== "string" || !data || !/^[A-Za-z0-9+/]+={0,2}$/.test(data) || data.replace(/=+$/, "").length % 4 === 1 ||
      (data.includes("=") && data.length % 4 !== 0)) data = undefined
    else {
      const canonical = Buffer.from(data, "base64").toString("base64")
      data = canonical.replace(/=+$/, "") === data.replace(/=+$/, "") ? canonical : undefined
    }
    if (typeof reference !== "string" || !reference || reference.startsWith("data:")) reference = undefined
    if (typeof reference === "string" && /^https?:/i.test(reference)) {
      try {
        const url = new URL(reference)
        url.username = url.password = url.search = url.hash = ""
        reference = /[\\\p{Cc}]/u.test(reference) ? undefined : url.href
      } catch { reference = undefined }
    } else if (reference && !/^(?:files\/)?[A-Za-z0-9][A-Za-z0-9_.-]*$/.test(reference)) reference = undefined
    const metadata = { kind, ...(typeof mediaType === "string" ? { media_type: mediaType } : {}),
      ...(typeof (obj.filename ?? part.filename) === "string" ? { filename: obj.filename ?? part.filename } : {}),
      ...(data ? { data } : reference ? { reference } : {}) }
    if (!data && !reference) mark("attachment_unavailable")
    blocks.push({ role: null, label: null, text, verified: false, attachment: metadata })
  }
  function addCall(call, args, status) {
    const text = toolText(call?.name, args)
    const fullyObserved = typeof call?.name === "string" && typeof args === "string"
    const verified = fullyObserved && call.name !== "" && !unfinished(status)
    if (!text && !fullyObserved) return unavailable()
    if (!fullyObserved) mark("unsupported_structure")
    if (unfinished(status)) mark("unfinished_content")
    add("tool_call", text, "Tool call", verified)
  }
  function addText(role, value, label = role, status, privileged = false) {
    const isAttachment = part => requestAttachmentTypes.has(part?.type) || part?.inlineData || part?.inline_data || part?.fileData || part?.file_data
    if (Array.isArray(value) && (value.some(part => isAttachment(part) || ["tool_use", "tool_result", "thinking", "redacted_thinking"].includes(part?.type) || (object(part) && part.type == null)) ||
      (toolResultParts && ["tool", "function", "tool_result"].includes(role) && structuredText(value) === undefined))) {
      let pending = []
      const flush = () => { if (pending.length) { addText(role, pending, label, status, privileged); pending = [] } }
      for (const part of value) {
        if (isAttachment(part)) { flush(); attachment(part) }
        else if (part?.type === "tool_use") { flush(); addCall(part, typeof part.input === "string" ? part.input : object(part.input) ? JSON.stringify(part.input) : undefined, status) }
        else if (part?.type === "tool_result") { flush(); addText("tool_result", part.content, "Tool result", status) }
        else if (object(part?.functionCall)) { flush(); addCall(part.functionCall, object(part.functionCall.args) ? JSON.stringify(part.functionCall.args) : undefined, status) }
        else if (object(part?.functionResponse)) {
          flush()
          const { response, parts } = part.functionResponse
          addText("tool_result", typeof response === "string" || (toolResultParts && Array.isArray(response)) ? response : object(response) ? JSON.stringify(response) : undefined, "Tool result", status)
          if (toolResultParts && parts !== undefined) {
            if (Array.isArray(parts)) { if (parts.length) addText("tool_result", parts, "Tool result", status) }
            else unavailable()
          }
        }
        else if (["thinking", "redacted_thinking"].includes(part?.type) || part?.thought === true) { flush(); reasoning() }
        else if (object(part) && part.type == null && typeof part.text === "string") pending.push({ type: "text", text: part.text })
        else if (structuredText([part]) !== undefined) pending.push(part)
        else { flush(); unavailable() }
      }
      flush()
      if (unfinished(status)) mark("unfinished_content")
      return
    }
    const structured = structuredText(value)
    const verified = !unfinished(status) && structured !== undefined
    const text = structured ?? textOf(value)
    if (!text && !verified) return unavailable()
    const tool = ["tool", "function", "tool_result"].includes(role)
    const fullyObserved = structured !== undefined || (Array.isArray(value) && value.every(part =>
      attachmentTypes.has(part?.type) || structuredText([part]) !== undefined))
    if (!fullyObserved) mark("unsupported_structure")
    if (unfinished(status)) mark("unfinished_content")
    // Preserve the wire's text-part boundaries for exact attribution. A
    // flattened content array alone could hide a changed part boundary.
    const systemParts = privileged && verified && systemRole(role) ? (typeof value === "string" ? [value] :
      value.every(part => ["text", "input_text"].includes(part.type)) ? value.map(part => part.text) : undefined) : undefined
    if (text || tool) add(role, text, label, verified, systemParts)
  }
  const referenced = referencesContext(body)
  if (referenced) {
    mark("previous_context_reference")
    add(null, "[This request references earlier context not sent in this call.]", null, false)
  }
  if (system.present) {
    if (system.parts) {
      const text = system.parts.join("\n")
      if (text) add("system", text, "system", true, system.parts)
    } else unavailable()
  }
  if (chat && (body.input != null || (!system.present && body.instructions != null))) unavailable()
  if ((chat && body.contents != null) || (gemini && (body.input != null || body.instructions != null))) unavailable()
  if (!chat && !system.present && body.instructions != null && body.instructions !== "") addText("system", body.instructions, "system", undefined, typeof body.instructions === "string")
  if (typeof items === "string") {
    add("user", items)
  } else if (!Array.isArray(items)) {
    unavailable()
  } else for (const item of items) {
    if (!chat && ["reasoning", "thought"].includes(item?.type)) { reasoning(); continue }
    if (!chat && item?.type === "item_reference") continue
    if (!chat && ["function_call", "custom_tool_call"].includes(item?.type)) {
      const args = item.arguments ?? item.input
      addCall(item, typeof args === "string" ? args : object(args) && item.type === "function_call" ? JSON.stringify(args) : undefined, item.status)
    } else if (!chat && ["function_call_output", "custom_tool_call_output"].includes(item?.type)) {
      addText("tool_result", item.output, "Tool result", item.status)
    } else if (gemini && ["user", "model"].includes(item?.role) && Array.isArray(item.parts)) {
      addText(item.role === "model" ? "assistant" : "user", item.parts)
    } else if (!chat && ["user_input", "model_output"].includes(item?.type) && Array.isArray(item.content)) {
      addText(item.type === "user_input" ? "user" : "assistant", item.content)
    } else if (!chat && item?.type === "function_result") {
      const result = item.result
      addText("tool_result", object(result) ? JSON.stringify(result) : result, "Tool result")
    } else if (!chat && ["text", "image", "audio", "file"].includes(item?.type)) {
      if (item.type === "text") addText("user", item.text)
      else attachment(item)
    } else if (roles.has(item?.role) && (item.type == null || item.type === "message")) {
      if (item.content != null) addText(item.role, item.content, item.role, item.status, item.refusal == null && item.audio == null && item.tool_calls == null && item.function_call == null)
      else if (item.refusal == null && item.audio == null && item.tool_calls == null && item.function_call == null && item.role !== "assistant") unavailable()
      if (item.reasoning_content != null || item.reasoning != null) reasoning()
      if (item.refusal != null) addText(item.role, item.refusal, item.role, item.status)
      if (item.audio != null) attachment(item.audio, "audio")
      if (Array.isArray(item.tool_calls)) {
        for (const call of item.tool_calls) {
          if (call?.type == null || call.type === "function") addCall(call?.function, call?.function?.arguments, item.status)
          else if (call.type === "custom") addCall(call.custom, call.custom?.input, item.status)
          else unavailable()
        }
      } else if (item.tool_calls != null) unavailable()
      if (item.function_call != null) addCall(item.function_call, item.function_call.arguments, item.status)
    } else {
      unavailable()
    }
  }
  return { text: flattenBlocks(blocks), blocks, incomplete, ...(incompleteReasons.length ? { incompleteReasons } : {}) }
}

const unfinished = status => ["incomplete", "in_progress", "failed", "cancelled"].includes(status)
const blockText = (label, text) => label === null ? text : `${label}:\n${text}`
const flattenBlocks = blocks => blocks.map(({ label, text }) => blockText(label, text)).join("\n\n")

export function requestAttachments(blocks, redacted, secrets) {
  if (!blocks?.length) return undefined
  let offset = 0, bytes = 0
  const attachments = []
  for (const [index, block] of blocks.entries()) {
    const separator = index ? "\n\n" : ""
    const content = clean(blockText(block.label, block.text), secrets)
    const segment = separator + content
    if (!redacted.startsWith(segment, offset)) return undefined
    const start = bytes + encoder.encode(separator).length
    const end = start + encoder.encode(content).length
    if (block.attachment && content === block.text) {
      const { data, reference, media_type, filename, kind } = block.attachment
      const safe = value => typeof value === "string" && clean(value, secrets) === value
      const raw = data && Buffer.from(data, "base64")
      const secretBytes = raw && secrets.some(secret => secret && raw.includes(Buffer.from(secret)))
      let safeReference = reference && safe(reference)
      if (safeReference && /^https?:/.test(reference)) {
        try { safeReference = safe(decodeURIComponent(new URL(reference).pathname)) } catch { safeReference = false }
      }
      if ((data && !secretBytes) || safeReference) attachments.push({ start, end, kind,
        ...(safe(media_type) ? { media_type } : {}), ...(safe(filename) ? { filename } : {}),
        ...(data && !secretBytes ? { data } : { reference }) })
    }
    offset += segment.length
    bytes = end
  }
  return offset === redacted.length && attachments.length ? attachments : undefined
}

export function requestSpans(blocks, redacted, secrets, sparse = false) {
  if (!blocks?.length) return undefined
  const spans = []
  let index = 0, offset = 0, bytes = 0, prefix = 0
  for (; index < blocks.length; index++) {
    const block = blocks[index]
    if (!block.verified && !sparse) break
    const separator = index ? "\n\n" : ""
    const label = block.verified ? `${block.label}:\n` : ""
    const content = clean(block.verified ? block.text : blockText(block.label, block.text), secrets)
    const segment = separator + label + content
    const next = offset + segment.length
    if (!redacted.startsWith(segment, offset) || (next !== redacted.length && !redacted.startsWith("\n\n", next))) break
    const start = bytes + separator.length + label.length
    const end = start + encoder.encode(content).length
    if (block.verified) {
      spans.push({ role: block.role, start, end, complete: true })
      if (prefix === index) prefix++
    }
    offset = next
    bytes = end
  }
  if (index !== blocks.length || offset !== redacted.length) spans.length = prefix
  return spans.length ? spans : undefined
}

const systemRole = role => role === "system" || role === "developer"
const contextItemKey = /^[a-z0-9][a-z0-9._-]*\/[a-z0-9][a-z0-9._/-]*$/u
const promptFileName = /^[A-Za-z0-9][A-Za-z0-9_.-]*\.[tT][xX][tT]$/u

function contextSnapshot(system, agentSystem) {
  if (!Array.isArray(system) || !system.length || system.some(part => part?.type !== "text" || typeof part.text !== "string" || !part.text)) return undefined
  return system.map(({ text, metadata }, index) => {
    if (index === 0) {
      const file = metadata?.["ronigooja.prompts.file"]
      if (typeof file?.name === "string" && promptFileName.test(file.name) && file.digest === createHash("sha256").update(text, "utf8").digest("hex")) {
        return { text, source: `prompts/${file.name}` }
      }
      return { text, source: file != null || agentSystem === undefined ? undefined : agentSystem ? "agent system" : "built-in default" }
    }
    if (text.startsWith("# Your Model")) return { text, source: "model identity" }
    const instructions = metadata?.experimental?.instructions
    if (instructions !== undefined) {
      const items = Array.isArray(instructions) && instructions.length && instructions.every(item => typeof item?.text === "string") &&
        instructions.map(item => item.text).join("\n\n") === text ? instructions.map(({ key, text }) => ({ key, text })) : undefined
      return { text, source: "instructions", items }
    }
    return { text, source: "plugin" }
  })
}

function contextSources(parts, blocks, spans, secrets) {
  if (!parts?.some(part => part.source) || !spans?.length) return undefined
  const wire = []
  for (let index = 0; systemRole(blocks[index]?.role); index++) {
    const block = blocks[index]
    if (!block.systemParts) return undefined
    let offset = 0
    for (const text of block.systemParts) {
      wire.push({ index, offset, text })
      offset += encoder.encode(text).length + 1
    }
  }

  const counts = new Map()
  for (const { text } of parts) counts.set(text, (counts.get(text) ?? 0) + 1)
  const matches = []
  for (const part of parts) {
    if (counts.get(part.text) !== 1) continue
    let match, ambiguous = false
    for (const { index, offset, text } of wire) {
      for (let at = text.indexOf(part.text); at !== -1; at = text.indexOf(part.text, at + 1)) {
        const end = at + part.text.length
        if ((at && text[at - 1] !== "\n") || (end !== text.length && text[end] !== "\n")) continue
        if (match) { ambiguous = true; break }
        const start = offset + encoder.encode(text.slice(0, at)).length
        match = { index, start, end: start + encoder.encode(part.text).length, part }
      }
      if (ambiguous) break
    }
    if (match && !ambiguous) matches.push(match)
  }
  matches.sort((a, b) => a.index - b.index || a.start - b.start)

  const sources = []
  let previousEnd = 0, previousBlock = -1
  for (const [position, match] of matches.entries()) {
    const { index, part } = match
    const next = matches[position + 1]
    const overlaps = (previousBlock === index && previousEnd > match.start) || (next?.index === index && next.start < match.end)
    previousEnd = Math.max(previousBlock === index ? previousEnd : 0, match.end)
    previousBlock = index
    if (overlaps || !part.source) continue
    const span = spans[index]
    const block = blocks[index]
    if (!span?.complete || span.role !== block.role || clean(block.text, secrets) !== block.text ||
      new TextDecoder("utf-8", { ignoreBOM: true }).decode(encoder.encode(block.text)) !== block.text) continue
    const start = span.start + match.start
    const end = span.start + match.end
    if (end > span.end) continue

    const source = { start, end, source: part.source }
    if (part.items?.every(({ key, text }) => typeof key === "string" && contextItemKey.test(key) && clean(key, secrets) === key && text) &&
      new Set(part.items.map(({ key }) => key)).size === part.items.length) {
      let itemStart = start
      source.items = part.items.map(({ key, text }) => {
        const itemEnd = itemStart + encoder.encode(text).length
        const item = { start: itemStart, end: itemEnd, key }
        itemStart = itemEnd + 2
        return item
      })
    }
    if (clean(part.source, secrets) === part.source) sources.push(source)
  }
  return sources.length ? sources : undefined
}

function legacyRequestMessages(blocks, text, secrets) {
  if (!blocks.length || blocks.some(block => !block.verified)) return undefined
  const cleaned = blocks.map(block => ({ ...block, text: clean(block.text, secrets) }))
  if (flattenBlocks(cleaned) !== text) return undefined
  return cleaned.map(({ role, text }) => ({ role, text }))
}

function finalCapture(body) {
  if (Array.isArray(body?.output)) {
    const { text, incomplete } = requestCapture({ input: body.output }, undefined, false)
    return { text, incomplete: incomplete || unfinished(body.status) }
  }
  if (Array.isArray(body?.choices) && body.choices.some(choice => choice?.message)) {
    const { text, incomplete } = requestCapture({ messages: body.choices.flatMap(choice => choice?.message ? [choice.message] : []) }, undefined, false)
    return { text, incomplete: incomplete || body.choices.some(choice => !choice?.message || ["length", "content_filter"].includes(choice?.finish_reason)) }
  }
}

export function responseText() {
  const entries = new Map()
  let final, usage, terminal = false, supported = false, failed = false
  function add(id, field, value, kind) {
    if (typeof value !== "string" || value === "") return
    const part = entries.get(id) ?? { kind, text: "", name: "", args: "" }
    part[field] += value
    entries.set(id, part)
  }
  return {
    frame(payload) {
      if (payload === "[DONE]") { terminal = true; return }
      let body
      try { body = JSON.parse(payload) } catch { failed = true; return }
      const reported = body?.type === "response.completed" ? body.response?.usage : body?.usage
      if (object(reported)) usage = reported
      const direct = finalCapture(body)
      if (direct !== undefined) {
        terminal = supported = true
        final = direct.text
        failed ||= direct.incomplete
        return
      }
      if (Array.isArray(body?.choices)) {
        supported = true
        for (const choice of body.choices) {
          const delta = choice?.delta
          const id = choice?.index ?? 0
          if (choice?.finish_reason != null) terminal = true
          if (["length", "content_filter"].includes(choice?.finish_reason)) failed = true
          add(`${id}:text`, "text", textOf(delta?.content) || delta?.refusal, "assistant")
          for (const call of Array.isArray(delta?.tool_calls) ? delta.tool_calls : []) {
            const key = `${id}:tool:${call.index ?? 0}`
            add(key, "name", call.function?.name, "tool")
            add(key, "args", call.function?.arguments, "tool")
          }
          add(`${id}:function`, "name", delta?.function_call?.name, "tool")
          add(`${id}:function`, "args", delta?.function_call?.arguments, "tool")
        }
        return
      }
      if (body?.error != null) {
        failed = terminal = true
        return
      }
      const id = body?.output_index ?? 0
      switch (body?.type) {
        case "response.output_text.delta":
        case "response.refusal.delta":
          supported = true
          add(`${id}:text:${body.content_index ?? 0}`, "text", body.delta, "assistant")
          break
        case "response.output_item.added":
          supported = true
          if (["function_call", "custom_tool_call"].includes(body.item?.type)) add(`${id}:tool`, "name", body.item.name, "tool")
          break
        case "response.function_call_arguments.delta":
        case "response.custom_tool_call_input.delta":
          supported = true
          add(`${id}:tool`, "args", body.delta, "tool")
          break
        case "response.completed":
        case "response.incomplete": {
          terminal = true
          const captured = finalCapture(body.response)
          if (body.type === "response.incomplete" || captured?.incomplete) failed = true
          final = captured?.text
          if (captured) supported = true
          break
        }
        case "response.failed":
        case "error":
          failed = terminal = true
          break
      }
    },
    done() { return terminal },
    result() {
      const text = final ?? [...entries.values()].map(p => p.kind === "tool" ? `Tool call:\n${toolText(p.name, p.args)}` : `assistant:\n${p.text}`).join("\n\n")
      return { text, incomplete: failed || !supported || !terminal, ...(usage === undefined ? {} : { usage }) }
    },
  }
}

// Read an observer-only clone. Never await cancellation of
// one tee branch: it can wait for the model consumer, which uses the other one.
async function readBody(stream, signal, consume, fatal = false) {
  if (!stream) return true
  const reader = stream.getReader()
  const stop = () => { void reader.cancel().catch(() => {}) }
  signal.addEventListener("abort", stop, { once: true })
  const decoder = new TextDecoder("utf-8", { fatal })
  try {
    if (signal.aborted) return false
    for (;;) {
      const { value, done } = await reader.read()
      if (done) { consume(decoder.decode()); return !signal.aborted }
      consume(decoder.decode(value, { stream: true }))
    }
  } catch {
    return false
  } finally {
    signal.removeEventListener("abort", stop)
    stop()
  }
}

export async function readResponse(response, signal) {
  const output = responseText()
  const isSSE = response.headers.get("content-type")?.includes("text/event-stream")
  let buffer = "", data = []
  const consume = chunk => {
    buffer += chunk
    if (!isSSE) return
    for (;;) {
      const index = buffer.indexOf("\n")
      if (index < 0) break
      const line = buffer.slice(0, index).replace(/\r$/, "")
      buffer = buffer.slice(index + 1)
      if (line.startsWith("data:")) data.push(line.slice(5).replace(/^ /, ""))
      if (!line && data.length) { output.frame(data.join("\n")); data = [] }
    }
  }
  const complete = await readBody(response.body, signal, consume, true)
  if (!isSSE && complete === true) output.frame(buffer)
  if (isSSE && complete === true) consume("\n\n")
  const result = output.result()
  return { ...result, incomplete: !complete || result.incomplete }
}

const id = () => randomBytes(16).toString("hex")
const socketKey = event => JSON.stringify([event.sessionID, event.kind, event.model.providerID, event.model.id])
const conversationID = (session, kind) => kind === "primary" ? createHash("sha256").update(session).digest("hex") : undefined

const clarificationOrigin = "zoe.task_clarification"
const clarificationAgents = new Set(["zoe-worker", "zoe-steward"])
const clarificationUnavailable = "Task clarification is unavailable. No answer was received."
// The runner owns the user-facing wait limit (at most 24 hours). This is a
// fallback if it never interrupts the session.
const clarificationWatchdogMs = 25 * 60 * 60 * 1000

// Tool registration is location-wide in v2.4.1. Gate execution on both the
// actual calling agent and a current control-plane assignment to this host.
export async function registerClarification(ctx, { password, secrets, assignment, stop, fetchRequest = fetch,
  pollMs = 1000, requestMs = 5000, waitMs = clarificationWatchdogMs }) {
  if (!password || !ctx.tool?.transform) return
  const active = new Set()
  const credential = Buffer.from(`opencode:${password}`).toString("base64")
  const authorization = `Basic ${credential}`
  const sanitize = text => clean(text, [authorization, credential, ...secrets])
  const unavailable = () => ({ content: clarificationUnavailable })
  const formRequest = (path, method, signal, payload) => fetchRequest(`http://127.0.0.1:4096${path}`, {
    method, redirect: "error", signal, headers: { Authorization: authorization,
      ...(payload ? { "Content-Type": "application/json" } : {}) },
    body: payload ? JSON.stringify(payload) : undefined,
  })
  async function execute({ question } = {}, context) {
    const { agent, sessionID } = context
    if (!clarificationAgents.has(agent) || !/^ses_[a-zA-Z0-9]+$/.test(sessionID) || active.has(sessionID) ||
      typeof question !== "string" || !question.trim() || encoder.encode(question).length > 4000) {
      return unavailable()
    }
    question = sanitize(question.trim())
    const signal = AbortSignal.any([context.signal, stop, AbortSignal.timeout(waitMs)])
    const forms = `/api/session/${sessionID}/form`
    const formID = `frm_${id()}`
    const detail = `${forms}/${formID}`
    const requestSignal = () => AbortSignal.any([signal, AbortSignal.timeout(requestMs)])
    let cancel = false
    active.add(sessionID)
    try {
      signal.throwIfAborted()
      const bound = await assignment(sessionID, requestSignal())
      if (!bound?.run_id || !bound?.attempt_id || !bound?.fence) return unavailable()
      signal.throwIfAborted()
      cancel = true
      // Let creation settle under its own short timeout before cancelling. A
      // preallocated ID makes cleanup possible even when its response is lost.
      const created = await formRequest(forms, "POST", AbortSignal.timeout(requestMs), {
        id: formID, title: "Task clarification", metadata: { origin: clarificationOrigin },
        fields: [{ key: "answer", type: "string", title: "Answer", description: question, required: true, minLength: 1 }],
      })
      if (!created.ok) {
        // A definite rejection, including an ID conflict, did not create our form.
        if (created.status >= 400 && created.status < 500) cancel = false
        void created.body?.cancel().catch(() => {})
        return unavailable()
      }
      const { data } = await created.json()
      if (data?.id !== formID || data?.sessionID !== sessionID || data?.metadata?.origin !== clarificationOrigin) {
        return unavailable()
      }
      for (;;) {
        signal.throwIfAborted()
        const response = await formRequest(detail, "GET", requestSignal())
        if (!response.ok) {
          void response.body?.cancel().catch(() => {})
          return unavailable()
        }
        const { data: info } = await response.json()
        signal.throwIfAborted()
        if (info?.id !== formID || info?.sessionID !== sessionID || info?.metadata?.origin !== clarificationOrigin) {
          return unavailable()
        }
        if (info.state?.status === "answered") {
          cancel = false
          const answer = info.state.answer?.answer
          return typeof answer === "string" && answer.trim() ? { content: sanitize(answer) } : unavailable()
        }
        if (info.state?.status === "cancelled") cancel = false
        if (info.state?.status !== "pending") return unavailable()
        await delay(pollMs, undefined, { signal })
      }
    } catch {
      // Do not expose transport errors, response bodies, credentials, or the
      // runtime cancellation message as tool output.
      return unavailable()
    } finally {
      if (cancel) {
        try {
          const response = await formRequest(detail, "DELETE", AbortSignal.timeout(requestMs))
          void response.body?.cancel().catch(() => {})
        } catch {} // Best effort; never send a reply in place of cancellation.
      }
      active.delete(sessionID)
    }
  }
  await ctx.tool.transform(editor => {
    editor.namespace({ name: "zoe", description: "Zoe Worker task clarification" })
    editor.add({
      name: "clarify",
      description: "Ask the user one question for missing information required to complete the assigned task. Do not ask for approval, permission, credentials, or authorization to run a tool or action. Waits for a free-text answer.",
      input: { type: "object", properties: { question: { type: "string" } }, required: ["question"], additionalProperties: false },
      options: { namespace: "zoe", codemode: { pinned: true } },
      execute,
    })
  })
}

export default {
  id: "zoe-opencode-context",
  async setup(ctx) {
    const base = process.env.ZOE_OPENCODE_OBSERVATION_URL
    const tokenFile = process.env.ZOE_RUNNER_TOKEN_FILE
    if (!base || !tokenFile) return
    const token = (await readFile(tokenFile, "utf8").catch(() => "")).trim()
    if (!token) return
    const secrets = [token, process.env.OPENCODE_SERVER_PASSWORD, process.env.ZOE_PROVIDER_KEY]
    const stop = new AbortController()
    const http = new WeakMap()
    const sockets = new Map()
    const leases = new Map()
    const primarySends = new Set()
    const contexts = new Map()
    const uploads = new Map()
    const uploadFailures = new Map()
    let failureReport
    let origin
    try {
      const url = new URL(base)
      if (!["https:", "http:"].includes(url.protocol) || url.username || url.password || url.search || url.hash) return
      origin = url.href.replace(/\/$/, "")
    } catch { return }
    const endpoint = session => `${origin}/runner/v1/opencode/sessions/${encodeURIComponent(session)}/model-observation`
    async function assignment(session, signal) {
      const response = await fetch(endpoint(session), { headers: { Authorization: `Bearer ${token}` }, signal, redirect: "error" })
      if (!response.ok) { void response.body?.cancel().catch(() => {}); return undefined }
      return response.json()
    }
    await registerClarification(ctx, { password: process.env.OPENCODE_SERVER_PASSWORD, secrets, assignment, stop: stop.signal })
    function reportFailures() {
      clearTimeout(failureReport)
      failureReport = undefined
      for (const { reason, type, status, count } of uploadFailures.values()) {
        console.warn(`opencode_model_observation stage=upload reason=${reason} type=${type} status=${status} count=${count}`)
      }
      uploadFailures.clear()
    }
    function uploadFailed(reason, type, status = 0) {
      const key = `${reason}:${type}:${status}`
      const failure = uploadFailures.get(key) ?? { reason, type, status, count: 0 }
      failure.count++
      uploadFailures.set(key, failure)
      if (!failureReport) {
        failureReport = setTimeout(reportFailures, 1000)
        failureReport.unref?.()
      }
    }
    function lease(session) {
      const prior = leases.get(session)
      if (prior) return prior
      const pending = assignment(session, stop.signal).then(value => {
        if (!value) return undefined
        const { generation, boot, run_id, attempt_id, fence, conversation_metadata, supports_request_spans, supports_sparse_request_spans, supports_fresh_model_conversation, supports_request_settings, supports_context_sources, supports_attachments, supports_incomplete_reasons } = value
        return generation && boot && run_id && attempt_id && fence ? {
          fields: { generation, boot, run_id, attempt_id, fence },
          conversationMetadata: conversation_metadata === true,
          requestSpans: supports_request_spans === true,
          sparseRequestSpans: supports_sparse_request_spans === true,
          freshConversation: supports_fresh_model_conversation === true,
          requestSettings: supports_request_settings === true,
          contextSources: supports_context_sources === true,
          attachments: supports_attachments === true,
          incompleteReasons: supports_incomplete_reasons === true,
        } : undefined
      }).catch(() => undefined).finally(() => leases.delete(session))
      leases.set(session, pending)
      return pending
    }
    function upload(session, body) {
      const pending = (uploads.get(session) ?? Promise.resolve()).then(async () => {
        if (stop.signal.aborted) return
        const response = await fetch(endpoint(session), {
          method: "POST", headers: { Authorization: `Bearer ${token}`, "Content-Type": "application/json" },
          body: JSON.stringify(body), signal: stop.signal, redirect: "error",
        })
        if (!response.ok) uploadFailed("http_rejected", body.type, response.status)
        void response.body?.cancel().catch(() => {})
      }).catch(() => {
        if (!stop.signal.aborted) uploadFailed("network", body.type)
      }).finally(() => {
        if (uploads.get(session) === pending) uploads.delete(session)
      })
      uploads.set(session, pending)
    }
    function publish(call, type, value, incomplete = false, blocks, settings, parts, usage, reasons = []) {
      if (!call || stop.signal.aborted) return
      const text = clean(value || (incomplete ? "[Model content unavailable]" : ""), secrets)
      const metadata = call.lease.conversationMetadata
      const body = { ...call.lease.fields, call_id: call.id, type, text, truncated: false }
      if (type === "response" && usage !== undefined) body.usage = usage
      if (type === "request" && blocks) {
        const attachments = call.lease.attachments ? requestAttachments(blocks, text, secrets) : undefined
        if (attachments) body.attachments = attachments
        if (blocks.some(block => block.attachment) && (attachments?.length ?? 0) !== blocks.filter(block => block.attachment).length) { incomplete = true; if (!reasons.includes("attachment_omitted")) reasons.push("attachment_omitted") }
      }
      if (metadata) {
        if (call.conversation) body.conversation_id = call.conversation
        if (incomplete) body.incomplete = true
        if (type === "request" && call.lease.incompleteReasons && reasons.length) body.incomplete_reasons = reasons
      }
      if (type === "request" && call.firstPrimary && call.lease.freshConversation) body.first_primary_send = true
      if (settings) body.request_settings = settings
      if ((call.lease.requestSpans || call.lease.sparseRequestSpans) && type === "request" && blocks) {
        const spans = requestSpans(blocks, text, secrets, call.lease.sparseRequestSpans)
        if (spans) body.request_spans = spans
        if (body.first_primary_send && call.lease.contextSources) {
          const sources = contextSources(parts, blocks, spans, secrets)
          if (sources) body.context_sources = sources
        }
      } else if (metadata && type === "request" && blocks && !incomplete) {
        const messages = legacyRequestMessages(blocks, text, secrets)
        if (messages) body.request_messages = messages
      }
      upload(call.session, body)
    }
    function firstPrimarySend(session, kind) {
      if (kind !== "primary" || primarySends.has(session)) return false
      primarySends.add(session)
      return true
    }
    function startCall(session, kind, lease, firstPrimary) {
      return { id: id(), lease, session, conversation: conversationID(session, kind), firstPrimary }
    }
    function publishRequest(call, body, parts) {
      const system = object(body) ? providerSystem(body) : undefined
      const captured = system ? requestCapture(body, system) : undefined
      // Only compare supported standalone wire shapes with no conflicting
      // system channel and no references to earlier input.
      const comparable = captured && !referencesContext(body) && (body.type === undefined || body.type === "response.create") &&
        (!system.present || system.parts !== undefined) &&
        !(body.contents != null && (body.messages != null || body.input != null || body.instructions != null)) &&
        !(Array.isArray(body.messages) && (body.input != null || body.instructions != null))
      publish(call, "request", captured?.text, captured?.incomplete ?? true, captured?.blocks,
        call.lease.requestSettings ? requestSettings(body, secrets) : undefined, comparable ? parts : undefined, undefined, captured ? (captured.incompleteReasons ?? []) : ["source_unavailable"])
    }
    try {
      await ctx.session.hook("context", event => {
        const { sessionID, agent, model } = event
        if (primarySends.has(sessionID)) return
        // A second draft before the first send has no exposed per-call ID
        // with which to disambiguate the observation.
        if (contexts.has(sessionID)) { contexts.set(sessionID, undefined); return }
        contexts.set(sessionID, { scope: socketKey({ sessionID, kind: "primary", model }), agent, draft: new WeakRef(event) })
      })
      await ctx.session.hook("model.request", async event => {
        if (event.kind !== "primary") return
        const { sessionID, agent } = event
        const pending = contexts.get(sessionID)
        const draft = pending?.draft?.deref()
        if (!draft || pending.agent !== agent || pending.scope !== socketKey(event)) {
          if (contexts.has(sessionID)) contexts.set(sessionID, undefined)
          return
        }
        try {
          const system = draft.system
          delete pending.draft
          let agentSystem
          if (ctx.agent?.get) {
            try {
              const { data } = await ctx.agent.get({ agentID: agent })
              if (object(data)) agentSystem = typeof data.system === "string" ? data.system : ""
            } catch {}
          }
          const snapshot = contextSnapshot(system, agentSystem)
          if (contexts.get(sessionID) === pending) pending.snapshot = snapshot
        } catch { delete pending.draft } // Bad hook metadata must not alter dispatch.
      })
    } catch {} // Older hosts can still observe transport without this hook.
    function takeContext(event, firstPrimary) {
      if (!firstPrimary) return undefined
      const found = contexts.get(event.sessionID)
      contexts.delete(event.sessionID)
      return found && found.agent === event.agent && found.scope === socketKey(event) ? found.snapshot : undefined
    }
    await ctx.session.hook("http.request", event => {
      try {
        const { request, sessionID } = event
        const firstPrimary = firstPrimarySend(sessionID, event.kind)
        const parts = takeContext(event, firstPrimary)
        let stream
        try { stream = request.clone().body } catch {}
        const signal = AbortSignal.any([stop.signal, request.signal])
        const ready = Promise.resolve().then(async () => {
          const active = await lease(sessionID)
          if (!active) { void stream?.cancel().catch(() => {}); return }
          const call = startCall(sessionID, event.kind, active, firstPrimary)
          let body = "", value
          try {
            const complete = stream && await readBody(stream, signal, text => { body += text }, true)
            if (complete) value = JSON.parse(body)
          } catch {}
          // A later hook changing the request object makes this observation
          // insufficient for attribution, even if the original matched.
          publishRequest(call, value, event.request === request ? parts : undefined)
          return call
        }).catch(() => undefined)
        http.set(request, ready)
      } catch {} // Observation must not alter dispatch.
    })
    await ctx.session.hook("http.response", event => {
      try {
        const ready = http.get(event.request)
        if (!ready) return
        http.delete(event.request)
        if (event.response.status >= 400) {
          void ready.then(call => publish(call, "response", "[Model response unavailable]", true)).catch(() => {})
          return
        }
        let response
        try { response = event.response.clone() } catch {}
        void ready.then(async call => {
          if (!call) { void response?.body?.cancel().catch(() => {}); return }
          if (!response) { publish(call, "response", "[Model response unavailable]", true); return }
          const result = await readResponse(response, AbortSignal.any([stop.signal, event.request.signal]))
          publish(call, "response", result.text, result.incomplete, undefined, undefined, undefined, result.usage)
        }).catch(() => {})
      } catch {}
    })
    function finishSocket(call, incomplete) {
      const result = call.output.result()
      void call.ready.then(active => publish(active, "response", result.text, incomplete || result.incomplete, undefined, undefined, undefined, result.usage)).catch(() => {})
    }
    await ctx.session.hook("experimental.ws.send", event => {
      try {
        const key = socketKey(event)
        const previous = sockets.get(key)
        if (previous) { finishSocket(previous, true); sockets.delete(key) }
        const frame = event.frame
        const session = event.sessionID
        const firstPrimary = firstPrimarySend(session, event.kind)
        const parts = takeContext(event, firstPrimary)
        const ready = lease(session).then(active => {
          if (!active) return
          const call = startCall(session, event.kind, active, firstPrimary)
          let value
          try { value = JSON.parse(frame) } catch {}
          // Drop provenance if a later replacement is visible. The native
          // send hook itself is not a transport acknowledgement.
          publishRequest(call, value, event.frame === frame ? parts : undefined)
          return call
        }).catch(() => undefined)
        const call = { ready, output: responseText() }
        sockets.set(key, call)
        void ready.then(active => { if (!active && sockets.get(key) === call) sockets.delete(key) })
      } catch {}
    })
    await ctx.session.hook("experimental.ws.receive", event => {
      try {
        const key = socketKey(event)
        const call = sockets.get(key)
        if (!call) return
        call.output.frame(event.frame)
        if (!call.output.done()) return
        sockets.delete(key)
        finishSocket(call, false)
      } catch {}
    })
    return () => { stop.abort(); uploads.clear(); leases.clear(); sockets.clear(); primarySends.clear(); contexts.clear(); reportFailures() }
  },
}
