// Package pgtest guards connections to isolated loopback PostgreSQL fixtures.
package pgtest

import (
	"context"
	"errors"
	"net/netip"
	"regexp"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var errIdentity = errors.New("pgtest: unexpected database identity")

// Target pins a writable fixture. Database and User are exact names.
// Supply the loopback port and decimal pg_control_system().system_identifier
// independently from the fixture launcher. Never learn them from the DSN or
// the connection being checked. Physical replicas share a system identifier.
type Target struct {
	Database, User string
	Major          int
	Port           uint16
	SystemID       string
}

func (t Target) valid() bool {
	id, err := strconv.ParseUint(t.SystemID, 10, 64)
	return t.Database != "" && t.User != "" && t.Major > 0 && t.Port != 0 && err == nil && id != 0
}

// GuardCluster checks every physical connection, including the actual peer
// port, cluster and writer role, before the caller's AfterConnect. Use a
// direct connection and a fixture account permitted to call pg_control_system.
// Lower-level ValidateConnect and AfterConnect hooks run too early to be
// guarded and are rejected. Install setup on pgxpool.Config.AfterConnect.
func GuardCluster(cfg *pgxpool.Config, t Target) error {
	if !t.valid() {
		return errIdentity
	}
	return guard(cfg, t, func(db string) bool { return db == t.Database })
}

// Guard installs a check on every physical connection, before any existing
// AfterConnect setup. Use a restricted database name pattern and test-only role.
func Guard(cfg *pgxpool.Config, database, user string, major int) error {
	re, err := regexp.Compile(database)
	if err != nil || re.MatchString("") {
		return errIdentity
	}
	// Match the whole name without changing the caller's expression.
	// Prefer a full match even when an earlier alternative is a prefix.
	re.Longest()
	return guard(cfg, Target{User: user, Major: major}, func(db string) bool {
		loc := re.FindStringIndex(db)
		return loc != nil && loc[0] == 0 && loc[1] == len(db)
	})
}

func guard(cfg *pgxpool.Config, t Target, matches func(string) bool) error {
	if cfg == nil || cfg.ConnConfig == nil || t.User == "" || t.Major < 1 {
		return errIdentity
	}
	validate := func(c *pgx.ConnConfig) bool {
		addr, err := netip.ParseAddr(c.Host)
		if t.Port != 0 && (c.Port != t.Port || c.ValidateConnect != nil || c.AfterConnect != nil) {
			return false
		}
		return err == nil && addr.IsLoopback() && len(c.Fallbacks) == 0 && matches(c.Database) && c.User == t.User
	}
	if !validate(cfg.ConnConfig) {
		return errIdentity
	}
	before, after := cfg.BeforeConnect, cfg.AfterConnect
	cfg.BeforeConnect = func(ctx context.Context, c *pgx.ConnConfig) error {
		if before != nil {
			if err := before(ctx, c); err != nil {
				return err
			}
		}
		if !validate(c) {
			return errIdentity
		}
		return nil
	}
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		if err := t.check(ctx, c, matches); err != nil {
			return err
		}
		if after != nil {
			return after(ctx, c)
		}
		return nil
	}
	return nil
}

func (t Target) check(ctx context.Context, c *pgx.Conn, matches func(string) bool) error {
	addr, err := netip.ParseAddrPort(c.PgConn().Conn().RemoteAddr().String())
	if err != nil || !addr.Addr().IsLoopback() || t.Port != 0 && addr.Port() != t.Port {
		return errIdentity
	}
	var db, role string
	var version int
	const identity = "SELECT pg_catalog.current_database(),current_user,pg_catalog.current_setting('server_version_num')::int / 10000"
	if err := c.QueryRow(ctx, identity).Scan(&db, &role, &version); err != nil || !matches(db) || role != t.User || version != t.Major {
		return errIdentity
	}
	if t.SystemID != "" {
		const cluster = "SELECT system_identifier::text, pg_catalog.pg_is_in_recovery(), pg_catalog.current_setting('transaction_read_only')::boolean FROM pg_catalog.pg_control_system()"
		var id string
		var replica, readOnly bool
		if err := c.QueryRow(ctx, cluster).Scan(&id, &replica, &readOnly); err != nil || id != t.SystemID || replica || readOnly {
			return errIdentity
		}
	}
	return nil
}
