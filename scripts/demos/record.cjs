#!/usr/bin/env node
// Record a demo scene: run its setup, then each step's command, for real,
// against the compose database, and write what each command printed to
// docs/demos/recordings/<scene>.json for render.cjs to play.
//
// Usage: node scripts/demos/record.cjs <scene> [--check]   (make demos runs it)
//
// With --check it writes nothing: it compares the new recording with the
// committed one and exits 1 when they differ (make check-demo-recordings,
// which CI runs). Values that change from run to run, such as timestamps,
// the server's minor version, and how much WAL a slot holds, are masked
// before the comparison (mask.cjs). It also fails when the scene has no
// recording, and when the scene's GIF was rendered from another recording
// (rendered.cjs).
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
const { mask } = require('./mask.cjs');
const { recordingPath, renderedPath, recordingDigest } = require('./rendered.cjs');

const root = path.resolve(__dirname, '../..');
const name = process.argv[2];
if (!name) throw new Error('usage: record.cjs <scene> [--check]');
const check = process.argv.includes('--check');
const scene = JSON.parse(fs.readFileSync(path.join(root, 'docs/demos/scenes', name + '.json'), 'utf8'));
const out = recordingPath(root, name);
const fix = 'make demos DEMO_SCENES=' + name;
if (check && !fs.existsSync(out)) {
  console.error('scene ' + name + ' has no recording in ' + path.relative(root, out) + ': record it with ' + fix);
  process.exit(1);
}
for (const key of ['PGS', 'PG_DSN', 'PSQL']) {
  if (!process.env[key]) throw new Error(key + ' is required');
}

// A scene with "database" runs in that database on the same server, so its
// output does not list what other scenes and tests left in the default one.
// psql takes its last -d, so the appended one wins.
const env = { ...process.env, NO_COLOR: '', TERM: 'xterm-256color', COLUMNS: '100' };
if (scene.database) {
  const url = new URL(env.PG_DSN);
  url.pathname = '/' + scene.database;
  env.PG_DSN = url.toString();
  env.PSQL += ' -d ' + scene.database;
}

const workdir = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'pg-sprite-demo-')));

// pg-sprite is a script on PATH that execs the binary, adding --color=always
// to the commands that take it. It is a script, not a shell function, so a
// step that starts it with & and kills $! kills pg-sprite itself rather
// than a subshell that would leave pg-sprite running.
const bindir = fs.mkdtempSync(path.join(os.tmpdir(), 'pg-sprite-demo-bin-'));
fs.writeFileSync(path.join(bindir, 'pg-sprite'), [
  '#!/bin/sh',
  'case "$1" in',
  '  migrate|diff|lint|suggest|capabilities) exec "$PGS" "$@" --color=always ;;',
  '  *) exec "$PGS" "$@" ;;',
  'esac',
  '',
].join('\n'), { mode: 0o755 });
env.PATH = bindir + path.delimiter + env.PATH;

// pipefail makes a pipeline's exit code its first failing command's, so a
// step such as `capabilities | grep` fails when capabilities does. PSQL is
// a shell command line, so paths in it may be quoted.
const prelude = [
  'set -o pipefail',
  'psql() { eval "$PSQL" \'"$@"\'; }',
  scene.offline ? 'unset PGSPRITE_URL' : 'export PGSPRITE_URL="$PG_DSN"',
].join('\n');

// compare returns what differs between the committed recording and a new
// one, step by step, with a line diff of each output that changed.
function compare(committed, recorded) {
  const problems = [];
  const { steps: oldSteps, ...oldScene } = committed;
  const { steps: newSteps, ...newScene } = recorded;
  if (JSON.stringify(oldScene) !== JSON.stringify(newScene)) {
    problems.push('the scene fields (title, captions, ...) differ from the scene file');
  }
  if (oldSteps.length !== newSteps.length) {
    problems.push('the recording has ' + oldSteps.length + ' steps; the scene has ' + newSteps.length);
    return problems;
  }
  newSteps.forEach((step, i) => {
    const { output: oldOutput, ...oldRest } = oldSteps[i];
    const { output: newOutput, ...newRest } = step;
    if (JSON.stringify(oldRest) !== JSON.stringify(newRest)) {
      problems.push(step.label + ': the step (command, caption, or exit code) differs from the scene file');
    }
    if (mask(oldOutput) !== mask(newOutput)) {
      problems.push(step.label + ': the output changed\n' + lineDiff(mask(oldOutput), mask(newOutput)));
    }
  });
  return problems;
}

// renderedProblem says why the committed GIF was not rendered from the
// committed recording, or returns nothing when it was.
function renderedProblem() {
  const stamp = renderedPath(root, name);
  if (!fs.existsSync(stamp)) {
    return path.relative(root, stamp) + ' is missing, so nothing shows which recording the GIF was rendered from';
  }
  if (fs.readFileSync(stamp, 'utf8').trim() !== recordingDigest(root, name)) {
    return 'docs/demos/' + name + '.gif was rendered from another recording than the committed one';
  }
  return '';
}

// lineDiff shows two outputs with diff -u, colors removed. When only the
// colors differ, it says so.
function lineDiff(before, after) {
  const plain = (s) => s.replace(/\x1b\[[0-9;]*m/g, '') + '\n';
  if (plain(before) === plain(after)) return '  (only the colors differ)';
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'pg-sprite-demo-diff-'));
  try {
    fs.writeFileSync(path.join(dir, 'a'), plain(before));
    fs.writeFileSync(path.join(dir, 'b'), plain(after));
    const result = spawnSync('diff', ['-u', '--label', 'committed', '--label', 'recorded now', 'a', 'b'], {
      cwd: dir,
      encoding: 'utf8',
    });
    if (result.error) throw result.error;
    return result.stdout.replace(/\n$/, '');
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
}

function run(command) {
  // The braces send every command's stderr to the recording, not only the
  // last one in a pipeline.
  const result = spawnSync('bash', ['-c', prelude + '\n{ ' + command + '\n} 2>&1'], {
    cwd: workdir,
    env,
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
    // "expect" names text the step's output must show, for a step whose
    // exit code alone does not prove it did what its caption says.
    if (step.expect && !output.replace(/\x1b\[[0-9;]*m/g, '').includes(step.expect)) {
      throw new Error(step.label + ': output does not contain "' + step.expect + '"\n' + output);
    }
    return { ...step, output: output.replace(/\n+$/, ''), exitCode };
  });
  const recording = JSON.stringify({ ...scene, setup: undefined, steps }, null, 2) + '\n';
  if (check) {
    const problems = compare(JSON.parse(fs.readFileSync(out, 'utf8')), JSON.parse(recording));
    const rendered = renderedProblem();
    if (rendered) problems.push(rendered);
    if (problems.length) {
      console.error('scene ' + name + ' is out of date:\n\n' + problems.join('\n\n'));
      console.error('\nRecord and render the scene again and commit both: ' + fix);
      process.exitCode = 1;
    } else {
      console.log('up to date', path.relative(root, out));
    }
  } else {
    fs.mkdirSync(path.dirname(out), { recursive: true });
    fs.writeFileSync(out, recording);
    console.log('recorded', path.relative(root, out));
  }
} finally {
  fs.rmSync(workdir, { recursive: true, force: true });
  fs.rmSync(bindir, { recursive: true, force: true });
}
