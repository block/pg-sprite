// The terminal every step-bar GIF draws, in the Electron Highlighter colors,
// so every scene looks like the same dark terminal. Copied from SchemaBot's
// assets/src/terminal-theme.js so the two projects' demos match. scene.html
// loads this file before its own styles. Change the look here, then render
// every scene again.
window.terminalTheme = {
  // The page around the terminal window.
  page: '#15161f',
  panel: '#1a1d2b',
  border: '#33395a',
  text: '#c3cee2',
  muted: '#778faf',
  accent: '#77abff',
  ok: '#00ffc3',
  danger: '#ff6c8d',
  // Tints for the active step, and for added and removed lines.
  selection: '#25345a',
  addBackground: '#0f3b33',
  removeBackground: '#3d1f2a',
  // The terminal itself.
  background: '#23283d',
  foreground: '#a5b6d4',
  // The sixteen ANSI colors, keyed by their SGR foreground codes.
  ansi: {
    30: '#15161f', 31: '#ff6c8d', 32: '#00ffc3', 33: '#ffd7a9',
    34: '#77abff', 35: '#daa4f4', 36: '#00fdff', 37: '#778faf',
    90: '#4a6789', 91: '#ff6c8d', 92: '#00ffc3', 93: '#ffd7a9',
    94: '#77abff', 95: '#daa4f4', 96: '#00fdff', 97: '#c3cee2',
  },
};

// The pages style themselves with the named colors as CSS variables, such
// as var(--background).
for (const [name, value] of Object.entries(window.terminalTheme)) {
  if (typeof value === 'string') {
    document.documentElement.style.setProperty('--' + name, value);
  }
}
