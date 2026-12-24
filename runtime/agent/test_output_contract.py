# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

"""What reaches the provider when an invocation carries an output contract."""

from __future__ import annotations

import json
import sys
from pathlib import Path

import pytest

pytest.importorskip("langchain_openai")
pytest.importorskip("langgraph")

import httpx  # noqa: E402
from langchain_core.messages import HumanMessage  # noqa: E402

sys.path.insert(0, str(Path(__file__).parent))

import graph  # noqa: E402
import providers  # noqa: E402
from config import AgentConfig  # noqa: E402
from output_contract import parse_output_contract  # noqa: E402

CONTRACT = '{"format":"JSON","requiredFields":["en","es"]}'


def _completion(content):
    return httpx.Response(200, json={
        "id": "r", "object": "chat.completion", "created": 0, "model": "m",
        "choices": [{"index": 0, "message": {"role": "assistant", "content": content}, "finish_reason": "stop"}],
        "usage": {"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
    })


async def _run(monkeypatch, upstream, provider, contract=CONTRACT):
    requests = []

    def record(request):
        body = json.loads(request.content)
        requests.append(body)
        return upstream(body)

    constructor = providers.GatewayChatOpenAI
    client = httpx.AsyncClient(transport=httpx.MockTransport(record))

    def with_transport(**kwargs):
        return constructor(http_async_client=client, max_retries=0, **kwargs)

    monkeypatch.setattr(with_transport, "model_fields", constructor.model_fields, raising=False)
    monkeypatch.setattr(providers, "GatewayChatOpenAI", with_transport)
    config = AgentConfig(
        agent_name="writer", model_provider=provider, model_id="m", model_gateway_url="https://gateway.example",
        system_prompt="Write.", model_retry_max_attempts=1,
    )
    config.memory_enabled = False
    # A real non-strict function tool, which the SDK parse() path would reject.
    config.agent_delegation_enabled = True
    config.agent_communication_gateway_url = "http://127.0.0.1:8094"
    result = await graph.build_agent_graph(config).ainvoke({
        "messages": [HumanMessage(content="Summarize.")], "tool_calls_count": 0, "tool_calls_detail": [],
        "token_usage": {}, "memory_capability": "", "tool_session_capability": "",
        "model_session_capability": "session", "agent_delegation_session_capability": "delegation",
        "output_contract": contract,
    })
    return requests, result


def _user_text(body):
    return [m["content"] for m in body["messages"] if m["role"] == "user"][-1]


@pytest.mark.asyncio
async def test_asks_with_instruction_and_json_mode(monkeypatch):
    requests, result = await _run(monkeypatch, lambda _body: _completion('{"en":"a","es":"b"}'), "foundry")

    assert len(requests) == 1
    assert requests[0]["response_format"] == {"type": "json_object"}
    assert requests[0]["tools"]
    text = _user_text(requests[0])
    assert text.startswith("Summarize.\n\n") and "JSON object" in text and '["en", "es"]' in text
    assert result["format_request"] == "JSONMode"
    assert result["messages"][0].content == "Summarize."


@pytest.mark.asyncio
@pytest.mark.parametrize("status", [400, 422])
async def test_refused_json_mode_falls_back_to_the_instruction(monkeypatch, status):
    def upstream(body):
        if "response_format" in body:
            return httpx.Response(status, json={"error": {"message": "response_format is not supported"}})
        return _completion('{"en":"a","es":"b"}')

    requests, result = await _run(monkeypatch, upstream, "openai-compatible")

    assert ["response_format" in body for body in requests] == [True, False]
    assert "JSON object" in _user_text(requests[1])
    assert result["format_request"] == "Instruction"
    assert result["messages"][-1].content == '{"en":"a","es":"b"}'


@pytest.mark.asyncio
async def test_provider_without_json_mode_gets_the_instruction_only(monkeypatch):
    requests, result = await _run(monkeypatch, lambda _body: _completion("{}"), "ollama")

    assert "response_format" not in requests[0]
    assert "JSON object" in _user_text(requests[0])
    assert result["format_request"] == "Instruction"


@pytest.mark.asyncio
async def test_no_contract_leaves_the_request_alone(monkeypatch):
    requests, result = await _run(monkeypatch, lambda _body: _completion("plain"), "foundry", contract="")

    assert "response_format" not in requests[0]
    assert _user_text(requests[0]) == "Summarize."
    assert not result.get("format_request")


@pytest.mark.parametrize("raw", ["", "null", '{"format":"JSON","validateOnly":true}'])
def test_nothing_is_asked_without_an_enforced_contract(raw):
    assert parse_output_contract(raw) is None
