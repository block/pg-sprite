# Terminal demos

The README/docs demo GIFs show a workflow as numbered steps: a step bar
above a terminal, with a caption for each step. Each scene in
[`scenes/`](scenes/) names its steps, with a label, a caption, and the real
command for each. A scene renders in two stages:

1. [`scripts/demos/record.cjs`](../../scripts/demos/record.cjs) runs the
   scene's setup and each step's command against the compose database, and
   writes what each printed to [`recordings/`](recordings/). It fails when
   a command's exit code is not the one the step expects.
2. [`scripts/demos/render.cjs`](../../scripts/demos/render.cjs) plays the
   recording on [`src/scene.html`](src/scene.html) in a headless browser
   and joins the frames into `<scene>.gif` with ImageMagick.

The output shown is what the commands printed. Three things differ from a
shell session: pg-sprite runs with a hidden `--color=always` where the
command takes it, `psql` runs inside the compose container, and the scratch
directory shows as `~/app`. A scene marked `"offline": true` runs with
`PGSPRITE_URL` unset, and one with `"database"` runs in that database on
the compose server, so its `status` lists only its own runs. A step's
`"expect"` names text its output must contain, for a step whose exit code
does not prove it did what its caption says. A line wider than the terminal wraps onto the next line, and
output taller than the window shows its top first, then scrolls to its end.

## Scenes

| Scene | Steps | Shows |
| --- | --- | --- |
| [`safer-constraint`](safer-constraint.gif) (README hero) | Capabilities → Lint → Plan → Apply → Verify | A blocking `ADD CONSTRAINT … UNIQUE` run as the safer online sequence |
| [`declarative`](declarative.gif) | Pull → Edit → Diff → Apply → Verify | Pull the live table to a file, edit it, and converge the table on it |
| [`offline-lint`](offline-lint.gif) | Lint → Suggest → Fix → Lint clean | A blocking `CREATE INDEX` caught and fixed with no database |
| [`refusal`](refusal.gif) | Plan → JSON → Add column → Plan constraint | A change with no safe path refused with exit 2, then split as the guidance says |
| [`greenfield`](greenfield.gif) | Write → Diff → Apply → Verify | A table created from its desired `CREATE TABLE` file |
| [`copy-swap-resume`](copy-swap-resume.gif) (preview route) | Start → Status → Resume → Verify → Reap | A column retype killed with `SIGKILL` during its copy, then resumed from its checkpoint |

## Re-rendering

Prerequisites: node, `jq`, ImageMagick (`brew install imagemagick`), and the
[Playwright](https://playwright.dev) package where node finds it, such as
`npm install --prefix /tmp/pw playwright@1.59.1 && npx --prefix /tmp/pw playwright install chromium`
with `NODE_PATH=/tmp/pw/node_modules`. Then:

```sh
make demos                                            # record and render every scene
make demos DEMO_SCENES=refusal                        # record and render one scene
node scripts/demos/render.cjs safer-constraint        # re-render one, no database
```

A layout change re-renders from the committed recordings; a CLI output
change records again. The colors come from
[`src/terminal-theme.js`](src/terminal-theme.js), shared with SchemaBot's
CLI GIFs so the two projects' demos look alike.

## Keeping the recordings current

`make check-demo-recordings` records every scene again, writes nothing,
and fails with a line diff when a committed recording no longer matches
what the CLI prints. CI's demo job runs it after the tour, so a change that
alters a scene's output fails until the scene is recorded again in the same
change; the failure names the command, such as
`make demos DEMO_SCENES=refusal`. It masks what differs between two runs of
the same scene: timestamps, the server's minor version, how much WAL a
stopped run's slot holds, and how many chunks a copy-and-swap verify used
([`mask.cjs`](../../scripts/demos/mask.cjs), whose test pins each pattern).

It also fails when a GIF was not rendered from its committed recording:
`render.cjs` writes the recording's SHA-256 to
`recordings/<scene>.rendered`, and the check compares it, so a recording
updated without its GIF does not pass. A scene with no recording, and a
recording with no scene, fail too. The demo job runs on every PR that
changes code or anything in this directory besides Markdown.

Each re-render commits whole new binary blobs (no deltas), so re-render
only the scenes whose recorded output changed.
