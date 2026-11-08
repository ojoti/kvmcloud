// install.sh Bash syntax check. This invokes Bash's parser only; the installer is not executed.
const fs = require('fs');
const path = require('path');
const { execFileSync, spawnSync } = require('child_process');

const repoRoot = path.resolve(__dirname, path.join('..'));
const target = path.join(repoRoot, 'install.sh');
if (!fs.existsSync(target) || !fs.statSync(target).isFile()) {
  console.error('install.sh not found in repo root:', target);
  process.exit(2);
}
const src = fs.readFileSync(target, 'utf8');
if (!src.startsWith('#!')) {
  console.error('install.sh must start with a shebang');
  process.exit(1);
}

const candidates = [];
if (process.env.GIT_BASH) candidates.push(process.env.GIT_BASH);
if (process.platform === 'win32') {
  try {
    const git = execFileSync('where.exe', ['git'], { encoding: 'utf8' })
      .split(/\r?\n/).map(value => value.trim()).find(Boolean);
    if (git) candidates.push(path.resolve(path.dirname(git), '..', 'bin', 'bash.exe'));
  } catch (_) {}
  candidates.push(
    path.join(process.env.ProgramFiles || 'C:\\Program Files', 'Git', 'bin', 'bash.exe'),
    path.join(process.env['ProgramFiles(x86)'] || 'C:\\Program Files (x86)', 'Git', 'bin', 'bash.exe')
  );
}
candidates.push('bash');

let lastError = '';
for (const bash of [...new Set(candidates)]) {
  const result = spawnSync(bash, ['-n', target], { encoding: 'utf8' });
  if (result.error && result.error.code === 'ENOENT') continue;
  if (result.status === 0) {
    console.log('SHELL_SYNTAX_OK');
    process.exit(0);
  }
  lastError = result.stderr || result.error?.message || `bash exited with ${result.status}`;
}

console.error(lastError || 'bash not found; install Bash or set GIT_BASH to its executable');
process.exit(1);
