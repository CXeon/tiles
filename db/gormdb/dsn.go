package gormdb

import (
	"fmt"
	"math"
	"net/url"
	"strings"
	"time"
	"unicode"

	gosqlmysql "github.com/go-sql-driver/mysql"
)

func hasForbiddenUnquotedChar(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) || r < 0x20 || r == 0x7f || r == '\'' || r == '"' || r == '\\' {
			return true
		}
	}
	return false
}

// isValidMySQLCharset 校验 MySQL charset 参数（支持逗号分隔的回退列表，如 "utf8mb4,utf8"）。
// go-sql-driver/mysql 会将每段直接拼入 "SET NAMES <cs>"，仅允许 ASCII 字母、数字和下划线以防语法破坏或注入。
func isValidMySQLCharset(s string) bool {
	if s == "" {
		return false
	}
	for _, part := range strings.Split(s, ",") {
		if part == "" {
			return false
		}
		for _, r := range part {
			isAlphaNum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_'
			if !isAlphaNum {
				return false
			}
		}
	}
	return true
}

func validateConfigAndOptions(cfg Config, o *options) error {
	if o.maxIdleConns < 0 {
		return fmt.Errorf("invalid maxIdleConns: %d (must be >= 0)", o.maxIdleConns)
	}
	if o.maxOpenConns < 0 {
		return fmt.Errorf("invalid maxOpenConns: %d (must be >= 0)", o.maxOpenConns)
	}
	if o.connMaxLifetime < 0 {
		return fmt.Errorf("invalid connMaxLifetime: %v (must be >= 0)", o.connMaxLifetime)
	}
	if o.connMaxIdleTime < 0 {
		return fmt.Errorf("invalid connMaxIdleTime: %v (must be >= 0)", o.connMaxIdleTime)
	}
	if o.connectTimeout < 0 {
		return fmt.Errorf("invalid connectTimeout: %v (must be >= 0)", o.connectTimeout)
	}
	if o.mysqlReadTimeout < 0 {
		return fmt.Errorf("invalid mysql readTimeout: %v (must be >= 0)", o.mysqlReadTimeout)
	}
	if o.mysqlWriteTimeout < 0 {
		return fmt.Errorf("invalid mysql writeTimeout: %v (must be >= 0)", o.mysqlWriteTimeout)
	}

	switch cfg.Driver {
	case DriverMySQL:
		if cfg.Host == "" || hasForbiddenUnquotedChar(cfg.Host) || strings.Contains(cfg.Host, ":") {
			return fmt.Errorf("invalid mysql host: %q", cfg.Host)
		}
		if cfg.Port <= 0 || cfg.Port > 65535 {
			return fmt.Errorf("invalid mysql port: %d", cfg.Port)
		}
		if cfg.Database == "" {
			return fmt.Errorf("mysql database is required")
		}
		if strings.ContainsRune(cfg.Username, 0) {
			return fmt.Errorf("mysql username contains NUL byte")
		}
		if strings.ContainsRune(cfg.Database, 0) {
			return fmt.Errorf("mysql database contains NUL byte")
		}
		if !isValidMySQLCharset(o.charset) {
			return fmt.Errorf("invalid mysql charset: %q", o.charset)
		}
		if o.loc == "" {
			return fmt.Errorf("mysql loc cannot be empty")
		}
		if _, err := time.LoadLocation(o.loc); err != nil {
			return fmt.Errorf("invalid mysql loc %q: %w", o.loc, err)
		}
	case DriverPostgreSQL:
		if cfg.Host == "" || hasForbiddenUnquotedChar(cfg.Host) {
			return fmt.Errorf("invalid postgresql host: %q", cfg.Host)
		}
		if cfg.Port <= 0 || cfg.Port > 65535 {
			return fmt.Errorf("invalid postgresql port: %d", cfg.Port)
		}
		if cfg.Database == "" {
			return fmt.Errorf("postgresql database is required")
		}
		if strings.ContainsRune(cfg.Username, 0) {
			return fmt.Errorf("postgresql username contains NUL byte")
		}
		if strings.ContainsRune(cfg.Password, 0) {
			return fmt.Errorf("postgresql password contains NUL byte")
		}
		if strings.ContainsRune(cfg.Database, 0) {
			return fmt.Errorf("postgresql database contains NUL byte")
		}
		if o.postgresqlSSLMode == "" || hasForbiddenUnquotedChar(o.postgresqlSSLMode) {
			return fmt.Errorf("invalid postgresql sslmode: %q", o.postgresqlSSLMode)
		}
		if o.postgresqlTimeZone == "" || hasForbiddenUnquotedChar(o.postgresqlTimeZone) {
			return fmt.Errorf("invalid postgresql timezone: %q", o.postgresqlTimeZone)
		}
		if _, err := time.LoadLocation(o.postgresqlTimeZone); err != nil {
			return fmt.Errorf("invalid postgresql timezone %q: %w", o.postgresqlTimeZone, err)
		}
	case DriverSQLite:
		if cfg.Database == "" {
			return fmt.Errorf("sqlite database path is required")
		}
	default:
		return fmt.Errorf(
			"unsupported driver: %q (supported: %s, %s, %s)",
			cfg.Driver, DriverMySQL, DriverPostgreSQL, DriverSQLite,
		)
	}

	return nil
}

func buildMySQLConfig(cfg Config, o *options) (*gosqlmysql.Config, error) {
	if !isValidMySQLCharset(o.charset) {
		return nil, fmt.Errorf("invalid mysql charset: %q", o.charset)
	}
	if o.loc == "" {
		return nil, fmt.Errorf("mysql loc cannot be empty")
	}

	loc, err := time.LoadLocation(o.loc)
	if err != nil {
		return nil, fmt.Errorf("invalid mysql loc %q: %w", o.loc, err)
	}

	dsnCfg := gosqlmysql.NewConfig()
	dsnCfg.User = cfg.Username
	dsnCfg.Passwd = cfg.Password
	dsnCfg.Net = "tcp"
	dsnCfg.Addr = fmt.Sprintf("%s:%d", cfg.Host, cfg.Port)
	dsnCfg.DBName = cfg.Database
	dsnCfg.ParseTime = o.parseTime
	dsnCfg.Loc = loc
	dsnCfg.Timeout = o.connectTimeout
	dsnCfg.ReadTimeout = o.mysqlReadTimeout
	dsnCfg.WriteTimeout = o.mysqlWriteTimeout
	dsnCfg.Params = map[string]string{
		"charset": o.charset,
	}
	return dsnCfg, nil
}

func quotePGValue(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, `'`, `\'`)
	return "'" + v + "'"
}

func buildPostgreSQLDSN(cfg Config, o *options) (string, error) {
	if strings.ContainsRune(cfg.Username, 0) {
		return "", fmt.Errorf("postgresql username contains NUL byte")
	}
	if strings.ContainsRune(cfg.Password, 0) {
		return "", fmt.Errorf("postgresql password contains NUL byte")
	}
	if strings.ContainsRune(cfg.Database, 0) {
		return "", fmt.Errorf("postgresql database contains NUL byte")
	}
	if o.postgresqlTimeZone == "" || hasForbiddenUnquotedChar(o.postgresqlTimeZone) {
		return "", fmt.Errorf("invalid postgresql timezone: %q", o.postgresqlTimeZone)
	}
	if _, err := time.LoadLocation(o.postgresqlTimeZone); err != nil {
		return "", fmt.Errorf("invalid postgresql timezone %q: %w", o.postgresqlTimeZone, err)
	}

	// TimeZone 置顶以防凭据中含 timezone=... 被 gorm.io/driver/postgres 的首次匹配正则劫持；
	// host/port 置底以防密码中含空格加 host=/port= 被 otelgorm 的末次覆盖逻辑污染 server.address。
	parts := make([]string, 0, 8)
	parts = append(parts,
		fmt.Sprintf("TimeZone=%s", o.postgresqlTimeZone),
		fmt.Sprintf("sslmode=%s", o.postgresqlSSLMode),
	)
	if o.connectTimeout > 0 {
		const maxPGTimeoutSecs = int64(math.MaxInt64 / time.Second)
		secs := int64(o.connectTimeout / time.Second)
		if o.connectTimeout%time.Second != 0 && secs < maxPGTimeoutSecs {
			secs++
		}
		parts = append(parts, fmt.Sprintf("connect_timeout=%d", secs))
	}
	if cfg.Username != "" {
		parts = append(parts, fmt.Sprintf("user=%s", quotePGValue(cfg.Username)))
	}
	if cfg.Password != "" {
		parts = append(parts, fmt.Sprintf("password=%s", quotePGValue(cfg.Password)))
	}
	parts = append(parts,
		fmt.Sprintf("dbname=%s", quotePGValue(cfg.Database)),
		fmt.Sprintf("host=%s", cfg.Host),
		fmt.Sprintf("port=%d", cfg.Port),
	)
	return strings.Join(parts, " "), nil
}

func isSQLiteMemory(dsn string) bool {
	if dsn == ":memory:" || strings.HasPrefix(dsn, ":memory:?") {
		return true
	}
	if dsn == "file::memory:" || strings.HasPrefix(dsn, "file::memory:?") {
		return true
	}
	if strings.HasPrefix(dsn, "file:") {
		if _, query, ok := strings.Cut(dsn, "?"); ok {
			query, _, _ = strings.Cut(query, "#")
			if q, err := url.ParseQuery(query); err == nil && q.Get("mode") == "memory" {
				return true
			}
		}
	}
	return false
}
