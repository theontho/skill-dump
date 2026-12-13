#!/usr/bin/env python3
"""Run a Hugging Face command with a token from op-session or hf auth login."""

import os
from pathlib import Path
import subprocess
import sys

DEFAULT_REF = "op://Personal/Hugging Face Personal Access Token/user access token"


def op_token(reference: str) -> str | None:
    try:
        result = subprocess.run(
            ["op-session", "exec", "op", "read", "--no-newline", reference],
            stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
            text=True, check=False,
        )
    except OSError:
        return None
    return result.stdout if result.returncode == 0 and result.stdout else None


def stored_token() -> str | None:
    home = os.environ.get("HF_HOME") or str(Path.home() / ".cache/huggingface")
    try:
        token = (Path(home) / "token").read_text().rstrip("\n")
    except OSError:
        return None
    return token or None


def main(argv: list[str]) -> int:
    if not argv:
        print("usage: hf-op COMMAND [ARG ...]", file=sys.stderr)
        return 2
    os.environ["HF_HUB_OFFLINE"] = "0"
    os.environ["TRANSFORMERS_OFFLINE"] = "0"
    token = op_token(os.environ.get("HF_TOKEN_OP_REF") or DEFAULT_REF)
    if token is None:
        token = stored_token()
        if token is None:
            print("hf-op: no token: sign in to 1Password (op-session signin) or run hf auth login",
                  file=sys.stderr)
            return 1
        print("hf-op: 1Password token unavailable; using the stored Hugging Face login",
              file=sys.stderr)
    os.environ["HF_TOKEN"] = token
    sys.stdout.flush()
    try:
        os.execvp(argv[0], argv)
    except OSError as error:
        print(f"hf-op: {argv[0]}: {error.strerror}", file=sys.stderr)
        return 127


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
