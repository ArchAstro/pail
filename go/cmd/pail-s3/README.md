# pail s3

Let a local S3 client read or edit files on one branch without a checkout. The bucket
is `pail`, the keys are file paths, and the backing store still contains ordinary pail
objects. No new repository format or database. Use `-commit` to pin a read-only view.

From the `go` directory, with the `pail` CLI and your Go bin directory on `PATH`:

```sh
go install ./cmd/pail-s3
export PAIL_S3_SECRET=$(openssl rand -hex 32)
pail --store file:///path/to/repo s3 -branch main
```

Use an existing repository. `pail` can also resolve `PAIL_STORE` from the working copy.
The gateway uses the Go store's own credentials for `s3://` and `gs://`, not the CLI's
credential extensions. Never reuse the backing store's secret for the gateway.

In a client with the **same** `PAIL_S3_SECRET`, use path-style addressing, region
`us-east-1`, access key `pail` and header-based SigV4. For example, with boto3:

```python
import os
import boto3
from botocore.config import Config

s3 = boto3.client('s3', endpoint_url='http://127.0.0.1:9000', region_name='us-east-1',
                  aws_access_key_id='pail', aws_secret_access_key=os.environ['PAIL_S3_SECRET'],
                  config=Config(signature_version='s3v4', s3={'addressing_style': 'path'}))
for page in s3.get_paginator('list_objects_v2').paginate(Bucket='pail'):
    for item in page.get('Contents', []):
        print(item['Key'])
```

## Selecting a view

- `-branch NAME` follows an existing branch. Each request reads one head. Add `-write`
  to allow PUT and DELETE. The policy branch cannot be served by name.
- `-commit ID` takes a full pail commit ID. The view is read-only even if a branch moves.
  Keep the commit reachable for as long as you need it; serving it does not pin it against GC.
- `-as PRINCIPAL` is required if the repository has a policy. Each request checks read
  permission and, for mutations, permission to write the selected ref. This is one local
  identity, not an identity provider or a replacement for a policy-enforcing proxy.
- `-port PORT` changes the port. `0` picks a free port. The command prints its endpoint.
  It only listens on IPv4 loopback over HTTP. Keep the secret private: anyone holding it
  can access the whole selected view. Do not forward the port.

## Supported subset

- HEAD bucket, ListObjectsV2 (prefix, delimiter, URL encoding, continuation), GET including
  ranges, HEAD object, single PUT and DELETE. Start listing again if the branch changes
  between pages. GET and HEAD return the commit as `x-amz-meta-pail-commit`.
- One file per commit, not a transaction across requests. A PUT preserves the executable
  bit and refuses to replace a symlink. A GET returns the link contents, never its target.
  ETags are content hashes, not MD5. Last-Modified is the snapshot time, not a file mtime.
- For updates send `If-Match` with one ETag; for create-only PUT send `If-None-Match: *`.
  Expect 412 for a failed condition or 409 for a conflicting concurrent publication. Without
  a condition a later request may overwrite a previous edit. Check the current contents after
  a timeout or lost reply before retrying: a commit may already have landed.
- Small files only: 8 MiB limit, including reads. Range reads reconstruct the file and each
  list request loads the snapshot's entries. PUT needs a signed SHA-256 payload. No multipart,
  streaming signatures, presigned requests, remote copy, ACLs or user-defined metadata.

Run `go test ./cmd/pail-s3` from `go` to exercise the gateway with the AWS SDK and an
in-memory pail store. No cloud account is required.
