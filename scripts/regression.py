"""Linux, Python 3.11+: paired executable checks; see docs/regression.md."""
import argparse
import collections
import hashlib
import json
import math
import os
from pathlib import Path
import re
import shutil
import statistics
import subprocess
import tempfile
import time
import uuid


def require(ok, message):
    if not ok:
        raise RuntimeError(message)


def percentile(samples, p):
    return sorted(samples)[math.ceil(len(samples) * p) - 1]


def env_for(home):
    env = {k: v for k, v in os.environ.items() if not k.startswith('PAIL_')}
    return dict(env, HOME=str(home), PAIL_AUTHOR='Tester <tester@example.invalid>',
                PAIL_DATE='1700000000', PAIL_TRACE_STORE='1', TOKIO_WORKER_THREADS='1',
                RAYON_NUM_THREADS='1', AWS_EC2_METADATA_DISABLED='true')


def call(binary, env, cwd, *args, timeout=120):
    """Return bytes, process CPU, per-process peak RSS and logical store calls.

    stderr goes to a file, not a pipe: a large trace must not stall the command.
    Only operation names enter the report, never keys or environment values.
    """
    with tempfile.TemporaryFile() as out, tempfile.TemporaryFile() as err:
        # Direct wait4 peak RSS includes Python's pre-exec image. GNU time
        # launches from a small process instead. CPU includes both launchers.
        argv = ['timeout', str(timeout), '/usr/bin/time', '-f', 'peak_kib %M', binary, *args]
        started = time.monotonic()
        with subprocess.Popen(argv, cwd=cwd, env=env, stdout=out, stderr=err) as cmd:
            _, status, usage = os.wait4(cmd.pid, 0)
            cmd.returncode = os.waitstatus_to_exitcode(status)
        elapsed = time.monotonic() - started
        require(cmd.returncode == 0, f'command {args[0]} exited {cmd.returncode}')
        out.seek(0)
        err.seek(0)
        calls = collections.Counter()
        peak = 0
        for line in err:
            if line.startswith(b'peak_kib '):
                peak = int(line.split()[1])
            if line.startswith(b'store '):
                op = re.match(rb'store +\d+ms \+ *\d+ms +(\w+) ', line)
                require(op, 'unexpected store trace format')
                calls[op[1].decode()] += 1
        require(peak > 0, 'no process memory measurement')
        return out.read(), dict(ms=elapsed * 1000, cpu_ms=(usage.ru_utime + usage.ru_stime) * 1000,
                                peak_kib=peak, calls=dict(calls))


def summary(rows, seconds):
    counts = collections.Counter()
    for row in rows:
        counts.update(row['calls'])
    times = [r['ms'] for r in rows]
    return dict(n=len(rows), p50_ms=statistics.median(times), p95_ms=percentile(times, .95),
                p99_ms=percentile(times, .99), ops_s=len(rows) / seconds,
                peak_kib=max(r['peak_kib'] for r in rows),
                cpu_ms_op=statistics.mean(r['cpu_ms'] for r in rows),
                calls=dict(counts), calls_op=sum(counts.values()) / len(rows))


def pair(binary, peer, store, root, count):
    """A fresh CLI per invocation; reads by the other binary are outside timings."""
    env = env_for(root)
    call(binary, env, root, 'init', store)
    env['PAIL_STORE'] = store
    call(binary, env, root, 'put', 'main', '--file', 'data=source', '-m', 'base')
    call(binary, env, root, 'branch', 'draft')
    # A file with a chunked representation plus a different file edited repeatedly.
    require(call(peer, env, root, 'cat', 'draft:data')[0] == (root / 'source').read_bytes(),
            'peer could not reconstruct original content')
    rows = []
    for n in range(count + 1):
        checkout = root / 'checkout'
        t = time.monotonic()
        _, clone = call(binary, env, root, 'clone', store, str(checkout), '-b', 'draft')
        local = env.copy()
        local.pop('PAIL_STORE')
        (checkout / 'counter').write_text(str(n))
        _, add = call(binary, local, checkout, 'add', '-A')
        _, commit = call(binary, local, checkout, 'commit', '-m', f'save {n}')
        wall = time.monotonic() - t
        require((checkout / 'data').read_bytes() == (root / 'source').read_bytes(), 'corrupt checkout')
        shutil.rmtree(checkout)
        if not n:  # warm-up
            continue
        parts = (clone, add, commit)
        calls = collections.Counter()
        for part in parts:
            calls.update(part['calls'])
        rows.append(dict(ms=wall * 1000, cpu_ms=sum(x['cpu_ms'] for x in parts),
                         peak_kib=max(x['peak_kib'] for x in parts), calls=dict(calls)))
    require(call(peer, env, root, 'cat', 'draft:counter')[0] == str(count).encode(), 'peer read')
    head = json.loads(call(peer, env, root, 'log', '--json', 'draft', '-1')[0].splitlines()[0])['id']
    call(peer, env, root, 'put', 'draft', '--delete', 'counter', '--file', 'answer=reply', '-m', 'reply')
    require(call(binary, env, root, 'cat', 'draft:answer')[0] == b'reply', 'reverse read')
    require(call(binary, env, root, 'cat', head + ':counter')[0] == str(count).encode(), 'history changed')
    return dict(head=head, samples=rows, **summary(rows, sum(row['ms'] for row in rows) / 1000))


# Relative gates, not promises of an absolute speed on shared runners. Check
# repeated slowdowns, not one outlying measurement. Counts have no jitter allowance.
def regressions(pairs, *, gateway=False):
    failures = []
    limits = [('p95_ms', 1.50), ('cpu_ms_op', 1.30), ('peak_kib', 1.30), ('ops_s', .75)]
    if gateway:  # A faster read must not hide a slower write or vice versa.
        limits.extend([('put_p95_ms', 1.20), ('get_p95_ms', 1.50), ('range_p95_ms', 1.50)])
    for metric, factor in limits:
        require(all(row[v][metric] > 0 for row in pairs for v in ('upstream', 'candidate')),
                'missing or zero measurement for ' + metric)
        ratios = [row['candidate'][metric] / row['upstream'][metric] for row in pairs]
        if sum((r < factor if factor < 1 else r > factor) for r in ratios) >= math.ceil(.75 * len(pairs)):
            failures.append(metric)
    for row in [] if gateway else pairs:
        a, b = row['upstream'], row['candidate']
        if not a['calls'] or not b['calls'] or b['calls_op'] > a['calls_op']:
            failures.append('store calls')
            break
    return failures


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('upstream', type=Path)
    parser.add_argument('candidate', type=Path)
    parser.add_argument('--rounds', type=int, default=4)
    parser.add_argument('--count', type=int, default=20)
    parser.add_argument('--out', type=Path, default=Path('regression.json'))
    parser.add_argument('--scratch-bucket', help='optional disposable S3 bucket name; writes unique prefixes, no cleanup')
    args = parser.parse_args()
    require(args.rounds >= 4 and args.count >= 10, 'need >=4 rounds of >=10 measured edits')
    binaries = {'upstream': args.upstream.resolve(), 'candidate': args.candidate.resolve()}
    hashes = {k: hashlib.sha256(p.read_bytes()).hexdigest() for k, p in binaries.items()}
    run = uuid.uuid4().hex
    report = dict(run=run, binaries=hashes, pairs=[], complete=False)
    try:
        for i in range(args.rounds):
            result = {}
            for version in list(binaries)[::1 if i % 2 == 0 else -1]:
                peer = 'candidate' if version == 'upstream' else 'upstream'
                with tempfile.TemporaryDirectory() as temp:
                    root = Path(temp).resolve()
                    (root / 'source').write_bytes(hashlib.shake_256(b'data').digest(2 << 20))
                    (root / 'reply').write_bytes(b'reply')
                    store = (f's3://{args.scratch_bucket}/{version}/{run}/{i}' if args.scratch_bucket
                             else (root / 'store').as_uri())
                    result[version] = pair(binaries[version], binaries[peer], store, root, args.count)
                    print(i, version, {k: v for k, v in result[version].items() if k != 'samples'}, flush=True)
            require(result['upstream']['head'] == result['candidate']['head'], 'different commit IDs')
            report['pairs'].append(result)
        report['regressions'] = regressions(report['pairs'])
        report['complete'] = True
        require(not report['regressions'], 'regression: ' + ', '.join(report['regressions']))
    finally:
        args.out.write_text(json.dumps(report, indent=2) + '\n')


if __name__ == '__main__':
    main()
