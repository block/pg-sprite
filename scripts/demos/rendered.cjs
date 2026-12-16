// A scene's GIF is rendered from its recording. render.cjs writes the
// recording's SHA-256 to docs/demos/recordings/<scene>.rendered next to it,
// and record.cjs --check fails when that file does not name the committed
// recording, so a recording updated without its GIF does not pass.
const crypto = require('node:crypto');
const fs = require('node:fs');
const path = require('node:path');

function recordingPath(root, name) {
  return path.join(root, 'docs/demos/recordings', name + '.json');
}

function renderedPath(root, name) {
  return path.join(root, 'docs/demos/recordings', name + '.rendered');
}

// recordingDigest is the SHA-256 of the recording file's bytes.
function recordingDigest(root, name) {
  return crypto.createHash('sha256').update(fs.readFileSync(recordingPath(root, name))).digest('hex');
}

module.exports = { recordingPath, renderedPath, recordingDigest };
