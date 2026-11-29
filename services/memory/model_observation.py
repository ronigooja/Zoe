"""Ephemeral, leased model observations; never persisted or logged."""
from __future__ import annotations

import contextvars
import datetime
import os
import re
import threading
import time
import uuid

_component = contextvars.ContextVar("memory_observation_component", default=None)
_lock = threading.Lock()
_lease = ""
_epoch = 0
_expiry = 0.0
_events = []
_api_token = ""
_timer = None
LEASE_SECONDS = 10


def set_component(component):
    return _component.set(component)


def reset_component(token):
    _component.reset(token)


def set_api_token(token):
    global _api_token
    _api_token = token


def _expire(expected):
    global _lease, _expiry, _timer
    with _lock:
        if _lease == expected and time.monotonic() >= _expiry:
            _events.clear()
            _lease, _expiry, _timer = "", 0.0, None


def drain(lease):
    """Renew this generation and atomically drain its queue."""
    global _lease, _expiry, _timer, _epoch
    if not isinstance(lease, str) or not re.fullmatch(r"[a-f0-9]{32}", lease):
        raise ValueError("invalid lease")
    with _lock:
        now = time.monotonic()
        if _lease != lease or now >= _expiry:
            _events.clear()
            _epoch += 1
        _lease, _expiry = lease, now + LEASE_SECONDS
        if _timer is not None:
            _timer.cancel()
        _timer = threading.Timer(LEASE_SECONDS, _expire, args=(lease,))
        _timer.daemon = True
        _timer.start()
        result = list(_events)
        _events.clear()
        return result, False


def _redact(text):
    key = os.environ.get("ZOE_MEM0_LLM_API_KEY", "")
    if key:
        text = text.replace(key, "[REDACTED]")
    if _api_token:
        text = text.replace(_api_token, "[REDACTED]")
    text = re.sub(r"(?i)\b(bearer\s+)[a-z0-9._~+/=-]+", r"\1[REDACTED]", text)
    text = re.sub(r"(?i)\b(sk|pk|api|key|token)[-_][a-z0-9_-]{12,}\b", "[REDACTED]", text)
    text = re.sub(r'''(?i)(["']?(?:api[_-]?key|authorization|access[_-]?token|password|secret)["']?\s*[:=]\s*["']?)[^\s,;"'}]+''', r"\1[REDACTED]", text)
    return text


def begin(messages, model):
    try:
        component = _component.get()
        with _lock:
            lease = (_lease, _epoch) if component in ("memory_write", "memory_ingestion") and time.monotonic() < _expiry else None
        if not lease:
            return None
        call = (lease, component, uuid.uuid4().hex)
        if not isinstance(messages, list):
            _publish(call, "request", {"omitted": "unsupported_input"}, incomplete=True)
            return call
        safe_messages = [{"role": m.get("role"), "content": m.get("content")}
                         for m in messages if isinstance(m, dict) and m.get("role") in ("system", "user", "assistant")
                         and isinstance(m.get("content"), str)]
        incomplete = len(safe_messages) != len(messages)
        # The Responses adapter sends explicit input and no previous-state reference.
        # Only an initial turn (optional instructions, then one user message) is known fresh.
        roles = [m["role"] for m in safe_messages]
        fresh = not incomplete and roles[-1:] == ["user"] and all(role == "system" for role in roles[:-1])
        _publish(call, "request", {"model": model if isinstance(model, str) else "", "messages": safe_messages},
                 incomplete=incomplete, fresh=fresh)
        return call
    except Exception:
        return None


def finish(call, text):
    if call is not None and isinstance(text, str):
        _publish(call, "response", {"text": text})


def _publish(call, kind, payload, *, incomplete=False, fresh=False):
    try:
        def clean(value):
            if isinstance(value, str):
                return _redact(value)
            if isinstance(value, list):
                return [clean(item) for item in value]
            if isinstance(value, dict):
                return {key: clean(item) for key, item in value.items()}
            return value
        event = {"component": call[1], "call_id": call[2], "time": datetime.datetime.now(datetime.timezone.utc).isoformat(),
                 "type": kind, "payload": clean(payload), "truncated": False}
        if incomplete:
            event["incomplete"] = True
        if fresh:
            event["conversation_start"] = True
        with _lock:
            if call[0] == (_lease, _epoch) and time.monotonic() < _expiry:
                _events.append(event)
    except Exception:
        pass  # Observation is strictly best effort.
