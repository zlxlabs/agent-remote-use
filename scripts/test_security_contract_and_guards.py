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


def git(p, *args, check=True, input=None):
    return subprocess.run(['git', *args], cwd=p, input=input, stdout=subprocess.PIPE, stderr=subprocess.PIPE, check=check)


def exemptions(p, *files):
    # The real scanner's baseline for these files, exactly as detect-secrets writes it.
    return subprocess.check_output([*scanner(p), '--', *files], cwd=p)


class SecretScan(unittest.TestCase):
    def repository(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        p = Path(tmp.name)
        git(p, 'init', '-q')
        git(p, 'config', 'user.email', 'test@example.invalid')
        git(p, 'config', 'user.name', 'Test')
        (p / '.secrets.baseline').write_text(json.dumps({'results': {}}))
        (p / '.gitignore').write_text('ignored\n')
        (p / 'tracked').write_text('clean\n')
        git(p, 'add', '.')
        git(p, 'commit', '-qm', 'initial')
        return p

    def scan(self, p, ok, env=None):
        result = subprocess.run(['bash', str(ROOT / 'scripts/secret_scan.sh')], cwd=p, env=env,
                                stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        self.assertEqual(result.returncode == 0, ok, result.stderr.decode())
        return result

    def test_real_repository(self):
        p = self.repository()
        key1 = 'AK' + 'IA' + 'IOSFODNN7EXAMPLE'
        other = 'AK' + 'IA' + 'I44QH8DHBEXAMPLE'
        (p / 'tracked').write_text(key1 + '\n')
        self.scan(p, False)
        (p / 'tracked').write_text('clean\n')
        (p / 'untracked').write_text(key1 + '\n')
        self.scan(p, False)
        (p / 'untracked').unlink()
        (p / 'ignored').write_text(key1 + '\n')
        self.scan(p, True)

        # An exemption is approved by committing the baseline change on its own, before the content it names exists.
        (p / 'tracked').write_text(key1 + '\n')
        baseline = exemptions(p, 'tracked')
        (p / 'tracked').write_text('clean\n')
        (p / '.secrets.baseline').write_bytes(baseline)
        git(p, 'add', '.secrets.baseline')
        git(p, 'commit', '-qm', 'approve exemption')
        (p / 'tracked').write_text(key1 + '\n')
        self.scan(p, True)
        git(p, 'add', 'tracked')
        (p / 'tracked').write_text('clean\n')
        self.scan(p, True)

        # The index is judged by its own baseline: an emptied staged baseline cannot borrow the workspace exemption.
        (p / '.secrets.baseline').write_text(json.dumps({'results': {}}))
        git(p, 'add', '.secrets.baseline')
        (p / '.secrets.baseline').write_bytes(baseline)
        self.assertIn('Unbaselined secret: tracked', self.scan(p, False).stderr.decode())

        # An absent index baseline is an empty baseline, not an error.
        (p / 'tracked').write_text('clean\n')
        git(p, 'add', 'tracked', '.secrets.baseline')
        git(p, 'rm', '--cached', '-q', '.secrets.baseline')
        self.scan(p, True)
        git(p, 'add', '.secrets.baseline')

        (p / 'tracked').write_text(other + '\n')
        second = exemptions(p, 'tracked')
        git(p, 'add', 'tracked')
        (p / 'tracked').write_text('clean\n')
        self.scan(p, False)
        # A baseline staged together with the secret it exempts is not an approval (see test_baseline_update_needs_approval).
        (p / '.secrets.baseline').write_bytes(second)
        git(p, 'add', '.secrets.baseline')
        (p / '.secrets.baseline').write_bytes(baseline)
        self.assertIn('Unapproved baseline exemption (index): tracked', self.scan(p, False).stderr.decode())
        # An exemption for one secret never covers a second one in the same file.
        git(p, 'reset', '-q')
        (p / 'tracked').write_text(key1 + '\n' + other + '\n')
        self.assertIn('Unbaselined secret: tracked', self.scan(p, False).stderr.decode())
        # A nested dist directory is not a root-level exclusion: it is still scanned.
        (p / 'tracked').write_text('clean\n')
        nested = p / 'src' / 'dist'
        nested.mkdir(parents=True)
        (nested / 'file').write_text(key1 + '\n')
        self.scan(p, False)
        git(p, 'add', 'src/dist/file')
        (nested / 'file').write_text('clean\n')
        self.scan(p, False)

    def test_unmerged_index_fails(self):
        # Conflict stages 1/2/3 share one path, so exporting them would silently keep only the last one.
        p = self.repository()
        key1 = 'AK' + 'IA' + 'IOSFODNN7EXAMPLE'
        (p / 'conflict').write_text('base\n')
        git(p, 'add', 'conflict')
        git(p, 'commit', '-qm', 'base')
        git(p, 'checkout', '-q', '-b', 'ours')
        (p / 'conflict').write_text(key1 + '\n')
        git(p, 'add', 'conflict')
        git(p, 'commit', '-qm', 'ours')
        git(p, 'checkout', '-q', '-b', 'theirs', 'ours~1')
        (p / 'conflict').write_text('theirs\n')
        git(p, 'add', 'conflict')
        git(p, 'commit', '-qm', 'theirs')
        git(p, 'checkout', '-q', 'ours')
        git(p, 'merge', 'theirs', check=False)
        entries = [line.split('\t') for line in git(p, 'ls-files', '-s').stdout.decode().splitlines()]
        self.assertEqual(sorted(int(meta.split()[2]) for meta, path in entries if path == 'conflict'), [1, 2, 3])
        # Only the index holds the stages; the workspace copy is clean, so nothing but the index could reveal stage 2.
        (p / 'conflict').write_text('clean\n')
        self.assertIn('unmerged index entry: conflict (stage ', self.scan(p, False).stderr.decode())
        # Resolving the conflict restores a passing scan.
        git(p, 'add', 'conflict')
        self.scan(p, True)

        for stage in (1, 2, 3):
            with self.subTest(stage=stage):
                q = self.repository()
                (q / 'conflict').write_text('clean\n')
                git(q, 'add', 'conflict')
                oid = git(q, 'rev-parse', ':conflict').stdout.decode().strip()
                git(q, 'update-index', '--force-remove', 'conflict')
                git(q, 'update-index', '--index-info', input=f'100644 {oid} {stage}\tconflict\n'.encode())
                self.assertIn(f'unmerged index entry: conflict (stage {stage})', self.scan(q, False).stderr.decode())

    def test_submodule_entry_fails(self):
        # A gitlink names a commit, not a blob: it cannot be exported for scanning and must not be skipped silently.
        p = self.repository()
        head = git(p, 'rev-parse', 'HEAD').stdout.decode().strip()
        git(p, 'update-index', '--add', '--cacheinfo', f'160000,{head},vendor/sub')
        self.assertIn('unsupported index entry: vendor/sub (mode 160000)', self.scan(p, False).stderr.decode())

    def test_baseline_update_needs_approval(self):
        p = self.repository()
        key1 = 'AK' + 'IA' + 'IOSFODNN7EXAMPLE'
        approved = dict(os.environ, ALLOW_BASELINE_UPDATE='1')
        (p / 'tracked').write_text(key1 + '\n')
        exemption = exemptions(p, 'tracked')
        # Staging the baseline together with the secret it exempts is not an approval ...
        git(p, 'add', 'tracked')
        (p / '.secrets.baseline').write_bytes(exemption)
        git(p, 'add', '.secrets.baseline')
        (p / 'tracked').write_text('clean\n')
        message = self.scan(p, False).stderr.decode()
        self.assertIn('Unapproved baseline exemption (index): tracked: AWS Access Key', message)
        self.assertIn('Unapproved baseline exemption (workspace): tracked: AWS Access Key', message)
        self.assertIn('ALLOW_BASELINE_UPDATE=1', message)
        # ... and neither is changing the workspace baseline alone.
        git(p, 'reset', '-q')
        (p / 'tracked').write_text(key1 + '\n')
        self.assertIn('Unapproved baseline exemption (workspace): tracked: AWS Access Key', self.scan(p, False).stderr.decode())
        # An explicitly approved change is scanned with the new exemptions.
        self.scan(p, True, approved)
        # Committing the baseline change on its own is the approved state; an unchanged baseline needs no approval.
        (p / 'tracked').write_text('clean\n')
        git(p, 'add', '.secrets.baseline')
        git(p, 'commit', '-qm', 'approve exemption')
        (p / 'tracked').write_text(key1 + '\n')
        self.scan(p, True)
        # Dropping exemptions only tightens the scan and is never an update.
        (p / '.secrets.baseline').write_text(json.dumps({'results': {}}))
        self.assertIn('Unbaselined secret: tracked', self.scan(p, False).stderr.decode())
        (p / 'tracked').write_text('clean\n')
        self.scan(p, True)
        # A HEAD without a baseline is a first introduction: nothing is approved yet, so nothing is compared.
        git(p, 'rm', '--cached', '-q', '.secrets.baseline')
        git(p, 'commit', '-qm', 'drop baseline')
        (p / '.secrets.baseline').write_bytes(exemption)
        (p / 'tracked').write_text(key1 + '\n')
        self.scan(p, True)
        git(p, 'add', '.secrets.baseline', 'tracked')
        (p / 'tracked').write_text('clean\n')
        self.scan(p, True)
        # Neither is a repository without any commit.
        with tempfile.TemporaryDirectory() as tmp:
            q = Path(tmp)
            git(q, 'init', '-q')
            (q / '.secrets.baseline').write_bytes(exemption)
            (q / 'tracked').write_text(key1 + '\n')
            self.scan(q, True)
            git(q, 'add', '.secrets.baseline', 'tracked')
            self.scan(q, True)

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
