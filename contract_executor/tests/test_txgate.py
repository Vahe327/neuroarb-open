"""Run with: python3 -m unittest contract_executor.tests.test_txgate"""

import ast
import asyncio
import os
import pathlib
import tempfile
import time
import unittest
from unittest import mock

from contract_executor.solana.jito_protection import JitoProtection

PACKAGE = pathlib.Path(__file__).resolve().parents[1]

# Calls that sign or submit a transaction.
SUBMIT_CALLS = {"sign_transaction", "send_raw_transaction", "send_transaction", "transfer",
                "send_protected_bundle", "VersionedTransaction"}


class _Session:
    closed = False

    def __init__(self):
        self.posts = 0

    def post(self, *args, **kwargs):
        self.posts += 1
        raise ConnectionError("fake relay")


class GateTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.path = os.path.join(self.dir.name, "txgate")
        patcher = mock.patch.dict(os.environ, {"NEUROARB_TXGATE_FILE": self.path})
        patcher.start()
        self.addCleanup(patcher.stop)

    def write(self, content):
        with open(self.path, "w", encoding="ascii") as handle:
            handle.write(content)

    def bundle(self):
        jito = JitoProtection()
        session = _Session()
        jito._ensure_session = lambda: session
        try:
            asyncio.run(jito.send_protected_bundle(transactions=[b"signed"]))
        except Exception:
            pass
        return session.posts

    def test_closed_gate_blocks_bundle(self):
        for content in (None, "deny\n", "allow 1\n", "allow x\n"):
            if content is not None:
                self.write(content)
            self.assertEqual(self.bundle(), 0, content)

    def test_open_gate_allows_bundle(self):
        self.write("allow %d\n" % (time.time() + 60))
        self.assertEqual(self.bundle(), 1)

    def test_every_submit_call_follows_a_gate_check(self):
        for source in PACKAGE.rglob("*.py"):
            if "tests" in source.parts:
                continue
            for function in ast.walk(ast.parse(source.read_text(encoding="utf-8"))):
                if not isinstance(function, (ast.FunctionDef, ast.AsyncFunctionDef)):
                    continue
                checks, submits = [], []
                for node in ast.walk(function):
                    if not isinstance(node, ast.Call):
                        continue
                    name = getattr(node.func, "attr", getattr(node.func, "id", ""))
                    if name == "ensure_open":
                        checks.append(node.lineno)
                    elif name in SUBMIT_CALLS:
                        submits.append(node.lineno)
                for line in submits:
                    self.assertTrue(
                        any(check < line for check in checks),
                        "%s:%d submits without a gate check" % (source, line),
                    )


if __name__ == "__main__":
    unittest.main()
