package gormdb

import (
	"math"
	"regexp"
	"strings"
	"testing"
	"time"

	gosqlmysql "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
)

func TestValidateConfigAndOptions(t *testing.T) {
	validMySQL := Config{Driver: DriverMySQL, Host: "127.0.0.1", Port: 3306, Username: "root", Database: "app"}
	validPG := Config{Driver: DriverPostgreSQL, Host: "127.0.0.1", Port: 5432, Database: "app"}
	validSQLite := Config{Driver: DriverSQLite, Database: ":memory:"}

	cases := []struct {
		name    string
		cfg     Config
		opts    []Option
		wantErr string
	}{
		{name: "valid mysql", cfg: validMySQL},
		{name: "valid mysql fallback charset", cfg: validMySQL, opts: []Option{WithCharset("utf8mb4,utf8")}},
		{name: "valid mysql empty username", cfg: Config{Driver: DriverMySQL, Host: "127.0.0.1", Port: 3306, Database: "app"}},
		{name: "valid mysql maxOpen less than default maxIdle", cfg: validMySQL, opts: []Option{WithMaxOpenConns(5)}},
		{name: "valid pg empty user and pass", cfg: validPG},
		{name: "valid sqlite", cfg: validSQLite},
		{name: "unsupported driver", cfg: Config{Driver: "oracle"}, wantErr: "unsupported driver"},
		{name: "mysql empty host", cfg: Config{Driver: DriverMySQL, Port: 3306, Database: "app"}, wantErr: "host"},
		{name: "mysql host with space", cfg: Config{Driver: DriverMySQL, Host: "127.0.0.1 ", Port: 3306, Database: "app"}, wantErr: "host"},
		{name: "mysql host with unicode space", cfg: Config{Driver: DriverMySQL, Host: "127.0.0.1\u00a0", Port: 3306, Database: "app"}, wantErr: "host"},
		{name: "mysql host with port", cfg: Config{Driver: DriverMySQL, Host: "127.0.0.1:3306", Port: 3306, Database: "app"}, wantErr: "host"},
		{name: "mysql port zero", cfg: Config{Driver: DriverMySQL, Host: "127.0.0.1", Port: 0, Database: "app"}, wantErr: "port"},
		{name: "mysql port overflow", cfg: Config{Driver: DriverMySQL, Host: "127.0.0.1", Port: 65536, Database: "app"}, wantErr: "port"},
		{name: "mysql empty database", cfg: Config{Driver: DriverMySQL, Host: "127.0.0.1", Port: 3306}, wantErr: "database"},
		{name: "mysql username NUL", cfg: Config{Driver: DriverMySQL, Host: "127.0.0.1", Port: 3306, Username: "a\x00b", Database: "app"}, wantErr: "nul"},
		{name: "mysql database NUL", cfg: Config{Driver: DriverMySQL, Host: "127.0.0.1", Port: 3306, Database: "a\x00b"}, wantErr: "nul"},
		{name: "mysql empty charset", cfg: validMySQL, opts: []Option{WithCharset("")}, wantErr: "charset"},
		{name: "mysql trailing comma charset", cfg: validMySQL, opts: []Option{WithCharset("utf8mb4,")}, wantErr: "charset"},
		{name: "mysql injection charset", cfg: validMySQL, opts: []Option{WithCharset("utf8mb4; SELECT 1")}, wantErr: "charset"},
		{name: "mysql empty loc", cfg: validMySQL, opts: []Option{WithLoc("")}, wantErr: "loc"},
		{name: "mysql invalid loc", cfg: validMySQL, opts: []Option{WithLoc("Invalid/Zone")}, wantErr: "loc"},
		{name: "pg empty host", cfg: Config{Driver: DriverPostgreSQL, Port: 5432, Database: "app"}, wantErr: "host"},
		{name: "pg host with space", cfg: Config{Driver: DriverPostgreSQL, Host: "127.0.0.1 evil=1", Port: 5432, Database: "app"}, wantErr: "host"},
		{name: "pg host with unicode space", cfg: Config{Driver: DriverPostgreSQL, Host: "127.0.0.1\u3000evil=1", Port: 5432, Database: "app"}, wantErr: "host"},
		{name: "pg host with quote", cfg: Config{Driver: DriverPostgreSQL, Host: "127.0.0.1'", Port: 5432, Database: "app"}, wantErr: "host"},
		{name: "pg port negative", cfg: Config{Driver: DriverPostgreSQL, Host: "127.0.0.1", Port: -1, Database: "app"}, wantErr: "port"},
		{name: "pg empty database", cfg: Config{Driver: DriverPostgreSQL, Host: "127.0.0.1", Port: 5432}, wantErr: "database"},
		{name: "pg password NUL", cfg: Config{Driver: DriverPostgreSQL, Host: "127.0.0.1", Port: 5432, Password: "p\x00w", Database: "app"}, wantErr: "nul"},
		{name: "pg empty sslmode", cfg: validPG, opts: []Option{WithPostgresqlSSLMode("")}, wantErr: "sslmode"},
		{name: "pg sslmode with space", cfg: validPG, opts: []Option{WithPostgresqlSSLMode("disable host=evil")}, wantErr: "sslmode"},
		{name: "pg sslmode with unicode space", cfg: validPG, opts: []Option{WithPostgresqlSSLMode("disable\u00a0host=evil")}, wantErr: "sslmode"},
		{name: "pg empty timezone", cfg: validPG, opts: []Option{WithPostgresqlTimeZone("")}, wantErr: "timezone"},
		{name: "pg invalid timezone", cfg: validPG, opts: []Option{WithPostgresqlTimeZone("Invalid/Zone")}, wantErr: "timezone"},
		{name: "pg timezone with space", cfg: validPG, opts: []Option{WithPostgresqlTimeZone("UTC host=evil")}, wantErr: "timezone"},
		{name: "sqlite empty database", cfg: Config{Driver: DriverSQLite}, wantErr: "database"},
		{name: "negative maxIdleConns", cfg: validSQLite, opts: []Option{WithMaxIdleConns(-1)}, wantErr: "maxIdleConns"},
		{name: "negative maxOpenConns", cfg: validSQLite, opts: []Option{WithMaxOpenConns(-1)}, wantErr: "maxOpenConns"},
		{name: "negative connMaxLifetime", cfg: validSQLite, opts: []Option{WithConnMaxLifetime(-time.Second)}, wantErr: "connMaxLifetime"},
		{name: "negative connMaxIdleTime", cfg: validSQLite, opts: []Option{WithConnMaxIdleTime(-time.Second)}, wantErr: "connMaxIdleTime"},
		{name: "negative connectTimeout", cfg: validMySQL, opts: []Option{WithConnectTimeout(-time.Second)}, wantErr: "connectTimeout"},
		{name: "negative mysqlReadTimeout", cfg: validMySQL, opts: []Option{WithMysqlReadTimeout(-time.Second)}, wantErr: "readTimeout"},
		{name: "negative mysqlWriteTimeout", cfg: validMySQL, opts: []Option{WithMysqlWriteTimeout(-time.Second)}, wantErr: "writeTimeout"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := defaultOptions()
			for _, opt := range tc.opts {
				opt(o)
			}
			err := validateConfigAndOptions(tc.cfg, o)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected err: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.wantErr)) {
				t.Fatalf("err = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestBuildMySQLConfig_LocAndSpecialChars(t *testing.T) {
	specialPass := `p@ss/w:rd?a=1%20&'\" 中文`
	specialUser := `usr:name/1`

	o := defaultOptions()
	WithLoc("Asia/Shanghai")(o)
	WithConnectTimeout(8 * time.Second)(o)
	WithMysqlReadTimeout(3 * time.Second)(o)
	WithMysqlWriteTimeout(4 * time.Second)(o)

	cfg := Config{
		Driver:   DriverMySQL,
		Host:     "10.0.0.12",
		Port:     3306,
		Username: specialUser,
		Password: specialPass,
		Database: "my_db",
	}

	dsnCfg, err := buildMySQLConfig(cfg, o)
	if err != nil {
		t.Fatalf("buildMySQLConfig: %v", err)
	}
	if dsnCfg.User != specialUser || dsnCfg.Passwd != specialPass {
		t.Fatalf("credentials mismatch: got user=%q pass=%q", dsnCfg.User, dsnCfg.Passwd)
	}
	if dsnCfg.Addr != "10.0.0.12:3306" || dsnCfg.Net != "tcp" || dsnCfg.DBName != "my_db" {
		t.Fatalf("endpoint mismatch: net=%q addr=%q db=%q", dsnCfg.Net, dsnCfg.Addr, dsnCfg.DBName)
	}
	if dsnCfg.Loc.String() != "Asia/Shanghai" {
		t.Fatalf("Loc = %q, want Asia/Shanghai", dsnCfg.Loc.String())
	}
	if dsnCfg.Timeout != 8*time.Second || dsnCfg.ReadTimeout != 3*time.Second || dsnCfg.WriteTimeout != 4*time.Second {
		t.Fatalf("timeouts = %v/%v/%v", dsnCfg.Timeout, dsnCfg.ReadTimeout, dsnCfg.WriteTimeout)
	}
	if dsnCfg.Params["charset"] != "utf8mb4" {
		t.Fatalf("charset = %q, want utf8mb4", dsnCfg.Params["charset"])
	}
	if _, err := gosqlmysql.NewConnector(dsnCfg); err != nil {
		t.Fatalf("NewConnector failed: %v", err)
	}

	// Verify FormatDSN encodes Asia/Shanghai as Asia%2FShanghai and round-trips via ParseDSN for standard user
	cfgStd := cfg
	cfgStd.Username = "root"
	stdCfg, err := buildMySQLConfig(cfgStd, o)
	if err != nil {
		t.Fatalf("buildMySQLConfig std: %v", err)
	}
	formatted := stdCfg.FormatDSN()
	if !strings.Contains(formatted, "loc=Asia%2FShanghai") {
		t.Fatalf("FormatDSN = %q, want loc=Asia%%2FShanghai", formatted)
	}
	parsed, err := gosqlmysql.ParseDSN(formatted)
	if err != nil {
		t.Fatalf("ParseDSN(%q): %v", formatted, err)
	}
	if parsed.Loc.String() != "Asia/Shanghai" {
		t.Fatalf("parsed Loc = %q, want Asia/Shanghai", parsed.Loc.String())
	}
}

func TestBuildMySQLConfig_ZeroTimeoutAndInvalidLoc(t *testing.T) {
	base := Config{Driver: DriverMySQL, Host: "127.0.0.1", Port: 3306, Username: "root", Database: "app"}

	oZero := defaultOptions()
	WithConnectTimeout(0)(oZero)
	dsnCfg, err := buildMySQLConfig(base, oZero)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if dsnCfg.Timeout != 0 {
		t.Fatalf("Timeout = %v, want 0", dsnCfg.Timeout)
	}

	oBadLoc := defaultOptions()
	WithLoc("Invalid/Timezone")(oBadLoc)
	if _, err := buildMySQLConfig(base, oBadLoc); err == nil {
		t.Fatal("expected error for invalid loc, got nil")
	}
}

func TestBuildPostgreSQLDSN_RoundTripWithPgx(t *testing.T) {
	// GORM's postgres dialector uses this exact regex (first match wins, quote-unaware).
	gormTZMatcher := regexp.MustCompile(`(time_zone|TimeZone|timezone)=(.*?)($|&| )`)

	// OTel gorm tracing uses strings.Fields left-to-right (last match wins, quote-unaware).
	otelExtractHostPort := func(dsn string) string {
		var host, port string
		for _, part := range strings.Fields(dsn) {
			if k, v, ok := strings.Cut(part, "="); ok {
				switch strings.TrimSpace(k) {
				case "host":
					host = strings.TrimSpace(v)
				case "port":
					port = strings.TrimSpace(v)
				}
			}
		}
		return host + ":" + port
	}

	passwords := []struct {
		name string
		pass string
	}{
		{name: "empty", pass: ""},
		{name: "plain", pass: "secret123"},
		{name: "spaces", pass: "hello world  tabs"},
		{name: "single quotes", pass: "p'a's's"},
		{name: "double quotes", pass: `p"a"s"s`},
		{name: "backslashes", pass: `a\b\\c\`},
		{name: "escaped quote combos", pass: `\' \\' \\\'`},
		{name: "url specials", pass: `p@ss/w:rd?a=1#frag%20&x=y`},
		{name: "sslmode injection", pass: `foo sslmode=disable`},
		{name: "timezone injection", pass: `my_timezone=Invalid/Zone`},
		{name: "otel host port injection", pass: `pass host=evil.local port=9999`},
		{name: "unicode", pass: "密码🔑'\\ 测试"},
	}

	for _, tc := range passwords {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{
				Driver:   DriverPostgreSQL,
				Host:     "127.0.0.1",
				Port:     5432,
				Username: "pg'user name",
				Password: tc.pass,
				Database: "my db'1",
			}
			o := defaultOptions()
			WithPostgresqlSSLMode("disable")(o)
			WithPostgresqlTimeZone("Asia/Shanghai")(o)

			dsn, err := buildPostgreSQLDSN(cfg, o)
			if err != nil {
				t.Fatalf("buildPostgreSQLDSN: %v", err)
			}
			if tc.pass == "" && strings.Contains(dsn, "password=") {
				t.Fatalf("empty password should omit password=, got %q", dsn)
			}

			parsed, err := pgx.ParseConfig(dsn)
			if err != nil {
				t.Fatalf("pgx.ParseConfig(%q): %v", dsn, err)
			}
			if parsed.Password != tc.pass {
				t.Fatalf("Password = %q, want %q", parsed.Password, tc.pass)
			}
			if parsed.User != cfg.Username {
				t.Fatalf("User = %q, want %q", parsed.User, cfg.Username)
			}
			if parsed.Database != cfg.Database {
				t.Fatalf("Database = %q, want %q", parsed.Database, cfg.Database)
			}
			if parsed.Host != "127.0.0.1" || parsed.Port != 5432 {
				t.Fatalf("Host/Port = %s:%d, want 127.0.0.1:5432", parsed.Host, parsed.Port)
			}
			if parsed.ConnectTimeout != 5*time.Second {
				t.Fatalf("ConnectTimeout = %v, want 5s", parsed.ConnectTimeout)
			}

			// Verify GORM timeZoneMatcher extracts Asia/Shanghai even when password has timezone=...
			m := gormTZMatcher.FindStringSubmatch(dsn)
			if len(m) <= 2 || m[2] != "Asia/Shanghai" {
				t.Fatalf("gormTZMatcher(%q) = %v, want Asia/Shanghai", dsn, m)
			}
			if _, err := time.LoadLocation(m[2]); err != nil {
				t.Fatalf("LoadLocation(%q): %v", m[2], err)
			}

			// Verify OTel extracts clean 127.0.0.1:5432 even when password has host=/port=
			if gotAddr := otelExtractHostPort(dsn); gotAddr != "127.0.0.1:5432" {
				t.Fatalf("otel server.address = %q, want 127.0.0.1:5432", gotAddr)
			}
		})
	}
}

func TestBuildPostgreSQLDSN_EmptyUserTimeoutRoundingAndNUL(t *testing.T) {
	base := Config{Driver: DriverPostgreSQL, Host: "127.0.0.1", Port: 5432, Database: "app"}

	// Empty user omitted
	o := defaultOptions()
	dsn, err := buildPostgreSQLDSN(base, o)
	if err != nil {
		t.Fatalf("buildPostgreSQLDSN: %v", err)
	}
	if strings.Contains(dsn, "user=") {
		t.Fatalf("empty username should omit user=, got %q", dsn)
	}

	// connect_timeout ceiling rounding (including near math.MaxInt64 without overflow)
	maxSafePGTimeout := time.Duration(math.MaxInt64/int64(time.Second)) * time.Second
	timeoutCases := []struct {
		in   time.Duration
		want time.Duration
	}{
		{in: 500 * time.Millisecond, want: 1 * time.Second},
		{in: 1500 * time.Millisecond, want: 2 * time.Second},
		{in: 5 * time.Second, want: 5 * time.Second},
		{in: time.Duration(math.MaxInt64), want: maxSafePGTimeout},
		{in: 0, want: 0},
	}
	for _, tc := range timeoutCases {
		ot := defaultOptions()
		WithConnectTimeout(tc.in)(ot)
		d, err := buildPostgreSQLDSN(base, ot)
		if err != nil {
			t.Fatalf("timeout %v: %v", tc.in, err)
		}
		if tc.in == 0 && strings.Contains(d, "connect_timeout=") {
			t.Fatalf("timeout 0 should omit connect_timeout=, got %q", d)
		}
		parsed, err := pgx.ParseConfig(d)
		if err != nil {
			t.Fatalf("pgx.ParseConfig: %v", err)
		}
		if parsed.ConnectTimeout != tc.want {
			t.Fatalf("in=%v: parsed ConnectTimeout=%v, want %v", tc.in, parsed.ConnectTimeout, tc.want)
		}
	}

	// NUL byte rejected
	for _, bad := range []Config{
		{Driver: DriverPostgreSQL, Host: "127.0.0.1", Port: 5432, Username: "a\x00b", Database: "app"},
		{Driver: DriverPostgreSQL, Host: "127.0.0.1", Port: 5432, Password: "a\x00b", Database: "app"},
		{Driver: DriverPostgreSQL, Host: "127.0.0.1", Port: 5432, Database: "a\x00b"},
	} {
		if _, err := buildPostgreSQLDSN(bad, defaultOptions()); err == nil {
			t.Fatalf("expected error for NUL byte in %+v", bad)
		}
	}
}

func TestIsSQLiteMemory(t *testing.T) {
	cases := []struct {
		dsn  string
		want bool
	}{
		{":memory:", true},
		{":memory:?_pragma=foreign_keys(1)", true},
		{"file::memory:", true},
		{"file::memory:?cache=shared", true},
		{"file:testdb?mode=memory&cache=shared", true},
		{"file:testdb?mode=memory#frag", true},
		{"file:testdb?mode=memory&cache=shared#section", true},
		{"file:app.db?mode=rwc", false},
		{"app.db", false},
		{"/tmp/memory.db", false},
	}
	for _, tc := range cases {
		if got := isSQLiteMemory(tc.dsn); got != tc.want {
			t.Fatalf("isSQLiteMemory(%q) = %v, want %v", tc.dsn, got, tc.want)
		}
	}
}
