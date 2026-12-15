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

from mixed_observations import latency_sample_counts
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
# Expected client counts for the synthetic fixtures. Keep these explicit and
# independent of the response parser and the mock's wire-length calculation.
EXPECTED_PROMPT = {'chat-short': 31, 'chat-medium': 696, 'chat-long-stream': 40227,
                   'chat-long-mixed-script': 40227, 'responses-stream': 696}
EXPECTED_OUTPUT = 8
EXPECTED_TEXT = ''.join(TEXT)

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
    require(len(wire) == size, f'{case}: fixture size {len(wire)} != {size}')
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


class ValidationError(ValueError):
    """A synthetic workload or measured reply violated the acceptance contract."""


def require(condition, message):
    # Never use assert for checks that determine whether results are published.
    if not condition:
        raise ValidationError(message)


def validate_usage(case, usage, *, responses):
    keys = ('input_tokens', 'output_tokens', 'total_tokens') if responses else (
        'prompt_tokens', 'completion_tokens', 'total_tokens')
    prompt = EXPECTED_PROMPT[case]
    expected = (prompt, EXPECTED_OUTPUT, prompt + EXPECTED_OUTPUT)
    counts = tuple(usage.get(key) for key in keys) if isinstance(usage, dict) else ()
    require(len(counts) == len(expected)
            and all(type(value) is int for value in counts) and counts == expected,
            f'{case}: usage mismatch (expected {dict(zip(keys, expected))})')


def json_object(case, payload):
    try:
        event = json.loads(payload)
    except (ValueError, UnicodeError) as exc:
        raise ValidationError(f'{case}: invalid response JSON') from exc
    require(isinstance(event, dict), f'{case}: expected a JSON object')
    return event


def sse_data(case, response):
    """Yield complete SSE data events, ignoring legal non-data fields and comments."""
    parts = []
    size = 0
    for raw in iter(response.readline, b''):
        line = raw.rstrip(b'\r\n')
        if not line:
            if parts:
                yield b'\n'.join(parts)
                parts.clear()
                size = 0
        elif line == b'data' or line.startswith(b'data:'):
            data = line[5:] if line.startswith(b'data:') else b''
            data = data.removeprefix(b' ')
            size += len(data)
            require(len(parts) < 1024 and size <= 1 << 20, f'{case}: SSE event too large')
            parts.append(data)
    require(not parts, f'{case}: unterminated SSE event')


def stream_reply(case, path, response):
    require(response.getheader('Content-Type', '').split(';', 1)[0].strip().lower()
            == 'text/event-stream', f'{case}: expected text/event-stream')
    content = []
    first = last = None
    max_gap = 0
    stopped = usage_seen = completed = done = False

    def record(delta):
        nonlocal first, last, max_gap
        require(isinstance(delta, str), f'{case}: invalid text delta')
        if not delta:
            return
        now = time.perf_counter_ns()
        if first is None:
            first = now
        else:
            max_gap = max(max_gap, now - last)
        last = now
        content.append(delta)

    for payload in sse_data(case, response):
        require(not done, f'{case}: data after [DONE]')
        if payload == b'[DONE]':
            # The Responses bridge may add its own sentinel after completion.
            require(completed if path == RESPONSES else usage_seen, f'{case}: early [DONE]')
            done = True
            continue
        require(not completed, f'{case}: data after response.completed')
        event = json_object(case, payload)
        require(event.get('error') is None, f'{case}: in-band stream error')
        if path == RESPONSES:
            kind = event.get('type')
            require(isinstance(kind, str) and kind.startswith('response.'),
                    f'{case}: unexpected Responses event')
            require(kind not in ('response.failed', 'response.incomplete', 'response.cancelled', 'response.error'),
                    f'{case}: unsuccessful terminal event')
            if kind == 'response.output_text.delta':
                record(event.get('delta'))
            result = event.get('response')
            if kind == 'response.completed':
                require(bool(content), f'{case}: completion before content')
                require(isinstance(result, dict) and result.get('status') == 'completed',
                        f'{case}: unsuccessful response.completed')
                validate_usage(case, result.get('usage'), responses=True)
                completed = True
            elif isinstance(result, dict):
                require(result.get('usage') is None, f'{case}: usage before completion')
            continue

        require(not usage_seen, f'{case}: expected [DONE] after Chat usage')
        choices = event.get('choices')
        require(isinstance(choices, list) and len(choices) <= 1, f'{case}: invalid Chat choices')
        for choice in choices:
            require(isinstance(choice, dict) and choice.get('index', 0) == 0, f'{case}: unexpected Chat choice')
            delta = choice.get('delta')
            require(isinstance(delta, dict), f'{case}: invalid Chat delta')
            if delta.get('content') is not None:
                require(not stopped, f'{case}: content after Chat stop')
                record(delta['content'])
            finish = choice.get('finish_reason')
            if finish is not None:
                require(finish == 'stop' and bool(content) and not stopped, f'{case}: unexpected Chat stop')
                stopped = True
        if event.get('usage') is not None:
            require(stopped and not choices, f'{case}: expected final usage after Chat stop')
            validate_usage(case, event['usage'], responses=False)
            usage_seen = True

    require(completed if path == RESPONSES else stopped and usage_seen and done,
            f'{case}: incomplete stream')
    return ''.join(content), first, max_gap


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
            require(r.status in (401, 403), f'{case}: unexpected authorization status {r.status}')
            r.read()
            return
        if r.status != 200:
            # Do not retain arbitrary error response text.
            raise ValidationError(f'{case}: unexpected status {r.status} ({len(r.read())} response bytes)')
        first = None
        max_gap = 0
        if stream:
            content, first, max_gap = stream_reply(case, path, r)
        else:
            answer = json_object(case, r.read())
            require(answer.get('error') is None, f'{case}: in-band response error')
            validate_usage(case, answer.get('usage'), responses=False)
            choices = answer.get('choices')
            require(isinstance(choices, list) and len(choices) == 1 and isinstance(choices[0], dict),
                    f'{case}: invalid Chat choices')
            choice = choices[0]
            require(choice.get('finish_reason') == 'stop' and choice.get('index', 0) == 0,
                    f'{case}: unexpected Chat stop')
            message = choice.get('message')
            require(isinstance(message, dict), f'{case}: invalid Chat message')
            content = message.get('content')
        require(content == EXPECTED_TEXT, f'{case}: content mismatch')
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
        require(usage_snapshot(db) == n0, 'denials changed billing')
        require(api(f['mock_url'] + '/health')['requests'] == provider_count, 'denials reached upstream')
        exercise(f, list(CASES) * 2, 1)
        before = wait_usage(db, n0[1] + 2 * len(CASES))
        before_mock = api(f['mock_url'] + '/health')['requests']
        resources = Resources(f['pids'])
        start = time.monotonic()

        def timed_workload():
            cases = scenario(num, args.heavy)
            started = time.monotonic()
            samples = exercise(f, cases, args.concurrency)
            return samples, time.monotonic() - started

        try:
            if pprof_port:
                with ThreadPoolExecutor(max_workers=1) as observer:
                    def capture():
                        op = build_opener(ProxyHandler({}))
                        with op.open(f['pprof_url'] + '/profile?seconds=5', timeout=12) as r:
                            (args.output / 'gateway.cpu').write_bytes(r.read(16 * 1024 * 1024))
                    pending = observer.submit(capture)
                    rows, reply_seconds = timed_workload()
                    pending.result()
            else:
                rows, reply_seconds = timed_workload()
            after = wait_usage(db, before[1] + num)
            require(after[0] > before[0] and after[1] - before[1] == num,
                    'successful requests did not settle exactly once')
            require(api(f['mock_url'] + '/health')['requests'] - before_mock == num, 'dispatch count mismatch')
        finally:
            sampling = resources.finish(num, time.monotonic() - start)
    report = {'label': label, 'repeat': repeat, 'sha256': sha256(binary),
              'billing': [after[0]-before[0], after[1]-before[1]],
              'rps': num / reply_seconds, 'resources': sampling,
              'latency_sample_counts': latency_sample_counts(rows), 'samples': rows}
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
        require(all(t['billing'] == trials[0]['billing'] for t in trials), 'A/B billing differs')
    (args.output / 'complete').touch()


if __name__ == '__main__':
    main()
