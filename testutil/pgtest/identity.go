// Package pgtest guards connections to isolated loopback PostgreSQL fixtures.
package pgtest

import (
	"context"
	"errors"
	"net/netip"
	"regexp"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Guard installs a check on every physical connection, before any existing
// AfterConnect setup. Use a restricted database name pattern and test-only role.
func Guard(cfg *pgxpool.Config, database, user string, major int) error {
	invalid := errors.New("pgtest: unexpected database identity")
	if cfg == nil || cfg.ConnConfig == nil || database == "" || user == "" || major < 1 {
		return invalid
	}
	re, err := regexp.Compile("^(?:" + database + ")$")
	if err != nil || re.MatchString("") {
		return invalid
	}
	validate := func(c *pgx.ConnConfig) bool {
		addr, err := netip.ParseAddr(c.Host)
		return err == nil && addr.IsLoopback() && len(c.Fallbacks) == 0 && re.MatchString(c.Database) && c.User == user
	}
	if !validate(cfg.ConnConfig) {
		return invalid
	}
	before, after := cfg.BeforeConnect, cfg.AfterConnect
	cfg.BeforeConnect = func(ctx context.Context, c *pgx.ConnConfig) error {
		if before != nil {
			if err := before(ctx, c); err != nil {
				return err
			}
		}
		if !validate(c) {
			return invalid
		}
		return nil
	}
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		addr, err := netip.ParseAddrPort(c.PgConn().Conn().RemoteAddr().String())
		if err != nil || !addr.Addr().IsLoopback() {
			return invalid
		}
		var db, role string
		var version int
		if err := c.QueryRow(ctx, "SELECT current_database(),current_user,current_setting('server_version_num')::int / 10000").Scan(&db, &role, &version); err != nil || !re.MatchString(db) || role != user || version != major {
			return invalid
		}
		if after != nil {
			return after(ctx, c)
		}
		return nil
	}
	return nil
}
