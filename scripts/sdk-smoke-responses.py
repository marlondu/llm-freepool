#!/usr/bin/env python3
"""Smoke-test the Responses endpoint with the official OpenAI SDK (FR-6.11).

Usage:
    GATEWAY_URL=http://127.0.0.1:8790/v1 python3 scripts/sdk-smoke-responses.py

Checks, in order:
  1. non-streaming response
  2. streaming response, asserted against the event sequence the SDK needs
  3. function calling, non-streaming and streamed

The point is that the official client parses what the gateway emits: the
Responses protocol has explicit item lifecycles and a required event order, so
an endpoint that merely returns plausible JSON still fails here.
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


def weather_tool() -> dict:
    return {
        "type": "function",
        "name": "get_weather",
        "description": "Get the current weather for a city",
        "parameters": {
            "type": "object",
            "properties": {"city": {"type": "string"}},
            "required": ["city"],
        },
    }


def main() -> int:
    client = OpenAI(base_url=GATEWAY_URL, api_key=os.environ.get("GATEWAY_KEY", "gw-smoke"))

    def non_streaming():
        raw = client.responses.with_raw_response.create(
            model=MODEL,
            instructions="Be terse.",
            input="Reply with the single word: ok",
        )
        resp = raw.parse()
        text = resp.output_text or ""
        assert resp.object == "response", f"object = {resp.object!r}"
        assert resp.status in ("completed", "incomplete"), f"status = {resp.status!r}"
        assert text, "empty output_text"
        assert resp.usage is not None, "the response carried no usage"
        served = raw.headers.get("x-gateway-model")
        assert served, "the gateway did not report which model served the request"
        return (
            f"model={resp.model} served={served} "
            f"usage={resp.usage.input_tokens}/{resp.usage.output_tokens} text={text[:30]!r}"
        )

    def streaming():
        # The SDK only yields typed events; an out-of-order or missing event
        # raises here rather than silently producing an empty answer.
        events: list[str] = []
        text_parts: list[str] = []
        saw_completed = False
        for event in client.responses.create(
            model=MODEL,
            input="Count to three",
            stream=True,
        ):
            events.append(event.type)
            if event.type == "response.output_text.delta":
                text_parts.append(event.delta)
            elif event.type == "response.completed":
                saw_completed = True
                assert event.response.usage is not None, "completed event had no usage"
        assert saw_completed, f"no response.completed in {events}"
        assert events[0] == "response.created", f"first event = {events[0]!r}"
        assert "response.output_item.added" in events, "the item lifecycle never opened"
        assert "".join(text_parts), "no text deltas arrived"
        return f"{len(events)} event(s), {len(text_parts)} text delta(s), text={''.join(text_parts)[:30]!r}"

    def tools():
        resp = client.responses.create(
            model=MODEL,
            input="What is the weather in Paris?",
            tools=[weather_tool()],
        )
        calls = [item for item in resp.output if item.type == "function_call"]
        assert calls, f"no function_call item in {[i.type for i in resp.output]}"
        call = calls[0]
        assert call.name == "get_weather", f"called {call.name!r}"
        assert call.call_id, "the call has no call_id"
        # The arguments must be valid JSON: a broken string would fail on the
        # client's json.loads, not here.
        import json

        json.loads(call.arguments)
        return f"call_id={call.call_id} name={call.name} args={call.arguments!r}"

    def streamed_tools():
        kinds: list[str] = []
        arguments = ""
        call_id = None
        for event in client.responses.create(
            model=MODEL,
            input="What is the weather in Paris?",
            tools=[weather_tool()],
            stream=True,
        ):
            kinds.append(event.type)
            if event.type == "response.output_item.added" and event.item.type == "function_call":
                call_id = event.item.call_id
            elif event.type == "response.function_call_arguments.delta":
                arguments += event.delta
            elif event.type == "response.function_call_arguments.done":
                arguments = event.arguments
        assert call_id, f"no function_call item in {kinds}"
        assert arguments, "no arguments streamed"
        import json

        json.loads(arguments)
        return f"{len(kinds)} event(s), call_id={call_id}, args={arguments!r}"

    def rejects_unsupported():
        # A capability the gateway cannot provide must be a 400 the SDK raises,
        # not a silent downgrade (FR-6.11).
        from openai import BadRequestError

        try:
            client.responses.create(
                model=MODEL,
                input="hi",
                previous_response_id="resp_does_not_exist",
            )
        except BadRequestError as exc:
            assert "previous_response_id" in str(exc), f"unhelpful error: {exc}"
            return f"rejected with {exc.status_code}"
        raise AssertionError("previous_response_id was accepted")

    print(f"gateway: {GATEWAY_URL} (model={MODEL})")
    check("non-streaming response", non_streaming)
    check("streaming response", streaming)
    check("function calling", tools)
    check("streamed function calling", streamed_tools)
    check("unsupported capability rejected", rejects_unsupported)

    if failures:
        print(f"\n{len(failures)} check(s) failed: {', '.join(failures)}")
        return 1
    print("\nall checks passed")
    return 0


if __name__ == "__main__":
    sys.exit(main())