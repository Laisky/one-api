"""Exercise the mixed validator against synthetic replies, never against production."""
from contextlib import nullcontext
from io import BytesIO
import os
from pathlib import Path
import subprocess
import sys
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import mixed


def chat_usage(prompt=40227):
    return {'prompt_tokens': prompt, 'completion_tokens': 8, 'total_tokens': prompt + 8}


CHAT_DELTA = {'choices': [{'delta': {'content': ''.join(mixed.TEXT)}, 'finish_reason': None}]}
CHAT_STOP = {'choices': [{'delta': {}, 'finish_reason': 'stop'}]}
CHAT_USAGE = {'choices': [], 'usage': chat_usage()}
DONE = b'[DONE]'
RESPONSE_DELTA = {'type': 'response.output_text.delta', 'delta': ''.join(mixed.TEXT)}
RESPONSE_COMPLETE = {'type': 'response.completed', 'response': {'status': 'completed',
                     'usage': {'input_tokens': 696, 'output_tokens': 8, 'total_tokens': 704}}}


def frames(*events):
    return b': keepalive\r\nevent: message\r\n' + b''.join(
        b'data: ' + (event if isinstance(event, bytes) else mixed.encode(event)) + b'\r\n\r\n'
        for event in events)


def buffered(usage=None, text=None):
    return mixed.encode({'usage': chat_usage(31) if usage is None else usage,
                         'choices': [{'message': {'content': ''.join(mixed.TEXT) if text is None else text},
                                      'finish_reason': 'stop'}]})


def exercise(case, wire, status=200, unauthorized=False):
    response = BytesIO(wire)
    response.status = status
    response.getheader = lambda *args: 'text/event-stream'
    with patch.object(mixed, 'HTTPConnection') as conn:
        conn.return_value.getresponse.return_value = response
        return mixed.exercise({'url': 'http://127.0.0.1:1', 'env': {'STREAM_PERF_TOKEN': 'fixture'}},
                              [case], 1, unauthorized=unauthorized)


def invoke(out, mode):
    argv = ['mixed.py', '--binary', 'a', '--baseline', 'b', '--token-cache', str(out.parent),
            '--output', str(out), '--requests', '4', '--repeats', '1']
    bills = [{'billing': [4, 4]}] * 2
    if mode == 'billing':
        bills = [{'billing': [4, 4]}, {'billing': [5, 4]}]
    if mode == 'dispatch':
        # No HTTP or real database: isolate production of the trial report.
        f = {'root': out.parent, 'mock_url': 'http://local', 'pids': []}
        resources = SimpleNamespace(finish=lambda *_: {})
        real_trial = mixed.run_trial

        def first_trial(*args):
            if len(bills) == 2:
                bills.pop()
                return real_trial(*args)
            return {'billing': [4, 4]}

        with (patch.object(mixed.sys, 'argv', argv),
              patch.object(mixed, 'run_trial', side_effect=first_trial),
              patch.object(mixed, 'fixture', return_value=nullcontext(f)),
              patch.object(mixed, 'usage_snapshot', return_value=(0, 0)),
              patch.object(mixed, 'api', side_effect=[{'requests': n} for n in (0, 0, 10, 13)]),
              patch.object(mixed, 'exercise', return_value=[]),
              patch.object(mixed, 'wait_usage', side_effect=[(10, 10), (14, 14)]),
              patch.object(mixed, 'Resources', return_value=resources),
              patch.object(mixed, 'sha256', return_value='fixture')):
            mixed.main()
        return

    def trial(*_):
        if mode == 'content':
            exercise('chat-short', buffered(text='not the expected reply'))
        if mode == 'authorization':
            exercise('chat-short', b'{}', unauthorized=True)
        return bills.pop(0)

    with patch.object(mixed.sys, 'argv', argv), patch.object(mixed, 'run_trial', side_effect=trial):
        mixed.main()


class MixedValidationTest(unittest.TestCase):
    def test_profile_wait_does_not_count_as_workload_time(self):
        for profile in (False, True):
            with self.subTest(profile=profile), TemporaryDirectory() as tmp:
                root = Path(tmp)
                clock = [0.0]

                calls = iter((False, False, True))

                def exercise_workload(*_a, **_k):
                    if not next(calls):
                        return None
                    clock[0] += 0.25
                    return [{'total_ms': 1, 'first_content_ms': None, 'max_content_gap_ms': None}] * 4

                class Observer:
                    def result(self):
                        clock[0] += 5.0
                        self.capture()

                    def submit(self, callback):
                        self.capture = callback
                        return self

                f = {'root': root, 'mock_url': 'http://local', 'pprof_url': 'http://local',
                     'pids': []}
                args = SimpleNamespace(requests=4, profile=profile, mock_pace=0, output=root,
                                       heavy=False, concurrency=1)
                with (patch.object(mixed, 'fixture', return_value=nullcontext(f)),
                      patch.object(mixed, 'usage_snapshot', return_value=(0, 0)),
                      patch.object(mixed, 'api', side_effect=[{'requests': n} for n in (0, 0, 10, 14)]),
                      patch.object(mixed, 'exercise', side_effect=exercise_workload),
                      patch.object(mixed, 'wait_usage', side_effect=[(10, 10), (14, 14)]),
                      patch.object(mixed, 'Resources', return_value=SimpleNamespace(finish=lambda *_: {})),
                      patch.object(mixed, 'sha256', return_value='fixture'),
                      patch.object(mixed, 'free_port', return_value=1),
                      patch.object(mixed, 'ThreadPoolExecutor', return_value=nullcontext(Observer())),
                      patch.object(mixed, 'build_opener', return_value=SimpleNamespace(
                          open=lambda *_a, **_k: BytesIO(b'profile'))),
                      patch.object(mixed.time, 'monotonic', side_effect=lambda: clock[0])):
                    result = mixed.run_trial(args, 'candidate', Path('fixture'), 1)
                self.assertEqual((root / 'gateway.cpu').exists(), profile)
                self.assertEqual(result['rps'], 16.0)

    def test_publication_checks_in_all_python_modes(self):
        commands = [([], None), (['-O'], None), ([], '1')]
        reasons = {'billing': 'A/B billing differs', 'content': 'content mismatch',
                   'authorization': 'unexpected authorization status', 'dispatch': 'dispatch count mismatch'}
        with TemporaryDirectory() as tmp:
            for i, (flags, optimize) in enumerate(commands):
                env = os.environ.copy()
                env.pop('PYTHONOPTIMIZE', None)
                if optimize:
                    env['PYTHONOPTIMIZE'] = optimize
                for mode in ['valid', *reasons]:
                    with self.subTest(flags=flags, optimize=optimize, mode=mode):
                        out = Path(tmp) / f'{i}-{mode}'
                        p = subprocess.run([sys.executable, *flags, __file__, 'publication', str(out), mode],
                                           env=env, capture_output=True, text=True, timeout=15)
                        if mode == 'valid':
                            self.assertEqual(p.returncode, 0, p.stderr)
                            self.assertTrue((out / 'complete').exists())
                        else:
                            self.assertFalse((out / 'complete').exists())
                            self.assertNotEqual(p.returncode, 0, p.stdout)
                            self.assertIn(reasons[mode], p.stderr)

    def test_invalid_client_responses(self):
        bad_usage = {'prompt_tokens': 0, 'completion_tokens': 8, 'total_tokens': -1}
        cases = [
            ('buffered counts', 'chat-short', buffered(bad_usage)),
            ('usage bool is not a token count', 'chat-short', buffered({**chat_usage(31), 'total_tokens': True})),
            ('early DONE', 'chat-long-stream', frames(DONE, CHAT_DELTA, CHAT_STOP, CHAT_USAGE)),
            ('early completed', 'responses-stream', frames(RESPONSE_COMPLETE, RESPONSE_DELTA)),
            ('missing chat usage', 'chat-long-stream', frames(CHAT_DELTA, CHAT_STOP, DONE)),
            ('duplicate chat usage', 'chat-long-stream', frames(CHAT_DELTA, CHAT_STOP, CHAT_USAGE, CHAT_USAGE, DONE)),
            ('chat data after DONE', 'chat-long-stream', frames(CHAT_DELTA, CHAT_STOP, CHAT_USAGE, DONE, {'choices': []})),
            ('chat error after DONE', 'chat-long-stream', frames(CHAT_DELTA, CHAT_STOP, CHAT_USAGE, DONE, {'error': {}})),
            ('chat duplicate DONE', 'chat-long-stream', frames(CHAT_DELTA, CHAT_STOP, CHAT_USAGE, DONE, DONE)),
            ('chat extra stop', 'chat-long-stream', frames(CHAT_DELTA, CHAT_STOP, CHAT_STOP, CHAT_USAGE, DONE)),
            ('responses no usage', 'responses-stream', frames(RESPONSE_DELTA, {'type': 'response.completed',
                                                                       'response': {'status': 'completed'}})),
            ('responses duplicate completed', 'responses-stream', frames(RESPONSE_DELTA, RESPONSE_COMPLETE, RESPONSE_COMPLETE)),
            ('responses content after completion', 'responses-stream', frames(RESPONSE_DELTA, RESPONSE_COMPLETE, RESPONSE_DELTA)),
            ('responses error after completed', 'responses-stream', frames(RESPONSE_DELTA, RESPONSE_COMPLETE, {'type': 'error'})),
            ('unterminated frame', 'chat-long-stream', frames(CHAT_DELTA, CHAT_STOP, CHAT_USAGE, DONE).rstrip(b'\r\n')),
        ]
        for name, case, payload in cases:
            with self.subTest(name=name):
                with self.assertRaisesRegex(mixed.ValidationError, 'chat-|responses-stream'):
                    exercise(case, payload)

    def test_valid_client_frames(self):
        for name, case, payload in [
            ('buffered Chat', 'chat-short', buffered()),
            ('streaming Chat', 'chat-long-stream', frames(CHAT_DELTA, CHAT_STOP, CHAT_USAGE, DONE) + b': end\n\n'),
            ('multiline SSE', 'chat-long-stream', frames(CHAT_DELTA, CHAT_STOP, CHAT_USAGE, DONE).replace(
                b'"choices":[', b'"choices":\n' + b'data: [', 1)),
            ('Responses', 'responses-stream', frames({'type': 'response.created'}, RESPONSE_DELTA, RESPONSE_COMPLETE)),
            ('Responses bridge sentinel', 'responses-stream', frames(RESPONSE_DELTA, RESPONSE_COMPLETE, DONE)),
        ]:
            with self.subTest(name=name):
                row, = exercise(case, payload)
                self.assertEqual(row['case'], case)
                if case == 'chat-short':
                    self.assertIsNone(row['first_content_ms'])
                else:
                    self.assertIsNotNone(row['first_content_ms'])
                    self.assertEqual(row['max_content_gap_ms'], 0)


if __name__ == '__main__':
    if sys.argv[1:2] == ['publication']:
        invoke(Path(sys.argv[2]), sys.argv[3])
    else:
        unittest.main()
