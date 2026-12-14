#!/usr/bin/env python3
"""Replay synthetic request shapes derived from aggregate logs against real gateway binaries."""
from __future__ import annotations

import argparse
from concurrent.futures import ThreadPoolExecutor
from functools import lru_cache
from http.client import HTTPConnection
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import math
import os
from pathlib import Path
import random
import sys
from threading import Lock, local
import time
from urllib.request import ProxyHandler, build_opener

from run import Resources, api, fixture, free_port, sha256, usage_snapshot, wait_usage


CHAT = '/v1/chat/completions'
RESPONSES = '/v1/responses'
MODEL = 'gpt-4o-mini'
MOCK_PACE_ENV = 'ONEAPI_MIXED_MOCK_PACE'
TEXT = ('Hello', ' 世界', ' 👋')
MODEL_WORDS = (' read each sample and plan the work; check every item before you write. '
               ' Return a short clear answer based only on the text. ')
CASES = {
    'chat-short': (CHAT, 95, False),
    'chat-medium': (CHAT, 3170, False),
    'chat-long-stream': (CHAT, 148821, True),
    'chat-long-mixed-script': (CHAT, 148821, True),
    'responses-stream': (RESPONSES, 1689, True),
}
# The log source supplies sizes and route weights; script mix is a deliberate test control.
WEIGHTS = {'chat-short': 68, 'chat-medium': 20, 'chat-long-stream': 8,
           'chat-long-mixed-script': 3, 'responses-stream': 1}


def encode(value):
    return json.dumps(value, separators=(',', ':'), ensure_ascii=False).encode()


@lru_cache(maxsize=len(CASES))
def request(case):
    """Build a request with ordinary synthetic words and the target wire size."""
    path, size, stream = CASES[case]
    if path == RESPONSES:
        body = {'model': MODEL, 'stream': stream, 'input': ''}
        supply = lambda text: body.update(input=text)
    else:
        body = {'model': MODEL, 'stream': stream, 'messages': [{'role': 'user', 'content': ''}]}
        if stream:
            body['stream_options'] = {'include_usage': True}
        supply = lambda text: body['messages'][0].update(content=text)
    remaining = size - len(encode(body))
    words = MODEL_WORDS
    if case == 'chat-long-mixed-script':
        words += ' 请简单说明。設計変更の要点。 voici la réponse. جواب موجز 🙂 '
    piece = words.encode()
    text = (piece * (remaining // len(piece))).decode() + MODEL_WORDS[:remaining % len(piece)]
    text += ' ' * (remaining - len(text.encode()))
    supply(text)
    wire = encode(body)
    assert len(wire) == size
    return path, stream, wire


class Mock(BaseHTTPRequestHandler):
    """Serve fixed Chat replies; the real gateway may adapt them to Responses."""

    protocol_version = 'HTTP/1.1'
    counts = {'requests': 0, 'active': 0, 'cancelled': 0}
    mutex = Lock()
    pace = 0.0

    def log_message(self, *_):
        pass

    def reply(self, code, value):
        wire = encode(value)
        self.send_response(code)
        self.send_header('Content-Type', 'application/json')
        self.send_header('Content-Length', str(len(wire)))
        self.end_headers()
        self.wfile.write(wire)

    def do_GET(self):
        self.reply(200 if self.path == '/health' else 404, self.counts.copy())

    def do_POST(self):
        if self.headers.get('Authorization') != 'Bearer ' + os.environ['STREAM_PERF_UPSTREAM_TOKEN']:
            self.reply(401, {'error': {'message': 'wrong fixture authorization'}})
            return
        length = int(self.headers.get('Content-Length', '0'))
        if not 0 < length <= 200000:
            self.reply(400, {'error': {'message': 'unexpected fixture size'}})
            return
        body = json.loads(self.rfile.read(length))
        if self.path != CHAT or body.get('model') != MODEL or not body.get('messages'):
            self.reply(400, {'error': {'message': 'unexpected fixture request shape'}})
            return
        with self.mutex:
            self.counts['requests'] += 1
            self.counts['active'] += 1
        try:
            prompt = 40227 if length > 100000 else (696 if length > 500 else 31)
            usage = {'prompt_tokens': prompt, 'completion_tokens': 8, 'total_tokens': prompt + 8}
            envelope = {'id': 'chatcmpl-ephemeral', 'model': MODEL, 'created': 1}
            if not body.get('stream'):
                self.reply(200, {**envelope, 'object': 'chat.completion', 'usage': usage,
                           'choices': [{'index': 0, 'message': {'role': 'assistant', 'content': ''.join(TEXT)},
                                        'finish_reason': 'stop'}]})
                return
            self.send_response(200)
            self.send_header('Content-Type', 'text/event-stream')
            self.send_header('Transfer-Encoding', 'chunked')
            self.end_headers()

            def chunk(data):
                wire = b'data: ' + data + b'\n\n'
                self.wfile.write(f'{len(wire):x}\r\n'.encode() + wire + b'\r\n')
                self.wfile.flush()

            chunk(encode({**envelope, 'object': 'chat.completion.chunk',
                          'choices': [{'index': 0, 'delta': {'role': 'assistant'}, 'finish_reason': None}]}))
            for data in TEXT:
                if self.pace:
                    time.sleep(self.pace)
                chunk(encode({**envelope, 'object': 'chat.completion.chunk',
                              'choices': [{'index': 0, 'delta': {'content': data}, 'finish_reason': None}]}))
            chunk(encode({**envelope, 'object': 'chat.completion.chunk',
                          'choices': [{'index': 0, 'delta': {}, 'finish_reason': 'stop'}]}))
            chunk(encode({**envelope, 'object': 'chat.completion.chunk', 'choices': [], 'usage': usage}))
            chunk(b'[DONE]')
            self.wfile.write(b'0\r\n\r\n')
            self.wfile.flush()
        except (BrokenPipeError, ConnectionResetError):
            with self.mutex:
                self.counts['cancelled'] += 1
        finally:
            with self.mutex:
                self.counts['active'] -= 1


def parse_mock_pace(raw):
    pace = float(raw)
    if not math.isfinite(pace) or pace < 0:
        raise ValueError('mock pace must be finite and nonnegative')
    return pace


def serve_mock():
    p = argparse.ArgumentParser()
    p.add_argument('-mode', choices=['mock'], required=True)
    p.add_argument('-listen', required=True)
    p.add_argument('--pace', default=os.environ.get(MOCK_PACE_ENV, '0'), type=parse_mock_pace)
    a = p.parse_args(sys.argv[2:])
    host, port = a.listen.split(':')
    if host != '127.0.0.1':
        raise ValueError('mixed workload mock must bind loopback')
    Mock.pace = a.pace
    with ThreadingHTTPServer((host, int(port)), Mock) as server:
        server.serve_forever()


def exercise(f, cases, concurrency, unauthorized=False):
    """Use real HTTP, requiring exact content, usage and termination."""
    port = int(f['url'].split(':')[2].split('/')[0])
    token = 'invalid-fixture' if unauthorized else f['env']['STREAM_PERF_TOKEN']
    sockets = []
    connection_by_worker = local()

    def execute(case):
        conn = getattr(connection_by_worker, 'conn', None)
        if conn is None:
            conn = HTTPConnection('127.0.0.1', port, timeout=20)
            sockets.append(conn)
            connection_by_worker.conn = conn
        path, stream, wire = request(case)
        t0 = time.perf_counter_ns()
        conn.request('POST', path, wire, {'Authorization': 'Bearer ' + token, 'Content-Type': 'application/json'})
        r = conn.getresponse()
        header = time.perf_counter_ns()
        if unauthorized:
            assert r.status in (401, 403), (case, r.status)
            r.read()
            return
        if r.status != 200:
            # Do not retain arbitrary error response text.
            raise AssertionError((case, 'unexpected status', r.status, len(r.read())))
        content = []
        first = last = None
        max_gap = 0
        finished = done = 0
        usage = None
        if stream:
            assert 'text/event-stream' in r.getheader('Content-Type', '')
            for line in iter(r.readline, b''):
                if not line.startswith(b'data:'):
                    continue
                payload = line[5:].strip()
                if payload == b'[DONE]':
                    done += 1
                    continue
                event = json.loads(payload)
                if path == RESPONSES:
                    delta = event.get('delta') if event.get('type') == 'response.output_text.delta' else None
                    if event.get('type') == 'response.completed':
                        finished += 1
                        usage = event['response']['usage']['output_tokens']
                else:
                    ch = next(iter(event.get('choices', [])), {})
                    delta = ch.get('delta', {}).get('content')
                    finished += ch.get('finish_reason') == 'stop'
                    if event.get('usage'):
                        usage = event['usage']['completion_tokens']
                if delta:
                    now = time.perf_counter_ns()
                    if first is None:
                        first = now
                    elif last is not None:
                        max_gap = max(max_gap, now-last)
                    last = now
                    content.append(delta)
            assert (finished, usage) == (1, 8), (case, finished, usage)
            if path == CHAT:
                assert done == 1, (case, done)
        else:
            answer = json.loads(r.read())
            assert answer['usage']['completion_tokens'] == 8
            content = [answer['choices'][0]['message']['content']]
        assert ''.join(content) == ''.join(TEXT), case
        end = time.perf_counter_ns()
        return {'case': case, 'headers_ms': (header-t0)/1e6,
                'first_content_ms': ((first-t0)/1e6 if first is not None else None),
                'total_ms': (end-t0)/1e6,
                'max_content_gap_ms': max_gap/1e6 if stream else None}

    try:
        with ThreadPoolExecutor(max_workers=concurrency) as workers:
            return list(workers.map(execute, cases))
    finally:
        for conn in sockets:
            conn.close()


def scenario(count, heavy):
    if heavy:
        return ['chat-long-stream'] * count
    schedule = [name for name, weight in WEIGHTS.items() for _ in range(weight)]
    random.Random(20261214).shuffle(schedule)
    return [schedule[i % len(schedule)] for i in range(count)]


def run_trial(args, label, binary, repeat):
    num = args.requests
    pprof_port = free_port() if args.profile else None
    with fixture(args, binary, pprof_port=pprof_port,
                 mock_command=[sys.executable, str(Path(__file__).resolve()), '--mock',
                               '--pace', str(args.mock_pace)]) as f:
        db = f['root'] / 'one-api.db'
        n0 = usage_snapshot(db)
        provider_count = api(f['mock_url'] + '/health')['requests']
        exercise(f, list(CASES), 1, unauthorized=True)
        assert usage_snapshot(db) == n0
        assert api(f['mock_url'] + '/health')['requests'] == provider_count, 'denials reached upstream'
        exercise(f, list(CASES) * 2, 1)
        before = wait_usage(db, n0[1] + 2 * len(CASES))
        before_mock = api(f['mock_url'] + '/health')['requests']
        resources = Resources(f['pids'])
        start = time.monotonic()
        try:
            if pprof_port:
                with ThreadPoolExecutor(max_workers=1) as observer:
                    def capture():
                        op = build_opener(ProxyHandler({}))
                        with op.open(f['pprof_url'] + '/profile?seconds=5', timeout=12) as r:
                            (args.output / 'gateway.cpu').write_bytes(r.read(16 * 1024 * 1024))
                    pending = observer.submit(capture)
                    rows = exercise(f, scenario(num, args.heavy), args.concurrency)
                    pending.result()
            else:
                rows = exercise(f, scenario(num, args.heavy), args.concurrency)
            reply_seconds = time.monotonic() - start
            after = wait_usage(db, before[1] + num)
            assert after[0] > before[0], 'successful requests did not settle'
            assert api(f['mock_url'] + '/health')['requests'] - before_mock == num, 'dispatch count mismatch'
        finally:
            sampling = resources.finish(num, time.monotonic() - start)
    report = {'label': label, 'repeat': repeat, 'sha256': sha256(binary),
              'billing': [after[0]-before[0], after[1]-before[1]],
              'rps': num / reply_seconds, 'resources': sampling, 'samples': rows}
    output = args.output / f'{label}-{repeat}.json'
    output.write_text(json.dumps(report, indent=2) + '\n')
    print(label, repeat, 'verified', num, 'metered requests', flush=True)
    return report


def main():
    if sys.argv[1:2] == ['--mock']:
        serve_mock()
        return
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('--binary', type=Path, required=True)
    p.add_argument('--baseline', type=Path)
    p.add_argument('--token-cache', type=Path, required=True)
    p.add_argument('--output', type=Path, required=True)
    p.add_argument('--concurrency', type=int, default=4)
    p.add_argument('--requests', type=int, default=400)
    p.add_argument('--repeats', type=int, default=5)
    p.add_argument('--heavy', action='store_true')
    p.add_argument('--profile', action='store_true')
    p.add_argument('--debug-logs', action='store_true')
    args = p.parse_args()
    try:
        args.mock_pace = parse_mock_pace(os.environ.get(MOCK_PACE_ENV, '0'))
    except ValueError as error:
        p.error(f'{MOCK_PACE_ENV}: {error}')
    if not 1 <= args.concurrency <= 32 or not 4 <= args.requests <= 2000 or not 1 <= args.repeats <= 10:
        p.error('workload outside bounded local profile')
    if args.profile and (args.baseline or args.repeats != 1):
        p.error('profile separately from the uninstrumented comparison')
    args.output.mkdir()
    manifest = {'cpu_affinity': sorted(os.sched_getaffinity(0)),
                'weights': WEIGHTS, 'shapes': CASES, 'concurrency': args.concurrency,
                'requests': args.requests, 'repeats': args.repeats,
                'heavy': args.heavy, 'profile': args.profile, 'mock_pace_seconds': args.mock_pace}
    (args.output / 'manifest.json').write_text(json.dumps(manifest, indent=2)+'\n')
    for repeat in range(1, args.repeats + 1):
        variants = [('candidate' if args.baseline else 'baseline', args.binary)]
        if args.baseline:
            variants.append(('baseline', args.baseline))
        if repeat % 2:
            variants.reverse()
        trials = [run_trial(args, label, binary, repeat) for label, binary in variants]
        assert all(t['billing'] == trials[0]['billing'] for t in trials), 'A/B billing differs'
    (args.output / 'complete').touch()


if __name__ == '__main__':
    main()
