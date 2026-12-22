#!/usr/bin/env bash
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
python3 - <<'PY'
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile

scanner = ['uvx', '--python', '3.12', '--from', 'detect-secrets==1.5.0', 'detect-secrets', '-c', '1', 'scan', '--no-verify']

def git(*args):
    return subprocess.check_output(['git', *args])

def paths(data):
    return [os.fsdecode(p) for p in data.split(b'\0') if p]

def findings(data):
    return {(path, item['type'], item['hashed_secret'])
            for path, items in data['results'].items() for item in items}

def scan(files, cwd):
    if not files:
        return set()
    result = subprocess.check_output(scanner + files, cwd=cwd)
    return findings(json.loads(result))

workspace = sorted(set(paths(git('ls-files', '-c', '-z')) + paths(git('ls-files', '-o', '--exclude-standard', '-z'))))
workspace = [p for p in workspace if p != '.secrets.baseline' and Path(p).is_file()]
baseline = findings(json.loads(Path('.secrets.baseline').read_text()))
new = scan(workspace, '.') - baseline
staged = paths(git('diff', '--cached', '--name-only', '--diff-filter=ACMRT', '-z'))
if staged:
    staged_baseline = findings(json.loads(git('show', ':.secrets.baseline')))
    with tempfile.TemporaryDirectory() as temp:
        subprocess.check_call(['git', 'checkout-index', '-a', '-f', '--prefix=' + temp + '/'])
        indexed = [p for p in paths(git('ls-files', '-c', '-z'))
                   if p != '.secrets.baseline' and Path(temp, p).is_file()]
        new |= scan(indexed, temp) - staged_baseline
if new:
    for path, kind, _ in sorted(new):
        print(f'Unbaselined secret: {path}: {kind}', file=sys.stderr)
    sys.exit(1)
PY
