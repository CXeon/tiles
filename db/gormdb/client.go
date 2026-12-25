package gormdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/glebarez/sqlite"
	gosqlmysql "github.com/go-sql-driver/mysql"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	gormlib "gorm.io/gorm"
)

const (
	DriverMySQL      = "mysql"
	DriverPostgreSQL = "postgresql"
	DriverSQLite     = "sqlite"
)

// ErrInvalidClient 在对 nil 或未初始化的 Client 调用 Pool / Ping 时返回。
var ErrInvalidClient = errors.New("gormdb: client is nil or uninitialized")

// Config 是数据库连接的基础配置
type Config struct {
	// Driver 指定数据库类型："mysql" | "postgresql" | "sqlite"
	Driver string `mapstructure:"driver" yaml:"driver" json:"driver"`
	// Host 数据库主机地址（IPv4 或主机名，SQLite 不需要）
	Host string `mapstructure:"host" yaml:"host" json:"host"`
	// Port 数据库端口（1-65535，SQLite 不需要）
	Port int `mapstructure:"port" yaml:"port" json:"port"`
	// Username 数据库用户名（SQLite 不需要）
	Username string `mapstructure:"username" yaml:"username" json:"username"`
	// Password 数据库密码（SQLite 不需要）
	Password string `mapstructure:"password" yaml:"password" json:"password"`
	// Database 数据库名称；SQLite 时为文件路径，如 "app.db" 或 ":memory:"
	Database string `mapstructure:"database" yaml:"database" json:"database"`
}

// Client 是基于 GORM 的数据库客户端
type Client struct {
	db *gormlib.DB
}

// New 根据 Config 和可选 Option 创建数据库客户端
func New(cfg Config, opts ...Option) (*Client, error) {
	o := defaultOptions()
	for _, opt := range opts {
		if opt != nil {
			opt(o)
		}
	}

	if err := validateConfigAndOptions(cfg, o); err != nil {
		return nil, err
	}

	gormCfg := &gormlib.Config{}
	for _, fn := range o.gormConfigFns {
		if fn != nil {
			fn(gormCfg)
		}
	}
	if o.gormLogger != nil {
		gormCfg.Logger = o.gormLogger
	}

	var (
		db  *gormlib.DB
		err error
	)

	switch cfg.Driver {
	case DriverMySQL:
		db, err = openMySQL(cfg, o, gormCfg)
	case DriverPostgreSQL:
		db, err = openPostgreSQL(cfg, o, gormCfg)
	case DriverSQLite:
		db, err = openSQLite(cfg, gormCfg)
	default:
		return nil, fmt.Errorf(
			"unsupported driver: %q (supported: %s, %s, %s)",
			cfg.Driver, DriverMySQL, DriverPostgreSQL, DriverSQLite,
		)
	}

	if err != nil {
		closeGormDB(db)
		return nil, err
	}

	poolCfg := resolvePoolConfig(cfg.Driver, o)
	if err = applyPoolOptions(db, poolCfg); err != nil {
		closeGormDB(db)
		return nil, err
	}

	for _, p := range o.gormPlugins {
		if p == nil {
			continue
		}
		if err = db.Use(p); err != nil {
			closeGormDB(db)
			return nil, fmt.Errorf("register gorm plugin %s: %w", p.Name(), err)
		}
	}

	return &Client{db: db}, nil
}

// GetDB 返回底层 *gorm.DB，用于执行 ORM 操作；若 Client 为 nil 则返回 nil
func (c *Client) GetDB() *gormlib.DB {
	if c == nil {
		return nil
	}
	return c.db
}

// Pool 返回底层 *sql.DB，用于配置或直接使用连接池
func (c *Client) Pool() (*sql.DB, error) {
	if c == nil || c.db == nil {
		return nil, ErrInvalidClient
	}
	return c.db.DB()
}

// Ping 检查底层数据库连接是否可用；ctx 为 nil 时默认使用 context.Background()
func (c *Client) Ping(ctx context.Context) error {
	if c == nil || c.db == nil {
		return ErrInvalidClient
	}
	if ctx == nil {
		ctx = context.Background()
	}
	sqlDB, err := c.db.DB()
	if err != nil {
		return err
	}
	return sqlDB.PingContext(ctx)
}

// Close 关闭数据库连接，释放连接池全部资源；对 nil 或未初始化 Client 安全幂等
func (c *Client) Close() error {
	if c == nil || c.db == nil {
		return nil
	}
	sqlDB, err := c.db.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

func openMySQL(cfg Config, o *options, gormCfg *gormlib.Config) (*gormlib.DB, error) {
	dsnCfg, err := buildMySQLConfig(cfg, o)
	if err != nil {
		return nil, err
	}

	connector, err := gosqlmysql.NewConnector(dsnCfg)
	if err != nil {
		return nil, fmt.Errorf("create mysql connector: %w", err)
	}
	sqlDB := sql.OpenDB(connector)

	db, err := gormlib.Open(mysql.New(mysql.Config{
		Conn:                      sqlDB,
		DSNConfig:                 dsnCfg,
		DefaultStringSize:         o.mysqlDefaultStringSize,
		DisableDatetimePrecision:  o.mysqlDisableDatetimePrecision,
		DontSupportRenameIndex:    o.mysqlDontSupportRenameIndex,
		DontSupportRenameColumn:   o.mysqlDontSupportRenameColumn,
		SkipInitializeWithVersion: o.mysqlSkipInitializeWithVersion,
	}), gormCfg)
	if err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	return db, nil
}

func openPostgreSQL(cfg Config, o *options, gormCfg *gormlib.Config) (*gormlib.DB, error) {
	dsn, err := buildPostgreSQLDSN(cfg, o)
	if err != nil {
		return nil, err
	}
	return gormlib.Open(postgres.New(postgres.Config{
		DSN:                  dsn,
		PreferSimpleProtocol: o.postgresqlPreferSimpleProtocol,
	}), gormCfg)
}

func openSQLite(cfg Config, gormCfg *gormlib.Config) (*gormlib.DB, error) {
	return gormlib.Open(sqlite.Open(cfg.Database), gormCfg)
}

func applyPoolOptions(db *gormlib.DB, cfg poolConfig) error {
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	sqlDB.SetMaxIdleConns(cfg.maxIdleConns)
	sqlDB.SetMaxOpenConns(cfg.maxOpenConns)
	sqlDB.SetConnMaxLifetime(cfg.connMaxLifetime)
	sqlDB.SetConnMaxIdleTime(cfg.connMaxIdleTime)
	return nil
}

func closeGormDB(db *gormlib.DB) {
	if db == nil {
		return
	}
	if sqlDB, err := db.DB(); err == nil && sqlDB != nil {
		_ = sqlDB.Close()
	}
}
