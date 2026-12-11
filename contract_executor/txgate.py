"""
Transaction gate published by the Go backend (internal/txgate).

Signing and sending are allowed only while the gate file holds
"allow <unix expiry>" with an expiry in the future.
"""

import os
import time

_FILE_ENV = "NEUROARB_TXGATE_FILE"


class TxGateClosed(RuntimeError):
    """Raised when a transaction must not be signed or sent."""


def gate_path() -> str:
    """Return the gate file location, or an empty string if it is unknown."""
    explicit = os.environ.get(_FILE_ENV)
    if explicit:
        return explicit
    home = os.environ.get("HOME")
    return os.path.join(home, ".neuroarb", "txgate") if home else ""


def ensure_open() -> None:
    """Raise TxGateClosed unless the gate is open right now."""
    try:
        with open(gate_path(), "r", encoding="ascii") as handle:
            fields = handle.read(64).split()
        if len(fields) == 2 and fields[0] == "allow" and int(fields[1]) > time.time():
            return
    except (OSError, ValueError):
        pass
    raise TxGateClosed("transaction gate closed")
