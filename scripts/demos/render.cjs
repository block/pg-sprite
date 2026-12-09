#!/usr/bin/env node
// Render a recorded demo scene to docs/demos/<scene>.gif: play
// docs/demos/recordings/<scene>.json on docs/demos/src/scene.html in a
// headless browser at 10 frames a second, then join the frames with
// ImageMagick. Rendering needs no database, so a layout change re-renders
// from the committed recording.
//
// Usage: node scripts/demos/render.cjs <scene>   (make demo-gifs runs it)
//
// Needs the playwright package (NODE_PATH may point at a scratch install)
// and ImageMagick's magick on PATH.
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { spawnSync } = require('node:child_process');
const { chromium } = require('playwright');

const FPS = 10;
const root = path.resolve(__dirname, '../..');
const name = process.argv[2];
if (!name) throw new Error('usage: render.cjs <scene>');
const recording = JSON.parse(fs.readFileSync(path.join(root, 'docs/demos/recordings', name + '.json'), 'utf8'));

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

    // Identical frames are merged into one with a longer delay.
    const kept = [];
    let previous = null;
    for (let i = 0; i * (1 / FPS) <= duration; i++) {
      await page.evaluate((t) => window.renderFrame(t), i / FPS);
      const png = await page.screenshot();
      if (previous && png.equals(previous)) {
        kept[kept.length - 1].ticks++;
        continue;
      }
      const file = path.join(frames, String(kept.length).padStart(5, '0') + '.png');
      fs.writeFileSync(file, png);
      kept.push({ file, ticks: 1 });
      previous = png;
    }

    // One 256-color palette for every frame, taken from a sample of them, so
    // colors do not shift between frames and ImageMagick quantizes once.
    const palette = path.join(frames, 'palette.png');
    magick([...kept.filter((_, i) => i % 5 === 0).map((f) => f.file), '-append', '-colors', '256', '-unique-colors', palette]);
    const args = ['-loop', '0'];
    for (const frame of kept) args.push('-delay', String(frame.ticks * (100 / FPS)), frame.file);
    const out = path.join(root, 'docs/demos', name + '.gif');
    args.push('+dither', '-remap', palette, '-layers', 'OptimizePlus', out);
    magick(args);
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
