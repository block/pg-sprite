// Each case is two outputs of the same step from two runs: mask must make
// them equal, and must still tell apart an output whose real content
// changed. make check-demo-recordings runs it first:
// node --test scripts/demos/mask.test.cjs
const test = require('node:test');
const assert = require('node:assert');
const { mask } = require('./mask.cjs');

const cases = [
  {
    name: 'a timestamp in another zone and precision',
    a: 'started:   2026-12-10T05:56:54.123456+05:30',
    b: 'started:   2026-12-11T00:01:02Z',
    changed: 'finished:  2026-12-10T05:56:54.123456+05:30',
  },
  {
    name: "a copy-and-swap verify's chunk count",
    a: 'detail:    verified 2000000 rows in 31 chunks; the retained source is dropped',
    b: 'detail:    verified 2000000 rows in 26 chunks; the retained source is dropped',
    changed: 'detail:    verified 1999999 rows in 31 chunks; the retained source is dropped',
  },
  {
    name: "the server's minor version",
    a: 'server:    PostgreSQL 16.16',
    b: 'server:    PostgreSQL 16.17',
    changed: 'server:    MySQL 16.16',
  },
  {
    name: "a stopped run's retained WAL",
    a: 'slot pgsprite_orders retaining 1.6 KiB of WAL',
    b: 'slot pgsprite_orders retaining 212 B of WAL',
    changed: 'slot pgsprite_users retaining 1.6 KiB of WAL',
  },
];

for (const c of cases) {
  test(c.name, () => {
    assert.strictEqual(mask(c.a), mask(c.b), 'two runs of the same step mask equal');
    assert.notStrictEqual(mask(c.a), mask(c.changed), 'a real change still differs');
  });
}
