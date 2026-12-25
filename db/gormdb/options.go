package gormdb

import (
	"time"

	gormlib "gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// Option 是数据库客户端的可选配置函数
type Option func(*options)

type poolConfig struct {
	maxIdleConns    int
	maxOpenConns    int
	connMaxLifetime time.Duration
	connMaxIdleTime time.Duration
}

type options struct {
	// 连接池选项（记录是否由调用方显式设置，用于按驱动区分默认值）
	maxIdleConns       int
	hasMaxIdleConns    bool
	maxOpenConns       int
	hasMaxOpenConns    bool
	connMaxLifetime    time.Duration
	hasConnMaxLifetime bool
	connMaxIdleTime    time.Duration
	hasConnMaxIdleTime bool

	// 网络超时选项
	connectTimeout time.Duration

	// GORM 配置、日志与插件
	gormConfigFns []func(*gormlib.Config)
	gormLogger    gormlogger.Interface
	gormPlugins   []gormlib.Plugin

	// MySQL 专属选项
	charset                        string
	parseTime                      bool
	loc                            string
	mysqlReadTimeout               time.Duration
	mysqlWriteTimeout              time.Duration
	mysqlDefaultStringSize         uint
	mysqlDisableDatetimePrecision  bool
	mysqlDontSupportRenameIndex    bool
	mysqlDontSupportRenameColumn   bool
	mysqlSkipInitializeWithVersion bool

	// PostgreSQL 专属选项
	postgresqlSSLMode              string
	postgresqlTimeZone             string
	postgresqlPreferSimpleProtocol bool
}

func defaultOptions() *options {
	return &options{
		charset:            "utf8mb4",
		parseTime:          true,
		loc:                "Local",
		postgresqlSSLMode:  "disable",
		postgresqlTimeZone: "Asia/Shanghai",
		maxIdleConns:       10,
		maxOpenConns:       100,
		connMaxLifetime:    30 * time.Minute,
		connMaxIdleTime:    10 * time.Minute,
		connectTimeout:     5 * time.Second,
	}
}

func resolvePoolConfig(driver string, o *options) poolConfig {
	var cfg poolConfig
	if driver == DriverSQLite {
		cfg = poolConfig{
			maxIdleConns:    1,
			maxOpenConns:    1,
			connMaxLifetime: 0,
			connMaxIdleTime: 0,
		}
	} else {
		cfg = poolConfig{
			maxIdleConns:    10,
			maxOpenConns:    100,
			connMaxLifetime: 30 * time.Minute,
			connMaxIdleTime: 10 * time.Minute,
		}
	}

	if o.hasMaxIdleConns {
		cfg.maxIdleConns = o.maxIdleConns
	}
	if o.hasMaxOpenConns {
		cfg.maxOpenConns = o.maxOpenConns
	}
	if o.hasConnMaxLifetime {
		cfg.connMaxLifetime = o.connMaxLifetime
	}
	if o.hasConnMaxIdleTime {
		cfg.connMaxIdleTime = o.connMaxIdleTime
	}
	return cfg
}

// --- 连接池选项 ---

// WithMaxIdleConns 设置最大空闲连接数（MySQL/PostgreSQL 默认 10，SQLite 默认 1）
func WithMaxIdleConns(n int) Option {
	return func(o *options) {
		o.maxIdleConns = n
		o.hasMaxIdleConns = true
	}
}

// WithMaxOpenConns 设置最大打开连接数（MySQL/PostgreSQL 默认 100，SQLite 默认 1）
func WithMaxOpenConns(n int) Option {
	return func(o *options) {
		o.maxOpenConns = n
		o.hasMaxOpenConns = true
	}
}

// WithConnMaxLifetime 设置连接最大复用时长（MySQL/PostgreSQL 默认 30m，SQLite 默认 0）
func WithConnMaxLifetime(d time.Duration) Option {
	return func(o *options) {
		o.connMaxLifetime = d
		o.hasConnMaxLifetime = true
	}
}

// WithConnMaxIdleTime 设置连接最大空闲时长（MySQL/PostgreSQL 默认 10m，SQLite 默认 0）
func WithConnMaxIdleTime(d time.Duration) Option {
	return func(o *options) {
		o.connMaxIdleTime = d
		o.hasConnMaxIdleTime = true
	}
}

// --- 网络超时 ---

// WithConnectTimeout 设置建连超时时间，默认 5s。
// 设为 0 表示不额外限制（使用底层驱动/系统默认行为）；小于 0 返回校验错误。
// 适用于 MySQL（DSN Timeout）和 PostgreSQL（connect_timeout，按 libpq/pgx 规范向上取整至整秒）；SQLite 忽略。
func WithConnectTimeout(d time.Duration) Option {
	return func(o *options) {
		o.connectTimeout = d
	}
}

// --- GORM 配置、日志与插件 ---

// WithGormConfig 通过回调自定义底层 *gorm.Config（如 SkipDefaultTransaction、
// TranslateError、NamingStrategy、PrepareStmt 等）。
// 可多次调用，按传入顺序依次执行；fn 为 nil 时忽略。
// 若同时通过 WithGormLogger 传入非 nil Logger，WithGormLogger 优先生效。
func WithGormConfig(fn func(*gormlib.Config)) Option {
	return func(o *options) {
		if fn != nil {
			o.gormConfigFns = append(o.gormConfigFns, fn)
		}
	}
}

// WithGormLogger 注入自定义 GORM 日志实现
func WithGormLogger(l gormlogger.Interface) Option {
	return func(o *options) {
		o.gormLogger = l
	}
}

// WithGormPlugins 在 Open 之后通过 db.Use 注册 GORM 插件（如 OTel tracing 插件）。
// 忽略 nil 插件；任一插件注册失败，New 关闭已建连接池并返回该错误。
func WithGormPlugins(plugins ...gormlib.Plugin) Option {
	return func(o *options) {
		o.gormPlugins = append(o.gormPlugins, plugins...)
	}
}

// --- MySQL 专属 ---

// WithCharset 设置 MySQL 字符集，默认 utf8mb4（仅对 MySQL 生效）
func WithCharset(charset string) Option {
	return func(o *options) {
		o.charset = charset
	}
}

// WithParseTime 设置是否解析时间类型，默认 true（仅对 MySQL 生效）
func WithParseTime(parseTime bool) Option {
	return func(o *options) {
		o.parseTime = parseTime
	}
}

// WithLoc 设置 MySQL 时区（如 "Local"、"UTC"、"Asia/Shanghai"），默认 Local（仅对 MySQL 生效）
func WithLoc(loc string) Option {
	return func(o *options) {
		o.loc = loc
	}
}

// WithMysqlReadTimeout 设置 MySQL 单次 I/O 读超时，默认 0（不限制）；小于 0 返回校验错误
func WithMysqlReadTimeout(d time.Duration) Option {
	return func(o *options) {
		o.mysqlReadTimeout = d
	}
}

// WithMysqlWriteTimeout 设置 MySQL 单次 I/O 写超时，默认 0（不限制）；小于 0 返回校验错误
func WithMysqlWriteTimeout(d time.Duration) Option {
	return func(o *options) {
		o.mysqlWriteTimeout = d
	}
}

// WithMysqlDefaultStringSize 设置 string 类型字段的默认长度，默认 0（由 GORM MySQL 方言按字段决定类型）
func WithMysqlDefaultStringSize(size uint) Option {
	return func(o *options) {
		o.mysqlDefaultStringSize = size
	}
}

// WithMysqlDisableDatetimePrecision 禁用 datetime 精度（MySQL 5.6 之前不支持）
func WithMysqlDisableDatetimePrecision(disable bool) Option {
	return func(o *options) {
		o.mysqlDisableDatetimePrecision = disable
	}
}

// WithMysqlDontSupportRenameIndex 使用删除+重建方式重命名索引（MySQL 5.7 之前、MariaDB 不支持重命名索引）
func WithMysqlDontSupportRenameIndex(dont bool) Option {
	return func(o *options) {
		o.mysqlDontSupportRenameIndex = dont
	}
}

// WithMysqlDontSupportRenameColumn 使用 change 语法重命名列（MySQL 8 之前、MariaDB 不支持 rename column）
func WithMysqlDontSupportRenameColumn(dont bool) Option {
	return func(o *options) {
		o.mysqlDontSupportRenameColumn = dont
	}
}

// WithMysqlSkipInitializeWithVersion 跳过根据 MySQL 版本自动配置
func WithMysqlSkipInitializeWithVersion(skip bool) Option {
	return func(o *options) {
		o.mysqlSkipInitializeWithVersion = skip
	}
}

// --- PostgreSQL 专属 ---

// WithPostgresqlSSLMode 设置 SSL 模式，默认 disable
func WithPostgresqlSSLMode(sslMode string) Option {
	return func(o *options) {
		o.postgresqlSSLMode = sslMode
	}
}

// WithPostgresqlTimeZone 设置 PostgreSQL 时区，默认 Asia/Shanghai
func WithPostgresqlTimeZone(tz string) Option {
	return func(o *options) {
		o.postgresqlTimeZone = tz
	}
}

// WithPostgresqlPreferSimpleProtocol 禁用 Prepared Statement 缓存
func WithPostgresqlPreferSimpleProtocol(prefer bool) Option {
	return func(o *options) {
		o.postgresqlPreferSimpleProtocol = prefer
	}
}
