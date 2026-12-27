package dbconn

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ConnectSession opens one dedicated connection on cfg's database, outside
// any pool, prepared exactly as a pooled connection would be: the same TLS
// posture, connect timeout, startup parameters, and BeforeConnect hook, and
// the same session bounds (lock_timeout and statement_timeout, LK-2) and
// catalog-first search_path applied once connected. It is for work that
// must not compete with a pool's connections for a seat — a lock held open
// while the holder draws on the pool — and that is not exclusive to one
// server session the way a session-level lock is; that one is
// AcquireTableLock, which also proves the session's affinity. The caller
// closes the connection; nothing recycles it.
func ConnectSession(ctx context.Context, cfg Config) (*pgx.Conn, error) {
	conn, _, err := connectDedicated(ctx, cfg)
	return conn, err
}

// poolSessionConnectTimeout is the connect timeout pgxpool gives a
// connection whose config names none.
const poolSessionConnectTimeout = 2 * time.Minute

// ConnectPoolSession opens one dedicated connection outside pool, prepared
// as pool prepares each connection it opens: pool's connection config, with
// its role, TLS, startup parameters, and notice handler, then its
// BeforeConnect and AfterConnect hooks. onNotice receives every notice the
// server sends the session, after pool's own notice handler, when pool has
// one. It is for a statement whose notices the caller must read, which a
// pooled connection hands only to the handler its pool was built with. The
// caller closes the connection; nothing recycles it.
func ConnectPoolSession(ctx context.Context, pool *pgxpool.Pool, onNotice pgconn.NoticeHandler) (*pgx.Conn, error) {
	pc := pool.Config()
	connConfig, err := poolSessionConfig(ctx, pc, onNotice)
	if err != nil {
		return nil, err
	}
	conn, err := pgx.ConnectConfig(ctx, connConfig)
	if err != nil {
		return nil, fmt.Errorf("connect pool session: %w", err)
	}
	if pc.AfterConnect != nil {
		if err := pc.AfterConnect(ctx, conn); err != nil {
			return nil, errors.Join(fmt.Errorf("prepare pool session: %w", err), conn.Close(ctx))
		}
	}
	return conn, nil
}

// poolSessionConfig is the config pc's pool dials a new connection with,
// once its BeforeConnect hook has run, with onNotice receiving every notice
// after the config's own handler.
func poolSessionConfig(ctx context.Context, pc *pgxpool.Config, onNotice pgconn.NoticeHandler) (*pgx.ConnConfig, error) {
	connConfig := pc.ConnConfig
	// The pool bounds a connect that names no timeout the same way.
	if connConfig.ConnectTimeout <= 0 {
		connConfig.ConnectTimeout = poolSessionConnectTimeout
	}
	if pc.BeforeConnect != nil {
		if err := pc.BeforeConnect(ctx, connConfig); err != nil {
			return nil, fmt.Errorf("before connect for pool session: %w", err)
		}
	}
	poolNotice := connConfig.OnNotice
	connConfig.OnNotice = func(c *pgconn.PgConn, n *pgconn.Notice) {
		if poolNotice != nil {
			poolNotice(c, n)
		}
		onNotice(c, n)
	}
	return connConfig, nil
}

// connectDedicated dials one bare connection from cfg and runs the pool's
// AfterConnect hooks on it, returning the pool configuration it was built
// from for a caller with more to prove about the session.
func connectDedicated(ctx context.Context, cfg Config) (*pgx.Conn, *pgxpool.Config, error) {
	pc, err := buildPoolConfig(cfg)
	if err != nil {
		return nil, nil, err
	}
	connConfig := pc.ConnConfig.Copy()
	if cfg.BeforeConnect != nil {
		if err := runBeforeConnect(ctx, cfg, connConfig); err != nil {
			return nil, nil, fmt.Errorf("before connect for dedicated session: %w", err)
		}
	}
	conn, err := pgx.ConnectConfig(ctx, connConfig)
	for err != nil {
		// A refused parameter is dropped from both configs, so a caller
		// that goes on to open more connections from pc, such as the
		// affinity proof's pinner, does not meet the same refusal.
		name, ok := dropRefusedLoginSetting(err, connConfig.RuntimeParams)
		if !ok {
			if refusal := startupParameterRefusal(err, connConfig.RuntimeParams); refusal != nil {
				return nil, nil, refusal
			}
			return nil, nil, fmt.Errorf("connect dedicated session: %w", err)
		}
		delete(pc.ConnConfig.RuntimeParams, name)
		conn, err = pgx.ConnectConfig(ctx, connConfig)
	}
	if err := pc.AfterConnect(ctx, conn); err != nil {
		return nil, nil, errors.Join(fmt.Errorf("prepare dedicated session: %w", err), conn.Close(ctx))
	}
	return conn, pc, nil
}
