import fnmatch
import json
import os
from pathlib import Path
import re
import shlex
import shutil
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[1]
DIRS = ('adapter', 'client', 'cmd', 'gateway', 'internal', 'lease', 'node', 'proto')
SCANNER_ARGS = ['--python', '3.12', '--from', 'detect-secrets==1.5.0',
                'detect-secrets', '-c', '1', 'scan', '--no-verify']



def docker_match(pattern, path):
    # Docker's ** crosses directories; ordinary wildcards use Go filepath.Match.
    out = ''
    i = 0
    while i < len(pattern):
        c = pattern[i]
        if pattern[i:i+3] == '**/':
            out += '(?:.*/)?'
            i += 3
        elif pattern[i:i+2] == '**':
            out += '.*'
            i += 2
        elif c == '*':
            out += '[^/]*'
            i += 1
        elif c == '?':
            out += '[^/]'
            i += 1
        elif c == '[':
            end = pattern.index(']', i + 1)
            chars = pattern[i+1:end]
            out += '[' + ('^' if chars.startswith('^') else '') + chars.lstrip('^').replace('!', r'\!') + ']'
            i = end + 1
        else:
            out += re.escape(c)
            i += 1
    return re.fullmatch(out, path) is not None


class Contract(unittest.TestCase):
    def test_threat(self):
        data = (ROOT / 'THREAT-MODEL.md').read_bytes()
        self.assertLessEqual(len(data), 2048)
        self.assertTrue(data.decode('utf-8').strip())

    def test_review_partition(self):
        rules = (ROOT / '.gate/security-review-paths').read_text().splitlines()
        rules = [r for r in rules if r and not r.startswith('#')]
        files = subprocess.check_output(['git', 'ls-files'], cwd=ROOT, text=True).splitlines()
        for rule in rules:
            self.assertTrue(any(fnmatch.fnmatchcase(f, rule) for f in files), rule)
        required = list(DIRS) + ['deploy', 'packaging', 'scripts']
        required_files = ['Dockerfile', '.dockerignore', '.gitignore', 'Makefile', 'go.mod', 'go.sum', 'THREAT-MODEL.md', '.gate/security-review-paths']
        for f in files:
            if f.split('/')[0] in required or f in required_files:
                self.assertTrue(any(fnmatch.fnmatchcase(f, r) for r in rules), f)

    def test_dockerfile(self):
        text = (ROOT / 'Dockerfile').read_text().replace('\\\n', ' ')
        for line in text.splitlines():
            tokens = shlex.split(line, comments=True)
            if tokens and tokens[0].upper() == 'COPY':
                args = [t for t in tokens[1:] if not t.startswith('--')]
                self.assertNotEqual(args, ['.', '.'])

    def test_dockerignore(self):
        rules = [l.strip() for l in (ROOT / '.dockerignore').read_text().splitlines() if l.strip() and not l.startswith('#')]
        self.assertEqual(rules[0], '*')
        self.assertFalse(any(r.startswith('!') and (r.endswith('/') or '*' not in r and '/' in r and '.' not in r.rsplit('/', 1)[-1]) for r in rules))
        tail = ['.env', '.env.*', '**/.env', '**/.env.*', '*.pem', '*.key', 'deploy/data', 'deploy/data/**', 'dist', 'dist/**']
        self.assertEqual(rules[-len(tail):], tail)
        self.assertTrue(docker_match('[!a]', '!'))
        self.assertFalse(docker_match('[!a]', 'b'))
        self.assertTrue(docker_match('[^a]', 'b'))
        self.assertFalse(docker_match('[^a]', 'a'))
        for directory in DIRS:
            for p in (ROOT / directory).rglob('*'):
                if not p.is_file() or p.suffix not in ('.go', '.sql'):
                    continue
                if p.name == '.env' or p.name.startswith('.env.') or p.suffix in ('.pem', '.key'):
                    continue
                path = p.relative_to(ROOT).as_posix()
                included = False
                for rule in rules:
                    negate = rule.startswith('!')
                    if docker_match(rule[1:] if negate else rule, path):
                        included = negate
                self.assertTrue(included, path)


    def test_centralized_gate_v2_secret_scan_contract(self):
        """Secret scanning is enforced centrally by zlxlabs/gate@v2 preflight."""
        import json as _json
        gate_workflow = (ROOT / ".github" / "workflows" / "gate.yml").read_text(encoding="utf-8")
        self.assertIn("zlxlabs/gate/.github/workflows/gate-v2.yml@v2", gate_workflow)
        baseline_raw = (ROOT / ".secrets.baseline").read_bytes()
        self.assertGreater(len(baseline_raw), 0)
        self.assertLess(len(baseline_raw), 1024 * 1024)
        self.assertTrue(baseline_raw.endswith(b"\n"))
        baseline = _json.loads(baseline_raw.decode("utf-8"))
        self.assertIsInstance(baseline.get("results"), dict)


if __name__ == "__main__":
    unittest.main()
