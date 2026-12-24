# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

"""Ask the model for the output an output contract describes (ADR-0036)."""

import json
from dataclasses import dataclass

from langchain_core.messages import BaseMessage, HumanMessage

FORMAT_REQUEST_JSON_MODE = "JSONMode"
FORMAT_REQUEST_INSTRUCTION = "Instruction"

# Providers whose Chat Completions API accepts response_format json_object.
# Others are asked with the instruction only.
_JSON_MODE_PROVIDERS = frozenset({"openai", "openai-compatible", "foundry", "azure", "azure-openai"})

# Sent in the request body: passing response_format to ChatOpenAI would switch
# it to the SDK parse() path, which rejects non-strict function tools.
JSON_MODE_ARGUMENTS = {"extra_body": {"response_format": {"type": "json_object"}}}


@dataclass(frozen=True)
class OutputContract:
    required_fields: tuple[str, ...] = ()

    def instruction(self) -> str:
        text = (
            "Output format: reply with exactly one JSON object and nothing else. "
            "Do not use Markdown or code fences."
        )
        if self.required_fields:
            keys = json.dumps(list(self.required_fields), ensure_ascii=False)
            text += f" The object must include these top-level keys: {keys}."
        return text


def parse_output_contract(raw: str) -> OutputContract | None:
    """Return the contract to ask for, or None when nothing should be asked."""
    if not raw:
        return None
    data = json.loads(raw)
    if not isinstance(data, dict) or data.get("format") != "JSON" or data.get("validateOnly"):
        return None
    fields = data.get("requiredFields") or []
    if not isinstance(fields, list) or not all(isinstance(name, str) for name in fields):
        raise ValueError("output contract requiredFields must be a list of strings")
    return OutputContract(tuple(fields))


def with_instruction(messages: list[BaseMessage], contract: OutputContract) -> list[BaseMessage]:
    """Copy messages with the instruction added to the current user turn.

    The stored conversation is left unchanged.
    """
    for index in range(len(messages) - 1, -1, -1):
        message = messages[index]
        if not isinstance(message, HumanMessage):
            continue
        content = message.content
        if isinstance(content, str):
            content = f"{content}\n\n{contract.instruction()}"
        else:
            content = [*content, {"type": "text", "text": contract.instruction()}]
        return [*messages[:index], message.model_copy(update={"content": content}), *messages[index + 1:]]
    return [*messages, HumanMessage(content=contract.instruction())]


def supports_json_mode(provider: str) -> bool:
    return provider.lower() in _JSON_MODE_PROVIDERS
