#!/usr/bin/env python3
"""Smoke-test the Anthropic-compatible entry with the official Anthropic SDK.

Usage:
    GATEWAY_URL=http://127.0.0.1:8790 python3 scripts/sdk-smoke-anthropic.py

Checks, in order:
  1. non-streaming /v1/messages
  2. streaming: the Anthropic event sequence arrives incrementally
  3. tool calling is forwarded and the reply parses
  4. the gateway's routing headers are visible to the SDK
  5. count_tokens works when GATEWAY_COUNT_TOKENS=1

Together with scripts/sdk-smoke.py this covers AT-4/AT-5 for both protocols.
"""

from __future__ import annotations

import os
import sys
import time

from anthropic import Anthropic

BASE_URL = os.environ.get("GATEWAY_URL", "http://127.0.0.1:8790")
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
    client = Anthropic(base_url=BASE_URL, api_key=os.environ.get("GATEWAY_KEY", "gw-smoke"))

    def non_streaming():
        raw = client.messages.with_raw_response.create(
            model=MODEL,
            max_tokens=64,
            system="Be terse.",
            messages=[{"role": "user", "content": "Say hi"}],
        )
        msg = raw.parse()
        text = "".join(block.text for block in msg.content if block.type == "text")
        assert text, "empty content"
        assert msg.stop_reason, "missing stop_reason"
        return (
            f"model={msg.model} stop_reason={msg.stop_reason} "
            f"served={raw.headers.get('x-gateway-model')} "
            f"in={msg.usage.input_tokens} out={msg.usage.output_tokens}"
        )

    def streaming():
        events = []
        text = ""
        with client.messages.stream(
            model=MODEL,
            max_tokens=64,
            messages=[{"role": "user", "content": "Count to three"}],
        ) as stream:
            for event in stream:
                events.append(event.type)
                if event.type == "content_block_delta" and getattr(event.delta, "text", None):
                    text += event.delta.text
        assert "message_start" in events, f"no message_start in {events}"
        assert "message_stop" in events, f"no message_stop in {events}"
        assert text, "no streamed text arrived"
        return f"{len(events)} events, text={text[:40]!r}"

    def tools():
        msg = client.messages.create(
            model=MODEL,
            max_tokens=128,
            messages=[{"role": "user", "content": "What is the weather in Paris?"}],
            tools=[
                {
                    "name": "get_weather",
                    "description": "Get the current weather for a city",
                    "input_schema": {
                        "type": "object",
                        "properties": {"city": {"type": "string"}},
                        "required": ["city"],
                    },
                }
            ],
            tool_choice={"type": "auto"},
        )
        kinds = [block.type for block in msg.content]
        assert msg.stop_reason, "missing stop_reason"
        return f"stop_reason={msg.stop_reason} content={kinds}"

    def headers():
        raw = client.messages.with_raw_response.create(
            model=MODEL,
            max_tokens=16,
            messages=[{"role": "user", "content": "hi"}],
        )
        served = raw.headers.get("x-gateway-model")
        attempts = raw.headers.get("x-gateway-attempts")
        assert served, "the gateway did not report which model served the request"
        return f"served={served} attempts={attempts}"

    def count_tokens():
        raw = client.messages.with_raw_response.count_tokens(
            model=MODEL,
            system="Be terse.",
            messages=[{"role": "user", "content": "Count this prompt"}],
        )
        result = raw.parse()
        assert result.input_tokens > 0, "input_tokens must be positive"
        assert raw.headers.get("x-gateway-model"), "missing count_tokens routing header"
        return f"input_tokens={result.input_tokens} served={raw.headers.get('x-gateway-model')}"

    print(f"gateway: {BASE_URL} (model={MODEL})")
    check("non-streaming /v1/messages", non_streaming)
    check("streaming /v1/messages", streaming)
    check("tool calling forwarded", tools)
    check("routing headers visible", headers)
    if os.environ.get("GATEWAY_COUNT_TOKENS") == "1":
        check("count_tokens", count_tokens)
    else:
        print("SKIP  count_tokens (set GATEWAY_COUNT_TOKENS=1 on a declared source)")

    if failures:
        print(f"\n{len(failures)} check(s) failed: {', '.join(failures)}")
        return 1
    print("\nall checks passed")
    return 0


if __name__ == "__main__":
    sys.exit(main())