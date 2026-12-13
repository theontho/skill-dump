"""Project JSON metadata without decoding message bodies or tool arguments."""

import json
import re
from typing import Literal, TypeAlias, Union

# A projection: each key maps to True (decode that value) or a nested projection.
FieldSpec: TypeAlias = Union["Fields", Literal[True]]
Fields: TypeAlias = dict[str, FieldSpec]

TOKEN = re.compile(
    r'\s*("(?:[^"\\]|\\.)*"|[{}\[\]:,]|-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?|true|false|null)'
)


def project(text: str, fields: Fields) -> dict[str, object]:
    """Decode only whitelisted paths; skip all other values as opaque tokens."""
    tokens = iter(TOKEN.finditer(text))

    def next_token() -> str:
        return next(tokens).group(1)

    def skip(token: str) -> None:
        if token not in ("{", "["):
            return
        depth = 1
        while depth:
            token = next_token()
            if token in ("{", "["):
                depth += 1
            elif token in ("}", "]"):
                depth -= 1

    def read(token: str, selected: FieldSpec) -> object:
        if selected is True:
            if token in ("{", "["):
                skip(token)
                return None
            value: object = json.loads(token)
            return value
        return read_object(token, selected)

    def read_object(token: str, selected: Fields) -> dict[str, object]:
        if token != "{":
            skip(token)
            return {}
        result: dict[str, object] = {}
        token = next_token()
        while token != "}":
            key: object = json.loads(token)
            if next_token() != ":":
                raise ValueError("invalid metadata JSON")
            value = next_token()
            # Selected keys are strings, so a non-string key is always skipped.
            if isinstance(key, str) and key in selected:
                result[key] = read(value, selected[key])
            else:
                skip(value)
            token = next_token()
            if token == ",":
                token = next_token()
            elif token != "}":
                raise ValueError("invalid metadata JSON")
        return result

    try:
        return read_object(next_token(), fields)
    except (StopIteration, json.JSONDecodeError) as error:
        raise ValueError("incomplete metadata JSON") from error
