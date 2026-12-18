#!/usr/bin/env python3
"""Exercise the native S3 command using boto3. Optionally compare with a pail-s3 executable."""
import argparse
import concurrent.futures
import contextlib
import hashlib
import http.client
import json
import os
from pathlib import Path
import secrets
import subprocess
import tempfile
import threading
import time
from urllib.parse import urlsplit

import boto3
from botocore.auth import S3SigV4Auth
from botocore.awsrequest import AWSRequest
from botocore.credentials import Credentials
from botocore.config import Config
from botocore.exceptions import ClientError

parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument('--pail', default='target/debug/pail')
parser.add_argument('--oracle', help='path to the standalone Go command')
args = parser.parse_args()
bucket = 'pail'


def check(root, oracle):
    store = (root / 'repo').as_uri()
    env = dict(os.environ, PAIL_STORE=store, HOME=str(root), PAIL_DATE='1700000000',
               PAIL_AUTHOR='pail-s3 <pail@example.com>', PAIL_S3_SECRET=secrets.token_hex(32))
    results = {}

    def cli(*argv, data=None):
        return subprocess.run([args.pail, *argv], env=env, input=data, stdout=subprocess.PIPE,
                              check=True, timeout=30).stdout

    @contextlib.contextmanager
    def serve(*flags, wrong_secret=False):
        cmd = [args.oracle] if oracle else [args.pail, 's3']
        with subprocess.Popen(cmd + ['--port', '0', *flags], stdout=subprocess.PIPE,
                              env=env, text=True) as proc:
            try:
                endpoint = proc.stdout.readline().strip()
                assert endpoint.startswith('http://127.0.0.1:')
                yield boto3.client('s3', endpoint_url=endpoint, region_name='us-east-1',
                                   aws_access_key_id='pail',
                                   aws_secret_access_key=secrets.token_hex(32) if wrong_secret else env['PAIL_S3_SECRET'],
                                   config=Config(signature_version='s3v4', retries={'max_attempts': 0},
                                                 s3={'addressing_style': 'path'}))
            finally:
                proc.kill()

    def status(label, expected, method, **kwargs):
        try:
            response = method(**kwargs)
        except ClientError as e:
            response = e.response
        code = response['ResponseMetadata']['HTTPStatusCode']
        if label is not None:
            results[label] = code
        assert code == expected, (label, code, response.get('Error', {}).get('Code'))
        return response

    def read(client, name, expected, **kwargs):
        r = client.get_object(Bucket=bucket, Key=name, **kwargs)
        assert r['Body'].read() == expected
        return (r['ResponseMetadata']['HTTPStatusCode'], r['ETag'], r['ContentLength'])

    cli('init', store)
    cli('put', 'main', '--file', 'hello=-', '-m', 'start', data=b'hello')
    cli('branch', 'draft')
    branch = ('--branch', 'draft')
    writable = (*branch, '--write')
    obj = dict(Bucket=bucket, Key='docs/naïve + %.txt')
    with serve(*branch) as c:
        status('bucket', 200, c.head_bucket, Bucket=bucket)
        status('other bucket', 404, c.list_objects_v2, Bucket='other')
        status('read-only', 403, c.put_object, **obj, Body=b'not allowed')
        status('missing', 404, c.get_object, **obj)
        status('version', 501, c.get_object, Bucket=bucket, Key='hello', VersionId='unsupported')
    with serve(*branch, wrong_secret=True) as c:
        status('wrong signature', 403, c.get_object, Bucket=bucket, Key='hello')
    with serve(*writable) as c:
        status('reserved', 400, c.put_object, Bucket=bucket, Key='.git/config', Body=b'x')
        status('multipart', 501, c.create_multipart_upload, **obj)
        status('metadata', 501, c.put_object, **obj, Metadata={'source': 'test'}, Body=b'x')
        response = status('put', 200, c.put_object, **obj, Body=b'first')
        first = response['ETag']
        meta = status('head', 200, c.head_object, **obj)
        pinned = meta['Metadata']['pail-commit']
        assert meta['ETag'] == first and meta['ContentLength'] == 5
        assert cli('cat', pinned + ':' + obj['Key']) == b'first'
        results['read'] = read(c, obj['Key'], b'first')
        status('not modified', 304, c.get_object, **obj, IfNoneMatch=first)
        status('stale read', 412, c.get_object, **obj, IfMatch='"obsolete"')
        data = hashlib.shake_256(b'large').digest(3 << 20)
        status('chunked', 200, c.put_object, Bucket=bucket, Key='docs/file', Body=data)
        results['range'] = read(c, 'docs/file', data[100:200], Range='bytes=100-199')
        results['suffix'] = read(c, 'docs/file', data[-17:], Range='bytes=-17')
        status('invalid range', 416, c.get_object, Bucket=bucket, Key='docs/file', Range='bytes=9999999-')
        assert cli('cat', 'draft:docs/file') == data
        status('zero', 200, c.put_object, Bucket=bucket, Key='empty', Body=b'')
        results['empty'] = read(c, 'empty', b'')
        pages = list(c.get_paginator('list_objects_v2').paginate(Bucket=bucket, Prefix='docs/',
                                                                PaginationConfig={'PageSize': 1}))
        keys = [x['Key'] for page in pages for x in page['Contents']]
        assert keys == ['docs/file', obj['Key']]
        results['pages'] = keys
        dirs = c.list_objects_v2(Bucket=bucket, Delimiter='/')
        results['directories'] = [x['Prefix'] for x in dirs['CommonPrefixes']]
        assert results['directories'] == ['docs/']

        def match(request, **_):
            request.headers['If-Match'] = first
        c.meta.events.register('before-sign.s3.PutObject', match)
        status('update', 200, c.put_object, **obj, Body=b'second')
        status('stale write', 412, c.put_object, **obj, Body=b'wrong')
        status('stale cursor', 400, c.list_objects_v2, Bucket=bucket, Prefix='docs/',
               ContinuationToken=pages[0]['NextContinuationToken'])
    with serve('--commit', pinned) as fixed, serve(*writable) as a, serve(*writable) as b:
        results['pinned'] = read(fixed, obj['Key'], b'first')
        results['restarted'] = read(a, obj['Key'], b'second')
        status('pinned delete', 403, fixed.delete_object, **obj)
        status('delete', 204, a.delete_object, **obj)
        status('peer', 404, b.get_object, **obj)
        status('delete missing', 204, a.delete_object, **obj)
        read(fixed, obj['Key'], b'first')
        # The Go writer leaves the committer empty. Rust uses the configured
        # identity, so compare every revision's tree, not its commit ID.
        log = [json.loads(line) for line in cli('log', '--json', 'draft').splitlines()]
        assert [c['generation'] for c in log] == list(range(6, -1, -1))
        assert all(child['parent'] == parent['id'] for child, parent in zip(log, log[1:]))
        if not oracle:
            assert all(c['committer'] == env['PAIL_AUTHOR'] for c in log)
        results['history'] = [(c['message'], c['files'], c['bytes']) for c in log]
        for c in log:
            results['tree ' + str(c['generation'])] = cli('rev-parse', c['id'] + '^{tree}').decode().strip()
        assert cli('cat', 'main:hello') == b'hello'
        gate = threading.Barrier(2, timeout=8)

        def compete(client):
            def absent(request, **_):
                request.headers['If-None-Match'] = '*'
            client.meta.events.register('before-sign.s3.PutObject', absent)
            gate.wait()
            try:
                client.put_object(Bucket=bucket, Key='claim', Body=b'a' if client is a else b'b')
                return 200
            except ClientError as e:
                return e.response['ResponseMetadata']['HTTPStatusCode']

        with concurrent.futures.ThreadPoolExecutor(2) as pool:
            pair = sorted(pool.map(compete, (a, b)))
        assert pair in ([200, 409], [200, 412]), pair
        assert read(a, 'claim', cli('cat', 'draft:claim')) == read(b, 'claim', cli('cat', 'draft:claim'))
        results['create winners'] = pair.count(200)
    # Intentional difference, not a parity check: Go rejects this single PUT at 8 MiB.
    with serve(*writable) as c:
        big = hashlib.shake_256(b'above-limit').digest(9 << 20)
        try:
            c.put_object(Bucket=bucket, Key='above-limit', Body=big)
        except ClientError as e:
            assert oracle and e.response['ResponseMetadata']['HTTPStatusCode'] == 413
            assert 'above-limit' not in [o['Key'] for o in c.list_objects_v2(Bucket=bucket)['Contents']]
        else:
            assert not oracle
            read(c, 'above-limit', big)
            read(c, 'above-limit', big[500_000:5_800_001], Range='bytes=500000-5800000')
            assert cli('cat', 'draft:above-limit') == big

    with serve(*writable) as client:
        def tamper(request, **_):
            request.body = b'bad'
        client.meta.events.register('before-send.s3.PutObject', tamper)
        status('tampered body', 400, client.put_object, Bucket=bucket, Key='hello', Body=b'new')
        assert cli('cat', 'draft:hello') == b'hello'
    if not oracle:
        # Send more than the old buffer limit without allocating a file-sized body.
        with serve(*writable) as client, tempfile.TemporaryFile() as source:
            block = hashlib.shake_256(b'stream').digest(1 << 20)
            for _ in range(65):
                source.write(block)
            source.seek(0)
            client.put_object(Bucket=bucket, Key='stream', Body=source)
            stream = client.get_object(Bucket=bucket, Key='stream')['Body']
            for _ in range(65):
                assert stream.read(len(block)) == block
            assert stream.read() == b''
        with serve(*writable) as client:
            # Late failure: several chunks have already been processed.
            before = cli('log', '--json', 'draft')
            def corrupt_tail(request, **_):
                request.body = big[:-1] + bytes([big[-1] ^ 1])
            client.meta.events.register('before-send.s3.PutObject', corrupt_tail)
            status(None, 400, client.put_object, Bucket=bucket, Key='hello', Body=big)
            assert cli('log', '--json', 'draft') == before and cli('cat', 'draft:hello') == b'hello'
            print('Native streaming: 65 MiB verified, corrupt tail refused without publication')
    with serve(*writable, '--as', 'sam') as client:
        def policy(readers, writers):
            rules = {'version': 1, 'readers': readers, 'branches': {'draft': {'writers': writers}}}
            cli('put', '_policy', '--file', 'policy.json=-', '-m', 'policy', data=json.dumps(rules).encode())
        if not oracle:
            # Pause a real signed upload after the first chunk reaches storage.
            # A second request must be able to publish while the first uploads.
            endpoint = client.meta.endpoint_url
            signer = S3SigV4Auth(Credentials('pail', env['PAIL_S3_SECRET']), 's3', 'us-east-1')
            policy(['sam'], ['sam'])
            for reason, expected in [('conflict', 409), ('revoked', 403)]:
                payload = hashlib.shake_256(reason.encode()).digest(9 << 20)
                old_chunks = set((root / 'repo' / 'chunks').rglob('*'))
                path = '/pail/pending'
                req = AWSRequest(method='PUT', url=endpoint + path, data=payload,
                                 headers={'Content-Length': str(len(payload))})
                signer.add_auth(req)
                with contextlib.closing(http.client.HTTPConnection(urlsplit(endpoint).netloc, timeout=20)) as conn:
                    conn.putrequest('PUT', path)
                    for key, value in req.headers.items():
                        conn.putheader(key, value)
                    conn.endheaders()
                    conn.send(payload[:7 << 20])
                    deadline = time.monotonic() + 10
                    while not any(x not in old_chunks and x.is_file() for x in (root / 'repo' / 'chunks').rglob('*')):
                        assert time.monotonic() < deadline, 'no chunk received'
                        time.sleep(.02)
                    if reason == 'conflict':
                        client.put_object(Bucket=bucket, Key='pending', Body=b'winner')
                    else:
                        policy(['sam'], [])
                    conn.send(payload[7 << 20:])
                    assert conn.getresponse().status == expected
                assert cli('cat', 'draft:pending') == b'winner'
            print('Native publication: overlapping writer and revoked access rejected')
        policy(['sam'], [])
        status('policy read', 200, client.head_object, Bucket=bucket, Key='hello')
        status('policy write', 403, client.put_object, **obj, Body=b'x')
        policy(['another'], ['sam'])
        status('policy revoked', 403, client.list_objects_v2, Bucket=bucket)
    print('Go' if oracle else 'Rust', len(results), 'checks; conditional create:', pair, flush=True)
    return results


with tempfile.TemporaryDirectory() as work:
    def trial(label):
        root = Path(work) / label
        root.mkdir()
        return check(root, label == 'go')

    if args.oracle:
        reference = trial('go')
    actual = trial('rust')
    if args.oracle:
        delta = {k: (v, actual.get(k)) for k, v in reference.items() if actual.get(k) != v}
        assert reference == actual, delta
        print('All compared outcomes match')
