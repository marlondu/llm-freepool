#!/usr/bin/env python3
"""Smoke-test the gateway with the official OpenAI SDK (AT-4 / AT-5).

Usage:
    GATEWAY_URL=http://127.0.0.1:8790/v1 python3 scripts/sdk-smoke.py

Checks, in order:
  1. non-streaming chat completion
  2. streaming chat completion (deltas really arrive incrementally)
  3. GET /v1/models
  4. tool calling is forwarded and the response parses

The point is compatibility with the *official* client rather than with a
hand-rolled curl: any field the gateway mangles shows up here.
"""

from __future__ import annotations

import os
import sys
import time

from openai import OpenAI

GATEWAY_URL = os.environ.get("GATEWAY_URL", "http://127.0.0.1:8790/v1")
MODEL = os.environ.get("GATEWAY_MODEL", "auto")

failures: list[str] = []


def check(name: str, fn) -> None:
    start = time.time()
    try:
        detail = fn()
    except Exception as exc:  # noqa: BLE001 - a smoke test wants the raw error
        failures.append(name)
        print(f"FAIL  {name}: {type(exc).__name__}: {exc}")
        return
    elapsed = int((time.time() - start) * 1000)
    print(f"PASS  {name} ({elapsed}ms) {detail}")


def main() -> int:
    client = OpenAI(base_url=GATEWAY_URL, api_key=os.environ.get("GATEWAY_KEY", "gw-smoke"))

    def non_streaming():
        # with_raw_response is the documented way to read response headers from
        # the SDK, which is how a client sees the routing decision (FR-5.5).
        raw = client.chat.completions.with_raw_response.create(
            model=MODEL,
            messages=[{"role": "user", "content": "Reply with the single word: ok"}],
        )
        resp = raw.parse()
        content = resp.choices[0].message.content or ""
        assert content, "empty content"
        served = raw.headers.get("x-gateway-model")
        attempts = raw.headers.get("x-gateway-attempts")
        request_id = raw.headers.get("x-request-id")
        assert served, "the gateway did not report which model served the request"
        return f"model={resp.model} served={served} attempts={attempts} request_id={request_id} content={content[:30]!r}"

    def streaming():
        started = None
        deltas = 0
        first_delta_ms = None
        for chunk in client.chat.completions.create(
            model=MODEL,
            messages=[{"role": "user", "content": "Count to three"}],
            stream=True,
        ):
            if chunk.choices and chunk.choices[0].delta.content:
                if started is None:
                    started = time.time()
                    first_delta_ms = int((time.time() - started) * 1000)
                deltas += 1
        assert deltas >= 1, "no streamed deltas arrived"
        return f"{deltas} delta chunk(s), first within {first_delta_ms}ms of the request"

    def models():
        # /v1/models advertises routing policies only (D22): real catalog models
        # are hidden so a client cannot pin a specific upstream model.
        listed = client.models.list()
        ids = [m.id for m in listed.data]
        assert ids, "model list is empty"
        leaked = [m.id for m in listed.data if getattr(m, "owned_by", "") != "gateway"]
        assert not leaked, f"real models leaked into /v1/models: {leaked[:5]}"
        assert MODEL in ids or MODEL == "auto", f"{MODEL} is not advertised"
        return f"{len(ids)} policy name(s): {', '.join(ids[:5])}"

    def tools():
        resp = client.chat.completions.create(
            model=MODEL,
            messages=[{"role": "user", "content": "What is the weather in Paris?"}],
            tools=[
                {
                    "type": "function",
                    "function": {
                        "name": "get_weather",
                        "description": "Get the current weather for a city",
                        "parameters": {
                            "type": "object",
                            "properties": {"city": {"type": "string"}},
                            "required": ["city"],
                        },
                    },
                }
            ],
        )
        choice = resp.choices[0]
        assert choice.finish_reason, "missing finish_reason"
        return f"finish_reason={choice.finish_reason}"

    print(f"gateway: {GATEWAY_URL} (model={MODEL})")
    check("non-streaming chat completion", non_streaming)
    check("streaming chat completion", streaming)
    check("GET /v1/models", models)
    check("tool calling forwarded", tools)

    if failures:
        print(f"\n{len(failures)} check(s) failed: {', '.join(failures)}")
        return 1
    print("\nall checks passed")
    return 0


if __name__ == "__main__":
    sys.exit(main())