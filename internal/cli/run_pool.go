package cli

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
)

// runPool opens a command's connection pool on first use and hands every
// later caller the same pool, so a run over many desired files connects and
// proves its session settings once, and a run that needs no database, such
// as one whose every file is refused before planning, never connects. A
// failed open is kept and returned to every later caller rather than
// retried.
type runPool struct {
	cfg     dbconn.Config
	pool    *pgxpool.Pool
	openErr error
}

// newRunPool returns a runPool that opens a pool from cfg when first asked.
func newRunPool(cfg dbconn.Config) *runPool {
	return &runPool{cfg: cfg}
}

// get returns the run's pool, opening it on the first call.
func (p *runPool) get(ctx context.Context) (*pgxpool.Pool, error) {
	if p.pool == nil && p.openErr == nil {
		p.pool, p.openErr = dbconn.NewPool(ctx, p.cfg)
	}
	return p.pool, p.openErr
}

// failed reports whether opening the pool failed, which fails every later
// file of a directory run the same way.
func (p *runPool) failed() bool {
	return p.openErr != nil
}

// close closes the pool if it was opened.
func (p *runPool) close() {
	if p.pool != nil {
		p.pool.Close()
	}
}
