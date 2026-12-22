#!/usr/bin/env bash
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
python3 - <<'PY'
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile

scanner_args = ['--python', '3.12', '--from', 'detect-secrets==1.5.0', 'detect-secrets', '-c', '1', 'scan', '--no-verify']


def scanner(cwd):
    if shutil.which('uvx'):
        return ['uvx', *scanner_args]
    if shutil.which('uv'):
        return ['uv', 'tool', 'run', *scanner_args]
    if shutil.which('docker'):
        return ['docker', 'run', '--rm', '-v', f'{Path(cwd).resolve()}:/work', '-w', '/work',
                'ghcr.io/astral-sh/uv:python3.12-bookworm-slim', 'uvx', *scanner_args]
    raise SystemExit('secret scanner unavailable: install uvx, uv, or docker')

def git(*args):
    return subprocess.check_output(['git', *args])

def paths(data):
    return [os.fsdecode(p) for p in data.split(b'\0') if p]

def findings(data):
    return {(path, item['type'], item['hashed_secret'])
            for path, items in data['results'].items() for item in items}

def scan(files, cwd):
    command = scanner(cwd)
    if not files:
        return set()
    result = subprocess.check_output([*command, '--', *files], cwd=cwd)
    return findings(json.loads(result))

def committed_baseline():
    # None when HEAD carries no baseline (no commit yet, or first introduction): nothing is approved to compare against.
    probe = subprocess.run(['git', 'rev-parse', '--verify', '--quiet', 'HEAD:.secrets.baseline'], stdout=subprocess.PIPE)
    if probe.returncode == 1:
        return None
    if probe.returncode:
        raise SystemExit(f'cannot read HEAD:.secrets.baseline (git exit {probe.returncode})')
    return findings(json.loads(git('cat-file', 'blob', probe.stdout.decode('ascii').strip())))

entries = []
for record in git('ls-files', '-s', '-z').split(b'\0'):
    if not record:
        continue
    metadata, raw_path = record.split(b'\t', 1)
    mode, oid, stage = metadata.split()
    path = os.fsdecode(raw_path)
    # Conflict stages 1/2/3 share one path; exporting them would silently keep only the last one.
    if stage != b'0':
        raise SystemExit(f'unmerged index entry: {path} (stage {stage.decode()}); resolve the conflict before scanning')
    # A gitlink (160000) has no blob to scan.
    if mode not in (b'100644', b'100755', b'120000'):
        raise SystemExit(f'unsupported index entry: {path} (mode {mode.decode()}); submodules are not scanned')
    entries.append((path, oid.decode('ascii')))

baseline = findings(json.loads(Path('.secrets.baseline').read_text()))
baseline_oid = next((oid for path, oid in entries if path == '.secrets.baseline'), None)
staged_baseline = findings(json.loads(git('cat-file', 'blob', baseline_oid))) if baseline_oid else set()

# Only exemptions already committed to HEAD are approved; a changed baseline must not hide new secrets.
if os.environ.get('ALLOW_BASELINE_UPDATE') != '1':
    approved = committed_baseline()
    if approved is not None:
        added = sorted((side, path, kind)
                       for side, current in (('workspace', baseline), ('index', staged_baseline))
                       for path, kind, _ in current - approved)
        if added:
            for side, path, kind in added:
                print(f'Unapproved baseline exemption ({side}): {path}: {kind}', file=sys.stderr)
            print('New baseline exemptions need review: set ALLOW_BASELINE_UPDATE=1 to scan with this baseline change.', file=sys.stderr)
            sys.exit(1)

workspace = sorted(set(paths(git('ls-files', '-c', '-z')) + paths(git('ls-files', '-o', '--exclude-standard', '-z'))))
workspace = [p for p in workspace if p != '.secrets.baseline' and Path(p).is_file()]
new = scan(workspace, '.') - baseline
with tempfile.TemporaryDirectory() as temp:
    indexed = []
    for path, oid in entries:
        if path == '.secrets.baseline':
            continue
        destination = Path(temp, path)
        destination.parent.mkdir(parents=True, exist_ok=True)
        destination.write_bytes(git('cat-file', 'blob', oid))
        indexed.append(path)
    new |= scan(indexed, temp) - staged_baseline
if new:
    for path, kind, _ in sorted(new):
        print(f'Unbaselined secret: {path}: {kind}', file=sys.stderr)
    sys.exit(1)
PY
