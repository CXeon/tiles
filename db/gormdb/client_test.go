package gormdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/go-viper/mapstructure/v2"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	gormlib "gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
	"gorm.io/gorm/schema"
	otelpg "gorm.io/plugin/opentelemetry/tracing"
)

type failingPlugin struct {
	name      string
	initErr   error
	seenSQLDB *sql.DB
}

func (p *failingPlugin) Name() string { return p.name }
func (p *failingPlugin) Initialize(db *gormlib.DB) error {
	p.seenSQLDB, _ = db.DB()
	return p.initErr
}

type noopGormLogger struct{ gormlogger.Interface }

func TestNew_WithGormPlugins_Registers(t *testing.T) {
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithBatcher(exp),
	)
	defer tp.Shutdown(context.Background())

	prevTP := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	defer func() { otel.SetTracerProvider(prevTP) }()

	c, err := New(Config{Driver: DriverSQLite, Database: ":memory:"},
		WithGormPlugins(otelpg.NewPlugin(otelpg.WithoutQueryVariables())),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Close()

	type row struct{ ID int }
	if err := c.GetDB().AutoMigrate(&row{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := c.GetDB().Create(&row{ID: 1}).Error; err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := c.GetDB().First(&row{}, 1).Error; err != nil {
		t.Fatalf("first: %v", err)
	}

	_ = tp.ForceFlush(context.Background())
	if len(exp.GetSpans()) == 0 {
		t.Fatal("expected gorm tracing spans, got none")
	}
}

func TestNew_SQLiteMemory_DefaultPoolAndConcurrency(t *testing.T) {
	dsns := []string{
		":memory:",
		":memory:?_pragma=foreign_keys(1)",
		"file::memory:",
		"file:test_concurrency?mode=memory&cache=shared",
	}
	for _, dsn := range dsns {
		t.Run(dsn, func(t *testing.T) {
			c, err := New(Config{Driver: DriverSQLite, Database: dsn})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			defer c.Close()

			pool, err := c.Pool()
			if err != nil {
				t.Fatalf("Pool: %v", err)
			}
			if got := pool.Stats().MaxOpenConnections; got != 1 {
				t.Fatalf("MaxOpenConnections = %d, want 1", got)
			}

			type item struct {
				ID   int `gorm:"primaryKey"`
				Name string
			}
			if err := c.GetDB().AutoMigrate(&item{}); err != nil {
				t.Fatalf("AutoMigrate: %v", err)
			}

			const workers = 16
			var wg sync.WaitGroup
			errCh := make(chan error, workers)
			for i := 1; i <= workers; i++ {
				wg.Add(1)
				go func(id int) {
					defer wg.Done()
					errCh <- c.GetDB().Transaction(func(tx *gormlib.DB) error {
						if err := tx.Create(&item{ID: id, Name: fmt.Sprintf("n-%d", id)}).Error; err != nil {
							return err
						}
						var got item
						return tx.First(&got, id).Error
					})
				}(i)
			}
			wg.Wait()
			close(errCh)
			for err := range errCh {
				if err != nil {
					t.Fatalf("concurrent tx failed: %v", err)
				}
			}

			var count int64
			if err := c.GetDB().Model(&item{}).Count(&count).Error; err != nil {
				t.Fatalf("Count: %v", err)
			}
			if count != workers {
				t.Fatalf("count = %d, want %d", count, workers)
			}
		})
	}
}

func TestNew_SQLiteFile_DefaultPoolAndOverrides(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "app.db")

	c1, err := New(Config{Driver: DriverSQLite, Database: dbPath})
	if err != nil {
		t.Fatalf("New default: %v", err)
	}
	defer c1.Close()
	if p, _ := c1.Pool(); p.Stats().MaxOpenConnections != 1 {
		t.Fatalf("default MaxOpenConnections = %d, want 1", p.Stats().MaxOpenConnections)
	}

	c2, err := New(Config{Driver: DriverSQLite, Database: dbPath}, WithMaxOpenConns(4))
	if err != nil {
		t.Fatalf("New override 4: %v", err)
	}
	defer c2.Close()
	if p, _ := c2.Pool(); p.Stats().MaxOpenConnections != 4 {
		t.Fatalf("override MaxOpenConnections = %d, want 4", p.Stats().MaxOpenConnections)
	}

	c3, err := New(Config{Driver: DriverSQLite, Database: dbPath}, WithMaxOpenConns(0))
	if err != nil {
		t.Fatalf("New override 0: %v", err)
	}
	defer c3.Close()
	if p, _ := c3.Pool(); p.Stats().MaxOpenConnections != 0 {
		t.Fatalf("override 0 MaxOpenConnections = %d, want 0", p.Stats().MaxOpenConnections)
	}
}

func TestNew_WithGormConfig_AndLoggerPrecedence(t *testing.T) {
	customLogger := &noopGormLogger{Interface: gormlogger.Default.LogMode(gormlogger.Silent)}
	overwriteCfg := WithGormConfig(func(c *gormlib.Config) {
		*c = gormlib.Config{
			TranslateError:         true,
			SkipDefaultTransaction: true,
			NamingStrategy:         schema.NamingStrategy{TablePrefix: "t_"},
		}
	})

	// Both option orders must let WithGormLogger win while preserving WithGormConfig fields
	for _, opts := range [][]Option{
		{WithGormLogger(customLogger), overwriteCfg},
		{overwriteCfg, WithGormLogger(customLogger)},
	} {
		c, err := New(Config{Driver: DriverSQLite, Database: ":memory:"}, opts...)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		db := c.GetDB()
		if db.Logger != customLogger {
			t.Fatal("expected WithGormLogger to take precedence over WithGormConfig")
		}
		if !db.TranslateError || !db.SkipDefaultTransaction {
			t.Fatal("expected WithGormConfig flags to be applied")
		}
		if got := db.NamingStrategy.TableName("users"); got != "t_users" {
			t.Fatalf("TableName = %q, want t_users", got)
		}
		_ = c.Close()
	}

	// Without WithGormLogger, Logger set inside WithGormConfig is retained;
	// multiple WithGormConfig callbacks execute in registration order.
	c, err := New(Config{Driver: DriverSQLite, Database: ":memory:"},
		WithGormConfig(func(cfg *gormlib.Config) {
			cfg.Logger = customLogger
			cfg.NamingStrategy = schema.NamingStrategy{TablePrefix: "first_"}
		}),
		WithGormConfig(func(cfg *gormlib.Config) {
			cfg.NamingStrategy = schema.NamingStrategy{TablePrefix: "second_"}
			cfg.TranslateError = true
		}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Close()
	if c.GetDB().Logger != customLogger {
		t.Fatal("expected logger from WithGormConfig to be retained when WithGormLogger is absent")
	}
	if !c.GetDB().TranslateError {
		t.Fatal("expected second WithGormConfig callback to enable TranslateError")
	}
	if got := c.GetDB().NamingStrategy.TableName("users"); got != "second_users" {
		t.Fatalf("TableName = %q, want second_users (in-order override)", got)
	}
}

func TestNew_PluginFailure_ClosesUnderlyingSQLDB(t *testing.T) {
	boom := errors.New("boom")
	fp := &failingPlugin{name: "fail-plugin", initErr: boom}
	c, err := New(Config{Driver: DriverSQLite, Database: ":memory:"}, WithGormPlugins(fp))
	if !errors.Is(err, boom) || c != nil {
		t.Fatalf("New = (%v, %v), want (nil, wrapped boom)", c, err)
	}
	if fp.seenSQLDB == nil {
		t.Fatal("expected plugin Initialize to observe underlying sql.DB")
	}
	if err := fp.seenSQLDB.Ping(); err == nil {
		t.Fatal("expected underlying sql.DB to be closed after plugin failure")
	}

	// Duplicate plugin registration must also fail and close sql.DB
	p1 := &failingPlugin{name: "dup"}
	p2 := &failingPlugin{name: "dup"}
	c2, err := New(Config{Driver: DriverSQLite, Database: ":memory:"}, WithGormPlugins(p1, p2))
	if !errors.Is(err, gormlib.ErrRegistered) || c2 != nil {
		t.Fatalf("duplicate plugin New = (%v, %v), want ErrRegistered", c2, err)
	}
	if err := p1.seenSQLDB.Ping(); err == nil {
		t.Fatal("expected underlying sql.DB to be closed after duplicate plugin error")
	}
}

func TestNew_NilOptionsAndPlugins_Safe(t *testing.T) {
	c, err := New(Config{Driver: DriverSQLite, Database: ":memory:"},
		nil,
		WithGormConfig(nil),
		WithGormPlugins(nil),
	)
	if err != nil {
		t.Fatalf("New with nil options/plugins: %v", err)
	}
	_ = c.Close()
}

func TestClient_NilAndZeroValue_Safe(t *testing.T) {
	var nilClient *Client
	for _, c := range []*Client{nilClient, &Client{}} {
		if c.GetDB() != nil {
			t.Fatal("expected GetDB() == nil")
		}
		if _, err := c.Pool(); !errors.Is(err, ErrInvalidClient) {
			t.Fatalf("Pool err = %v, want ErrInvalidClient", err)
		}
		if err := c.Ping(context.Background()); !errors.Is(err, ErrInvalidClient) {
			t.Fatalf("Ping err = %v, want ErrInvalidClient", err)
		}
		if err := c.Close(); err != nil {
			t.Fatalf("Close err = %v, want nil", err)
		}
	}
}

func TestClient_PingAndClose(t *testing.T) {
	c, err := New(Config{Driver: DriverSQLite, Database: ":memory:"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := c.Ping(nil); err != nil {
		t.Fatalf("Ping(nil): %v", err)
	}
	if err := c.Ping(context.Background()); err != nil {
		t.Fatalf("Ping(Background): %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Ping(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Ping(canceled) = %v, want context.Canceled", err)
	}

	if err := c.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if err := c.Ping(context.Background()); err == nil {
		t.Fatal("expected Ping after Close to return error")
	}
}

func TestNew_InvalidConfigsFastFail(t *testing.T) {
	if _, err := New(Config{Driver: "unknown"}); err == nil {
		t.Fatal("expected unsupported driver error")
	}
	if _, err := New(Config{Driver: DriverSQLite}); err == nil {
		t.Fatal("expected sqlite empty database error")
	}
	if _, err := New(
		Config{Driver: DriverMySQL, Host: "127.0.0.1", Port: 3306, Database: "app"},
		WithLoc("Invalid/Zone"),
	); err == nil {
		t.Fatal("expected invalid mysql loc error")
	}
	if _, err := New(
		Config{Driver: DriverPostgreSQL, Host: "127.0.0.1", Port: 5432, Database: "app"},
		WithPostgresqlTimeZone("Invalid/Zone"),
	); err == nil {
		t.Fatal("expected invalid postgresql timezone error")
	}
}

func TestConfig_UnmarshalTags(t *testing.T) {
	raw := `{"driver":"mysql","host":"10.0.0.1","port":3306,"username":"u","password":"p'\\@","database":"db"}`
	var fromJSON Config
	if err := json.Unmarshal([]byte(raw), &fromJSON); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	want := Config{Driver: "mysql", Host: "10.0.0.1", Port: 3306, Username: "u", Password: `p'\@`, Database: "db"}
	if fromJSON != want {
		t.Fatalf("fromJSON = %+v, want %+v", fromJSON, want)
	}

	input := map[string]any{
		"driver":   "postgresql",
		"host":     "10.0.0.2",
		"port":     5432,
		"username": "pg",
		"password": "secret",
		"database": "app",
	}
	var fromMS Config
	if err := mapstructure.Decode(input, &fromMS); err != nil {
		t.Fatalf("mapstructure.Decode: %v", err)
	}
	wantMS := Config{Driver: "postgresql", Host: "10.0.0.2", Port: 5432, Username: "pg", Password: "secret", Database: "app"}
	if fromMS != wantMS {
		t.Fatalf("fromMS = %+v, want %+v", fromMS, wantMS)
	}
}
