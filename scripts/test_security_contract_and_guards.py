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


def scanner(cwd):
    if shutil.which('uvx'):
        return ['uvx', *SCANNER_ARGS]
    if shutil.which('uv'):
        return ['uv', 'tool', 'run', *SCANNER_ARGS]
    if shutil.which('docker'):
        return ['docker', 'run', '--rm', '-v', f'{Path(cwd).resolve()}:/work', '-w', '/work',
                'ghcr.io/astral-sh/uv:python3.12-bookworm-slim', 'uvx', *SCANNER_ARGS]
    raise RuntimeError('test requires uvx, uv, or docker')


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


class SecretScan(unittest.TestCase):
    def test_real_repository(self):
        with tempfile.TemporaryDirectory() as tmp:
            p = Path(tmp)
            def run(*args, check=True):
                return subprocess.run(args, cwd=p, stdout=subprocess.PIPE, stderr=subprocess.PIPE, check=check)
            def git(*args):
                return run('git', *args)
            def scan(ok):
                result = run('bash', str(ROOT / 'scripts/secret_scan.sh'), check=False)
                self.assertEqual(result.returncode == 0, ok, result.stderr.decode())
            git('init', '-q')
            git('config', 'user.email', 'test@example.invalid')
            git('config', 'user.name', 'Test')
            (p / '.secrets.baseline').write_text(json.dumps({'results': {}}))
            (p / '.gitignore').write_text('ignored\n')
            (p / 'tracked').write_text('clean\n')
            git('add', '.')
            git('commit', '-qm', 'initial')
            key1 = 'AK' + 'IA' + 'IOSFODNN7EXAMPLE'
            other = 'AK' + 'IA' + 'I44QH8DHBEXAMPLE'
            (p / 'tracked').write_text(key1 + '\n')
            scan(False)
            (p / 'tracked').write_text('clean\n')
            (p / 'untracked').write_text(key1 + '\n')
            scan(False)
            (p / 'untracked').unlink()
            (p / 'ignored').write_text(key1 + '\n')
            scan(True)

            # A workspace-only baseline must not suppress a secret in a clean index.
            (p / 'tracked').write_text(key1 + '\n')
            git('add', 'tracked')
            git('commit', '-qm', 'committed secret')
            baseline = run(*scanner(p), '--', 'tracked').stdout
            (p / '.secrets.baseline').write_bytes(baseline)
            scan(False)
            (p / '.secrets.baseline').write_text(json.dumps({'results': {}}))
            (p / 'tracked').write_text('clean\n')
            git('add', 'tracked', '.secrets.baseline')
            git('commit', '-qm', 'reset clean index')

            # An absent index baseline is an empty baseline, not an error.
            git('rm', '--cached', '-q', '.secrets.baseline')
            scan(True)
            git('add', '.secrets.baseline')

            (p / 'tracked').write_text(key1 + '\n')
            git('add', 'tracked')
            (p / 'tracked').write_text('clean\n')
            scan(False)
            # Stage a baseline generated from the actual index content.
            (p / 'tracked').write_text(key1 + '\n')
            baseline = run(*scanner(p), '--', 'tracked').stdout
            (p / '.secrets.baseline').write_bytes(baseline)
            git('add', '.secrets.baseline')
            (p / '.secrets.baseline').write_text(json.dumps({'results': {}}))
            (p / 'tracked').write_text('clean\n')
            scan(True)
            (p / 'tracked').write_text(key1 + '\n' + other + '\n')
            scan(False)
            (p / 'tracked').write_text('clean\n')
            nested = p / 'src' / 'dist'
            nested.mkdir(parents=True)
            (nested / 'file').write_text(key1 + '\n')
            scan(False)
            git('add', 'src/dist/file')
            (nested / 'file').write_text('clean\n')
            scan(False)

    def test_scanner_fallbacks(self):
        with tempfile.TemporaryDirectory() as tmp:
            p = Path(tmp)
            repo = p / 'repo'
            bin_dir = p / 'bin'
            repo.mkdir()
            bin_dir.mkdir()
            for name in ('bash', 'git', 'python3'):
                (bin_dir / name).symlink_to(shutil.which(name))
            subprocess.run(['git', 'init', '-q'], cwd=repo, check=True)
            (repo / '.secrets.baseline').write_text(json.dumps({'results': {}}))
            (repo / 'tracked').write_text('clean\n')
            subprocess.run(['git', 'add', '.'], cwd=repo, check=True)

            log = p / 'calls'
            provider = p / 'provider'
            provider.write_text('''#!/usr/bin/env python3
import json
import os
from pathlib import Path
import sys
with open(os.environ['CALL_LOG'], 'a') as stream:
    stream.write(Path(sys.argv[0]).name + ' ' + ' '.join(sys.argv[1:]) + '\\n')
print(json.dumps({'results': {}}))
''')
            provider.chmod(0o755)
            env = dict(os.environ, PATH=str(bin_dir), CALL_LOG=str(log))
            bash = shutil.which('bash')

            def invoke():
                return subprocess.run([bash, str(ROOT / 'scripts/secret_scan.sh')], cwd=repo, env=env,
                                      stdout=subprocess.PIPE, stderr=subprocess.PIPE)

            def provide(name):
                log.write_text('')
                (bin_dir / name).symlink_to(provider)

            expected = '--python 3.12 --from detect-secrets==1.5.0 detect-secrets -c 1 scan --no-verify -- tracked'
            provide('uvx')
            result = invoke()
            self.assertEqual(result.returncode, 0, result.stderr.decode())
            self.assertEqual(log.read_text().splitlines(), [f'uvx {expected}'] * 2)

            (bin_dir / 'uvx').unlink()
            provide('uv')
            result = invoke()
            self.assertEqual(result.returncode, 0, result.stderr.decode())
            self.assertEqual(log.read_text().splitlines(), [f'uv tool run {expected}'] * 2)

            (bin_dir / 'uv').unlink()
            provide('docker')
            result = invoke()
            self.assertEqual(result.returncode, 0, result.stderr.decode())
            calls = log.read_text().splitlines()
            self.assertEqual(len(calls), 2)
            self.assertEqual(calls[0], f'docker run --rm -v {repo}:/work -w /work ghcr.io/astral-sh/uv:python3.12-bookworm-slim uvx {expected}')
            self.assertTrue(calls[1].endswith(f'ghcr.io/astral-sh/uv:python3.12-bookworm-slim uvx {expected}'))

            (bin_dir / 'docker').unlink()
            result = invoke()
            self.assertNotEqual(result.returncode, 0)
            self.assertIn('secret scanner unavailable: install uvx, uv, or docker', result.stderr.decode())


if __name__ == '__main__':
    unittest.main()
