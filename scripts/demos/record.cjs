#!/usr/bin/env node
// Record a demo scene: run its setup, then each step's command, for real,
// against the compose database, and write what each command printed to
// docs/demos/recordings/<scene>.json for render.cjs to play.
//
// Usage: node scripts/demos/record.cjs <scene>   (make demo-gifs runs it)
//
// Needs PGS (the pg-sprite binary), PG_DSN (the demo database URL), and PSQL
// (a psql command line for that database; the Makefile runs psql inside the
// compose container, so no local client is needed).
//
// Commands run in a scratch directory with bash. pg-sprite commands that
// color their output are called with --color=always, because the output
// goes to a pipe here rather than a terminal, and psql is the PSQL command
// line. A scene with "offline": true runs without PGSPRITE_URL, as a user
// with no database would. The scratch directory's path
// is shown as ~/app, so the recording does not depend on where it ran.
// Nothing else in the output is changed.
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { spawnSync } = require('node:child_process');

const root = path.resolve(__dirname, '../..');
const name = process.argv[2];
if (!name) throw new Error('usage: record.cjs <scene>');
const scene = JSON.parse(fs.readFileSync(path.join(root, 'docs/demos/scenes', name + '.json'), 'utf8'));
for (const key of ['PGS', 'PG_DSN', 'PSQL']) {
  if (!process.env[key]) throw new Error(key + ' is required');
}

const workdir = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'pg-sprite-demo-')));
// pipefail makes a pipeline's exit code its first failing command's, so a
// step such as `capabilities | grep` fails when capabilities does. Only the
// pg-sprite commands that take --color get it. PSQL is a shell command
// line, so paths in it may be quoted.
const prelude = [
  'set -o pipefail',
  'pg-sprite() { case "$1" in',
  '  migrate|diff|lint|suggest|capabilities) "$PGS" "$@" --color=always ;;',
  '  *) "$PGS" "$@" ;;',
  'esac; }',
  'psql() { eval "$PSQL" \'"$@"\'; }',
  scene.offline ? 'unset PGSPRITE_URL' : 'export PGSPRITE_URL="$PG_DSN"',
].join('\n');

function run(command) {
  // The braces send every command's stderr to the recording, not only the
  // last one in a pipeline.
  const result = spawnSync('bash', ['-c', prelude + '\n{ ' + command + '\n} 2>&1'], {
    cwd: workdir,
    env: { ...process.env, NO_COLOR: '', TERM: 'xterm-256color', COLUMNS: '100' },
    encoding: 'utf8',
  });
  if (result.error) throw result.error;
  return { output: result.stdout.replaceAll(workdir, '~/app'), exitCode: result.status };
}

try {
  for (const command of scene.setup || []) {
    const { output, exitCode } = run(command);
    if (exitCode !== 0) throw new Error('setup failed (exit ' + exitCode + '): ' + command + '\n' + output);
  }
  const steps = scene.steps.map((step) => {
    const { output, exitCode } = run(step.command);
    const expected = step.exitCode ?? 0;
    if (exitCode !== expected) {
      throw new Error(step.label + ': expected exit ' + expected + ', got ' + exitCode + '\n' + output);
    }
    return { ...step, output: output.replace(/\n+$/, ''), exitCode };
  });
  const out = path.join(root, 'docs/demos/recordings', name + '.json');
  fs.mkdirSync(path.dirname(out), { recursive: true });
  fs.writeFileSync(out, JSON.stringify({ ...scene, setup: undefined, steps }, null, 2) + '\n');
  console.log('recorded', path.relative(root, out));
} finally {
  fs.rmSync(workdir, { recursive: true, force: true });
}
