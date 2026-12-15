// mask replaces the parts of a recorded command's output that differ between
// two runs of the same scene: timestamps (also in the zone the recording ran
// in), the server's minor version, the WAL a stopped run's slot holds, and
// how many chunks a copy-and-swap verify used (chunk size adapts to how fast
// each chunk ran). A timestamp is masked whatever its RFC 3339 layout, so a
// change from one layout to another passes the check.
//
// mask.test.cjs pins each pattern: add a case there with every new one.
function mask(output) {
  return output
    .replace(/\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?(Z|[+-]\d\d:\d\d)/g, '<time>')
    .replace(/ in \d+ chunks\b/g, ' in <n> chunks')
    .replace(/PostgreSQL \d+\.\d+/g, 'PostgreSQL <version>')
    .replace(/retaining \S+ \S+ of WAL/g, 'retaining <size> of WAL');
}

module.exports = { mask };
