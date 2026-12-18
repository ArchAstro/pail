"""Compare long-lived pail s3 processes on Linux. No real storage by default."""
import argparse
import concurrent.futures
import contextlib
import hashlib
import json
import os
from pathlib import Path
import secrets
import selectors
import subprocess
import tempfile
import time
import uuid

import boto3
from botocore.config import Config

from regression import call, env_for, percentile, regressions, require


def usage(pid):
    fields = Path(f'/proc/{pid}/stat').read_text().rsplit(')', 1)[1].split()
    cpu = (int(fields[11]) + int(fields[12])) / os.sysconf('SC_CLK_TCK')
    memory = {line.split(':')[0]: int(line.split()[1]) for line in
              Path(f'/proc/{pid}/status').read_text().splitlines()
              if line.startswith(('VmHWM:', 'VmRSS:'))}
    return cpu, memory['VmRSS'], memory['VmHWM']


@contextlib.contextmanager
def server(command, env, clients):
    env = dict(env, PAIL_S3_SECRET=secrets.token_hex(32), GOMAXPROCS='4',
               TOKIO_WORKER_THREADS='4', RAYON_NUM_THREADS='4')
    env.pop('PAIL_TRACE_STORE', None)
    with subprocess.Popen([*command, '--branch', 'draft', '--port', '0', '--write'],
                          env=env, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL) as proc:
        try:
            with selectors.DefaultSelector() as selector:
                selector.register(proc.stdout, selectors.EVENT_READ)
                require(selector.select(timeout=60), 'gateway startup timeout')
            url = proc.stdout.readline().decode().strip()
            require(url.startswith('http://127.0.0.1:'), 'expected local endpoint')
            config = Config(signature_version='s3v4', retries={'max_attempts': 0},
                            s3={'addressing_style': 'path'}, max_pool_connections=clients)
            s3 = boto3.client('s3', endpoint_url=url, region_name='us-east-1', config=config,
                              aws_access_key_id='pail', aws_secret_access_key=env['PAIL_S3_SECRET'])
            with contextlib.closing(s3) as client:
                yield proc, client
        finally:
            proc.kill()


def window(server_pair, data, wave, clients, count):
    proc, client = server_pair

    def worker(i):
        samples = []
        for j in range(count):
            body = hashlib.shake_256(f'{wave}:{i}:{j}'.encode()).digest(32768)
            path = f'client-{i}'
            start = time.monotonic_ns()
            client.put_object(Bucket='pail', Key=path, Body=body)
            put = time.monotonic_ns()
            reply = client.get_object(Bucket='pail', Key=path)['Body'].read()
            get = time.monotonic_ns()
            sliced = client.get_object(Bucket='pail', Key='data', Range='bytes=999000-1003095')['Body'].read()
            end = time.monotonic_ns()
            require(reply == body and sliced == data[999000:1003096], 'wrong data')
            samples.append([(put-start)/1e6, (get-put)/1e6, (end-get)/1e6])
        return samples

    cpu, rss, _ = usage(proc.pid)
    start = time.monotonic()
    with concurrent.futures.ThreadPoolExecutor(clients) as pool:
        samples = [s for batch in pool.map(worker, range(clients)) for s in batch]
    seconds = time.monotonic()-start
    after, end_rss, peak = usage(proc.pid)
    latency = [sum(s) for s in samples]
    stages = {name: percentile(times, .95) for name, times in
              zip(('put_p95_ms', 'get_p95_ms', 'range_p95_ms'), zip(*samples))}
    return dict(n=len(samples), seconds=seconds, ops_s=len(samples)/seconds, **stages,
                cpu_ms_op=1000*(after-cpu)/len(samples), rss_start_kib=rss, rss_kib=end_rss,
                peak_kib=peak, p50_ms=percentile(latency, .5), p95_ms=percentile(latency, .95),
                p99_ms=percentile(latency, .99), samples=samples)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('candidate', type=Path)
    ref = parser.add_mutually_exclusive_group()
    ref.add_argument('--oracle', type=Path, help='standalone Go pail-s3 (comparison only)')
    ref.add_argument('--previous', type=Path, help='earlier native pail binary (enables regression gates)')
    parser.add_argument('--clients', type=int, default=2)
    parser.add_argument('--rounds', type=int, default=4)
    parser.add_argument('--count', type=int, default=12)
    parser.add_argument('--out', type=Path, default=Path('gateway.json'))
    parser.add_argument('--scratch-bucket', help='optional disposable S3 bucket; leaves unique prefixes for inspection')
    args = parser.parse_args()
    require(args.rounds >= 4 and args.count >= 10 and args.clients > 0, 'invalid sample size')
    commands = {'candidate': [args.candidate.resolve(), 's3']}
    if args.oracle or args.previous:
        commands['upstream'] = [args.oracle.resolve()] if args.oracle else [args.previous.resolve(), 's3']
    hashes = {k: hashlib.sha256(argv[0].read_bytes()).hexdigest() for k, argv in commands.items()}
    data = hashlib.shake_256(b'large').digest(6 << 20)
    run = uuid.uuid4().hex
    report = dict(run=run, clients=args.clients, binaries=hashes, pairs=[], complete=False)
    with tempfile.TemporaryDirectory() as temp, contextlib.ExitStack() as stack:
        root = Path(temp).resolve()
        (root / 'data').write_bytes(data)
        servers = {}
        for k, command in commands.items():
            label = 'rust' if k == 'candidate' else ('go' if args.oracle else 'previous')
            store = f's3://{args.scratch_bucket}/{label}/{run}' if args.scratch_bucket else (root / label).as_uri()
            env = env_for(root)
            call(args.candidate.resolve(), env, root, 'init', store)
            env['PAIL_STORE'] = store
            call(args.candidate.resolve(), env, root, 'put', 'draft', '--file', 'data=data', '-m', 'base')
            servers[k] = stack.enter_context(server(command, env, args.clients))
            window(servers[k], data, -1, args.clients, 2)
        for i in range(args.rounds):
            pair = {}
            for k in list(commands)[::1 if i % 2 else -1]:
                result = window(servers[k], data, i, args.clients, args.count)
                print(i, k, {name: value for name, value in result.items() if name != 'samples'}, flush=True)
                pair[k] = result
            report['pairs'].append(pair)
            args.out.write_text(json.dumps(report) + '\n')
        failures = regressions(report['pairs'], gateway=True) if args.previous else []
        report.update(complete=True, regressions=failures)
        args.out.write_text(json.dumps(report) + '\n')
        require(not failures, 'gateway regression: ' + ', '.join(failures))


if __name__ == '__main__':
    main()
