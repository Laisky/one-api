"""Exercise the mixed benchmark with real subprocesses and loopback HTTP."""
from contextlib import contextmanager
import json
import os
from pathlib import Path
import sys
import tempfile
import time
from types import SimpleNamespace
import unittest
from unittest.mock import patch
from urllib.request import ProxyHandler, Request, build_opener

import mixed
import run


# The test gateway verifies its environment and implements only the fixture's
# setup routes; all streaming assertions exercise the actual mock subprocess.
GATEWAY = """from http.server import BaseHTTPRequestHandler, HTTPServer
import os
from pathlib import Path
assert Path(os.environ['TIKTOKEN_CACHE_DIR'], 'fixture-marker').is_file()
assert 'ONEAPI_MIXED_MOCK_PACE' not in os.environ
class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.end_headers()
        self.wfile.write(b'{"success": true}')
    do_POST = do_GET
HTTPServer(('127.0.0.1', int(os.environ['PORT'])), Handler).serve_forever()
"""


class MixedFixtureTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.gateway = self.root / 'gateway'
        self.gateway.write_text(f'#!{sys.executable}\n{GATEWAY}')
        self.gateway.chmod(0o700)
        self.cache = self.root / 'cache'
        self.cache.mkdir()
        (self.cache / 'fixture-marker').touch()
        self.args = SimpleNamespace(token_cache=self.cache, debug_logs=False, requests=4, profile=False,
                                    mock_pace=0.08)

    def test_fixture_resolves_paths_from_the_caller(self):
        command = [sys.executable, str(Path(mixed.__file__).resolve()), '--mock']
        cases = ((Path('gateway'), self.cache), (self.gateway, Path('cache')))
        with contextmanager_chdir(self.root):
            for binary, cache in cases:
                with self.subTest(binary=binary, cache=cache):
                    self.args.token_cache = cache
                    with run.fixture(self.args, binary, mock_command=command) as launched:
                        self.assertNotEqual(launched['root'], self.root)
                        self.assertEqual(run.api(launched['mock_url'] + '/health')['active'], 0)

    def test_mixed_trial_passes_pacing_to_the_real_mock_only(self):
        class Observed(Exception):
            pass

        @contextmanager
        def inspect_fixture(*args, **kwargs):
            with run.fixture(*args, **kwargs) as launched:
                path, _, payload = mixed.request('chat-long-stream')
                auth = launched['upstream_env']['STREAM_PERF_TOKEN']
                req = Request(launched['mock_url'] + path, data=payload, headers={
                    'Authorization': f'Bearer {auth}', 'Content-Type': 'application/json'})
                start = time.monotonic()
                with build_opener(ProxyHandler({})).open(req, timeout=5) as reply:
                    chunks = []
                    for line in reply:
                        data = line.removeprefix(b'data: ').strip()
                        if not data or data == b'[DONE]':
                            continue
                        choices = json.loads(data)['choices']
                        if choices and choices[0]['delta'].get('content'):
                            chunks.append(choices[0]['delta']['content'])
                self.assertEqual(chunks, list(mixed.TEXT))
                self.assertGreaterEqual(time.monotonic() - start, 0.20)
                yield launched

        with patch.dict(os.environ, {'ONEAPI_MIXED_MOCK_PACE': '0.08'}):
            with (patch.object(mixed, 'fixture', inspect_fixture),
                  patch.object(mixed, 'usage_snapshot', side_effect=Observed), self.assertRaises(Observed)):
                mixed.run_trial(self.args, 'test', self.gateway, 1)


@contextmanager
def contextmanager_chdir(path):
    cwd = Path.cwd()
    try:
        os.chdir(path)
        yield
    finally:
        os.chdir(cwd)
