#!/usr/bin/env node
// Render a recorded demo scene to docs/demos/<scene>.gif: play
// docs/demos/recordings/<scene>.json on docs/demos/src/scene.html in a
// headless browser at 10 frames a second, then join the frames with
// ImageMagick. Rendering needs no database, so a layout change re-renders
// from the committed recording. It writes the recording's SHA-256 to
// docs/demos/recordings/<scene>.rendered, which record.cjs --check compares
// with the committed recording.
//
// Usage: node scripts/demos/render.cjs <scene>   (make demos runs it)
//
// Needs the playwright package (NODE_PATH may point at a scratch install)
// and ImageMagick's magick on PATH.
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { spawnSync } = require('node:child_process');
const { chromium } = require('playwright');
const { recordingPath, renderedPath, recordingDigest } = require('./rendered.cjs');

const FPS = 10;
const root = path.resolve(__dirname, '../..');
const name = process.argv[2];
if (!name) throw new Error('usage: render.cjs <scene>');
const recording = JSON.parse(fs.readFileSync(recordingPath(root, name), 'utf8'));
const digest = recordingDigest(root, name);

function magick(args) {
  const result = spawnSync('magick', args, { stdio: 'inherit' });
  if (result.error) throw result.error;
  if (result.status !== 0) throw new Error('magick exited ' + result.status);
}

async function main() {
  const frames = fs.mkdtempSync(path.join(os.tmpdir(), 'pg-sprite-frames-'));
  const browser = await chromium.launch();
  try {
    const page = await browser.newPage({ viewport: { width: 1200, height: 880 } });
    await page.goto('file://' + path.join(root, 'docs/demos/src/scene.html'));
    const duration = await page.evaluate((rec) => window.setRecording(rec), recording);

    // A frame that shows what the one before it showed is merged into it
    // with a longer delay. The page's key decides, not the pixels: two
    // screenshots of the same page can differ in a pixel of antialiasing.
    const kept = [];
    let previous = null;
    for (let i = 0; i * (1 / FPS) <= duration; i++) {
      const key = await page.evaluate((t) => window.renderFrame(t), i / FPS);
      if (key === previous) {
        kept[kept.length - 1].ticks++;
        continue;
      }
      const file = path.join(frames, String(kept.length).padStart(5, '0') + '.png');
      fs.writeFileSync(file, await page.screenshot());
      kept.push({ file, ticks: 1 });
      previous = key;
    }

    // One 256-color palette for every frame, taken from eight evenly spaced
    // frames, so colors do not shift between frames and ImageMagick quantizes
    // once. Eight frames stay under the image height limit that Debian's and
    // Ubuntu's ImageMagick policy sets.
    const palette = path.join(frames, 'palette.png');
    const count = Math.min(8, kept.length);
    const step = count > 1 ? (kept.length - 1) / (count - 1) : 0;
    const sample = [];
    for (let i = 0; i < count; i++) sample.push(kept[Math.round(i * step)].file);
    magick([...sample, '-append', '-colors', '256', '-unique-colors', palette]);
    const args = ['-loop', '0'];
    for (const frame of kept) args.push('-delay', String(frame.ticks * (100 / FPS)), frame.file);
    const out = path.join(root, 'docs/demos', name + '.gif');
    args.push('+dither', '-remap', palette, '-layers', 'OptimizePlus', out);
    magick(args);
    fs.writeFileSync(renderedPath(root, name), digest + '\n');
    console.log('rendered', path.relative(root, out), kept.length, 'frames,', duration.toFixed(1) + 's');
  } finally {
    await browser.close();
    fs.rmSync(frames, { recursive: true, force: true });
  }
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
