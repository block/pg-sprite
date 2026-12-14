# Terminal demos

The README/docs demo GIFs come from two pipelines: step-bar scenes, which
show a workflow as numbered steps, and the older VHS tapes below.

## Step-bar scenes

Each scene in [`scenes/`](scenes/) names a workflow's steps, with a label,
a caption, and the real command for each. A scene renders in two stages:

1. [`scripts/demos/record.cjs`](../../scripts/demos/record.cjs) runs the
   scene's setup and each step's command against the compose database, and
   writes what each printed to [`recordings/`](recordings/). It fails when
   a command's exit code is not the one the step expects.
2. [`scripts/demos/render.cjs`](../../scripts/demos/render.cjs) plays the
   recording on [`src/scene.html`](src/scene.html) in a headless browser
   and joins the frames into `<scene>.gif` with ImageMagick.

The output shown is what the commands printed. Three things differ from a
shell session: pg-sprite runs with a hidden `--color=always`, `psql` runs
inside the compose container, and the scratch directory shows as `~/app`.

| Scene | Steps |
| --- | --- |
| `safer-constraint` (README hero) | Capabilities → Lint → Plan → Apply → Verify |

Prerequisites: node, ImageMagick (`brew install imagemagick`), and the
[Playwright](https://playwright.dev) package where node finds it, such as
`npm install --prefix /tmp/pw playwright@1.59.1 && npx --prefix /tmp/pw playwright install chromium`
with `NODE_PATH=/tmp/pw/node_modules`. Then:

```sh
make demo-gifs                                        # record and render every scene
node scripts/demos/render.cjs safer-constraint        # re-render one, no database
```

A layout change re-renders from the committed recordings; a CLI output
change records again. The colors come from
[`src/terminal-theme.js`](src/terminal-theme.js), shared with SchemaBot's
CLI GIFs so the two projects' demos look alike.

## VHS tapes

Each tape is deterministic and
rerunnable: hidden setup reseeds the database state it needs, so a re-render
after a CLI output change is just `make demos` (or `vhs <tape>` from this
directory).

### Prerequisites

- [VHS](https://github.com/charmbracelet/vhs) (`brew install vhs`)
- A built binary and, for the database-backed tapes, the compose database
  (`lint.tape` is fully offline): `make demos` builds and starts both; run
  `make build db-up` first when rendering a single tape with `vhs <tape>`

### Tapes

#### `diff-greenfield.tape` — declarative diff, greenfield (needs database)

Declarative diff for a table absent from the live database: the full
desired schema planned as a diagnostic report with the greenfield note.

![pg-sprite diff planning a CREATE TABLE from the full desired schema, with the greenfield note](diff-greenfield.gif)

#### `improve.tape` — the safer online sequence, then the declarative loop (needs database)

Dry-run of a blocking `ADD CONSTRAINT … UNIQUE`, the real run executing
the safer online sequence, `\d users` catalog proof — then the declarative
loop: `diff --desired` plans the remaining change, `migrate` executes it,
`diff` confirms convergence.

![pg-sprite replacing a blocking ADD CONSTRAINT with the safer online sequence, then converging on a desired schema via diff and migrate](improve.gif)

#### `refuse.tape` — refusal and the exit-code contract (needs database)

`error[rewrite-required]` refusal with typed `note`/`help` diagnostics and
doc anchors, then `echo $?` showing the exit-code contract (2).

![pg-sprite refusing a change with no safe path, with typed diagnostics and exit code 2](refuse.gif)

#### `lint.tape` — offline lint (no database)

Offline lint of a two-statement change file — `unset PGSPRITE_URL` on
camera to show no database is needed.

![pg-sprite lint flagging blocking idioms in a DDL file with no database connection](lint.gif)

### Re-rendering

```sh
make demos   # builds the binary and starts the compose database first
```

The GIFs are committed next to the tapes so the README renders without any
build step. Nothing pins them: renderer tests pin
`docs/cli-output-examples.md` and the contract docs, and CI's demo smoke
test asserts on `demo/tour.sh` output, but the README samples and these
GIFs drift silently when CLI output changes — re-rendering is a manual
duty, done in the same change that alters the output. Each re-render
commits whole new binary blobs (no deltas), so re-render only the tapes
whose recorded output actually changed; if the accumulated weight starts
to bite, the GIFs move to release assets.

### Tape-writing notes

- The tape parser has no escapes inside `"..."` — use backtick strings for
  commands containing double quotes; `\n` types literally (use one `echo` per
  line instead of `printf '\n'`; a single `\d` is fine for psql).
- Keep a `Sleep` between the hidden `clear` and `Show`, or capture resumes
  before the screen clears and setup commands leak into the first frames.
- The prompt is set in hidden setup so recorded frames show only the command
  and its output.
- Color needs defending from the rendering machine's environment: every tape
  sets `Set Theme "Dracula"` for consistent frames and runs a hidden
  `unset NO_COLOR && export TERM=xterm-256color`, or a `NO_COLOR` in the
  renderer's dotfiles silently strips the palette from the recording.
- Escape codes in the prompt must be wrapped in `\[…\]` or readline
  miscounts the prompt width, and the hidden
  `trap 'printf "\033[0m"' DEBUG` resets the typed command's input style
  before each command runs, so output renders in the theme's default color
  instead of bleeding the prompt's.
