package relay

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type relayStateRow struct {
	ID        int32      `gorm:"primaryKey;autoIncrement:false;check:relay_state_id_check,id = 1"`
	UpdatedAt *time.Time `gorm:"type:timestamptz;autoUpdateTime:false"`
}

func (relayStateRow) TableName() string { return "relay_state" }

type relayActivityRow struct {
	ID          string    `gorm:"type:text;primaryKey"`
	Data        []byte    `gorm:"type:jsonb;not null"`
	Started     time.Time `gorm:"type:timestamptz;not null;index:relay_activity_started"`
	Kind        string    `gorm:"type:text;not null"`
	Distance    float64   `gorm:"type:double precision;not null"`
	Minutes     float64   `gorm:"type:double precision;not null"`
	RunDistance float64   `gorm:"type:double precision;not null"`
	RunSeconds  float64   `gorm:"type:double precision;not null"`
	Deleted     bool      `gorm:"not null;default:false"`
}

func (relayActivityRow) TableName() string { return "relay_activities" }

type relayOriginalRow struct {
	ID        string `gorm:"type:text;primaryKey"`
	ObjectKey string `gorm:"type:text;not null"`
	Name      string `gorm:"type:text;not null"`
	Type      string `gorm:"type:text;not null"`
}

func (relayOriginalRow) TableName() string { return "relay_originals" }

type relaySourceRow struct {
	Source     string           `gorm:"type:text;primaryKey"`
	SourceID   string           `gorm:"type:text;primaryKey"`
	ActivityID string           `gorm:"type:text;not null"`
	OriginalID string           `gorm:"type:text;not null"`
	Activity   relayActivityRow `gorm:"foreignKey:ActivityID;references:ID;constraint:relay_sources_activity_id_fkey,OnDelete:NO ACTION"`
	Original   relayOriginalRow `gorm:"foreignKey:OriginalID;references:ID;constraint:relay_sources_original_id_fkey,OnDelete:NO ACTION"`
}

func (relaySourceRow) TableName() string { return "relay_sources" }

type relayPasskeyRow struct {
	ID         []byte `gorm:"type:bytea;primaryKey"`
	Credential []byte `gorm:"type:jsonb;not null"`
}

func (relayPasskeyRow) TableName() string { return "relay_passkeys" }

// relayDatabaseLock identifies relay initialization on a PostgreSQL server.
const relayDatabaseLock int64 = 0x484152454c4159

func openPostgres(ctx context.Context, dsn string) (*sql.DB, error) {
	config, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, errors.New("invalid PostgreSQL connection string in DATABASE_URL")
	}
	db := stdlib.OpenDB(*config)
	db.SetMaxOpenConns(10)
	db.SetConnMaxLifetime(30 * time.Minute)

	if err = db.PingContext(ctx); err != nil {
		var postgresErr *pgconn.PgError
		// 3D000 is invalid_catalog_name, returned when the target database is absent.
		if errors.As(err, &postgresErr) && postgresErr.Code == "3D000" && config.Database != "" && config.Database != "postgres" {
			err = createPostgresDatabase(ctx, config)
		}
	}
	if err == nil {
		err = migratePostgres(ctx, db)
	}
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("initialize PostgreSQL: %w", err)
	}
	return db, nil
}

func createPostgresDatabase(ctx context.Context, config *pgx.ConnConfig) error {
	maintenance := config.Copy()
	maintenance.Database = "postgres"
	conn, err := pgx.ConnectConfig(ctx, maintenance)
	if err != nil {
		return fmt.Errorf("connect to the PostgreSQL maintenance database: %w", err)
	}
	defer conn.Close(ctx)

	// CREATE DATABASE must run outside a transaction, on the session holding the lock.
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", relayDatabaseLock); err != nil {
		return err
	}
	var exists bool
	if err := conn.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname=$1)", config.Database).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return nil
	}
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{config.Database}.Sanitize()); err != nil {
		return fmt.Errorf("create database %q: %w", config.Database, err)
	}
	return nil
}

func migratePostgres(ctx context.Context, db *sql.DB) error {
	orm, err := gorm.Open(postgres.New(postgres.Config{Conn: db}), &gorm.Config{DisableAutomaticPing: true})
	if err != nil {
		return err
	}
	return orm.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_advisory_xact_lock(?)", relayDatabaseLock).Error; err != nil {
			return err
		}
		if err := tx.AutoMigrate(&relayStateRow{}, &relayActivityRow{}, &relayOriginalRow{}, &relaySourceRow{}, &relayPasskeyRow{}); err != nil {
			return err
		}
		return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&relayStateRow{ID: 1}).Error
	})
}
