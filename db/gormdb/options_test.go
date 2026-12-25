package gormdb

import (
	"testing"
	"time"

	gormlib "gorm.io/gorm"
)

func TestDefaultOptions(t *testing.T) {
	o := defaultOptions()
	if o.charset != "utf8mb4" {
		t.Fatalf("charset = %q, want utf8mb4", o.charset)
	}
	if !o.parseTime {
		t.Fatal("parseTime = false, want true")
	}
	if o.loc != "Local" {
		t.Fatalf("loc = %q, want Local", o.loc)
	}
	if o.postgresqlSSLMode != "disable" {
		t.Fatalf("postgresqlSSLMode = %q, want disable", o.postgresqlSSLMode)
	}
	if o.postgresqlTimeZone != "Asia/Shanghai" {
		t.Fatalf("postgresqlTimeZone = %q, want Asia/Shanghai", o.postgresqlTimeZone)
	}
	if o.mysqlDefaultStringSize != 0 {
		t.Fatalf("mysqlDefaultStringSize = %d, want 0", o.mysqlDefaultStringSize)
	}
	if o.connectTimeout != 5*time.Second {
		t.Fatalf("connectTimeout = %v, want 5s", o.connectTimeout)
	}
	if o.mysqlReadTimeout != 0 || o.mysqlWriteTimeout != 0 {
		t.Fatalf("mysql read/write timeout = %v/%v, want 0/0", o.mysqlReadTimeout, o.mysqlWriteTimeout)
	}
}

func TestResolvePoolConfig_DefaultsAndExplicitOverrides(t *testing.T) {
	// MySQL / PostgreSQL defaults
	for _, driver := range []string{DriverMySQL, DriverPostgreSQL} {
		got := resolvePoolConfig(driver, defaultOptions())
		want := poolConfig{
			maxIdleConns:    10,
			maxOpenConns:    100,
			connMaxLifetime: 30 * time.Minute,
			connMaxIdleTime: 10 * time.Minute,
		}
		if got != want {
			t.Fatalf("driver=%s default pool = %+v, want %+v", driver, got, want)
		}
	}

	// SQLite defaults (1 / 1 / 0 / 0)
	gotSQLite := resolvePoolConfig(DriverSQLite, defaultOptions())
	wantSQLite := poolConfig{
		maxIdleConns:    1,
		maxOpenConns:    1,
		connMaxLifetime: 0,
		connMaxIdleTime: 0,
	}
	if gotSQLite != wantSQLite {
		t.Fatalf("sqlite default pool = %+v, want %+v", gotSQLite, wantSQLite)
	}

	// Explicit 0 override on SQLite must take precedence over default 1
	oZero := defaultOptions()
	WithMaxOpenConns(0)(oZero)
	WithMaxIdleConns(0)(oZero)
	gotZero := resolvePoolConfig(DriverSQLite, oZero)
	if gotZero.maxOpenConns != 0 || gotZero.maxIdleConns != 0 {
		t.Fatalf("sqlite explicit zero pool = %+v, want maxOpen=0 maxIdle=0", gotZero)
	}

	// Explicit non-zero override on SQLite
	oCustom := defaultOptions()
	WithMaxOpenConns(4)(oCustom)
	WithMaxIdleConns(2)(oCustom)
	WithConnMaxLifetime(5 * time.Minute)(oCustom)
	WithConnMaxIdleTime(2 * time.Minute)(oCustom)
	gotCustom := resolvePoolConfig(DriverSQLite, oCustom)
	wantCustom := poolConfig{
		maxIdleConns:    2,
		maxOpenConns:    4,
		connMaxLifetime: 5 * time.Minute,
		connMaxIdleTime: 2 * time.Minute,
	}
	if gotCustom != wantCustom {
		t.Fatalf("sqlite custom pool = %+v, want %+v", gotCustom, wantCustom)
	}

	// Explicit 0 override on MySQL must override 100/10/30m/10m
	oMySQLZero := defaultOptions()
	WithMaxOpenConns(0)(oMySQLZero)
	WithMaxIdleConns(0)(oMySQLZero)
	WithConnMaxLifetime(0)(oMySQLZero)
	WithConnMaxIdleTime(0)(oMySQLZero)
	gotMySQLZero := resolvePoolConfig(DriverMySQL, oMySQLZero)
	if gotMySQLZero != (poolConfig{}) {
		t.Fatalf("mysql explicit zero pool = %+v, want all zero", gotMySQLZero)
	}
}

func TestNewOptions_TimeoutsAndGormConfig(t *testing.T) {
	o := defaultOptions()
	WithConnectTimeout(0)(o)
	WithMysqlReadTimeout(3 * time.Second)(o)
	WithMysqlWriteTimeout(4 * time.Second)(o)
	WithGormConfig(nil)(o)
	WithGormConfig(func(c *gormlib.Config) { c.TranslateError = true })(o)
	WithGormConfig(func(c *gormlib.Config) { c.SkipDefaultTransaction = true })(o)

	if o.connectTimeout != 0 {
		t.Fatalf("connectTimeout = %v, want 0", o.connectTimeout)
	}
	if o.mysqlReadTimeout != 3*time.Second || o.mysqlWriteTimeout != 4*time.Second {
		t.Fatalf("mysql timeouts = %v/%v, want 3s/4s", o.mysqlReadTimeout, o.mysqlWriteTimeout)
	}
	if len(o.gormConfigFns) != 2 {
		t.Fatalf("len(gormConfigFns) = %d, want 2 (nil ignored)", len(o.gormConfigFns))
	}
}
