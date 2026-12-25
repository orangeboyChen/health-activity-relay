package relay

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/orangeboyChen/health-activity-relay/internal/mcpoauth"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

type relayStateRow struct {
	ID        int32      `gorm:"primaryKey;autoIncrement:false"`
	UpdatedAt *time.Time `gorm:"type:timestamptz;autoUpdateTime:false"`
}

func (relayStateRow) TableName() string { return "relay_state" }

type relayActivityRow struct {
	ID           string    `gorm:"type:text;primaryKey;index:relay_activity_timeline,priority:2;index:relay_activity_status_timeline,priority:3;index:relay_activity_kind_status_timeline,priority:4"`
	Data         []byte    `gorm:"type:jsonb;not null"`
	Started      time.Time `gorm:"type:timestamptz;not null;index:relay_activity_timeline,priority:1,sort:desc;index:relay_activity_status_timeline,priority:2,sort:desc;index:relay_activity_kind_status_timeline,priority:3,sort:desc"`
	Kind         string    `gorm:"type:text;not null;index:relay_activity_kind_status_timeline,priority:1"`
	RaceName     string    `gorm:"type:text;not null;default:''"`
	RaceURL      string    `gorm:"type:text;not null;default:''"`
	KindOverride string    `gorm:"type:text;not null;default:''"`
	Distance     float64   `gorm:"type:double precision;not null"`
	Minutes      float64   `gorm:"type:double precision;not null"`
	// Keep the existing column names for upgrades from running-only measurements.
	MeasuredDistanceKM      float64 `gorm:"column:run_distance;type:double precision;not null"`
	MeasuredDurationSeconds float64 `gorm:"column:run_seconds;type:double precision;not null"`
	Hidden                  bool    `gorm:"not null;default:false"`
	Deleted                 bool    `gorm:"not null;default:false;index:relay_activity_status_timeline,priority:1;index:relay_activity_kind_status_timeline,priority:2"`
}

func (relayActivityRow) TableName() string { return "relay_activities" }

type uniqueActivityStart struct {
	Started time.Time `gorm:"uniqueIndex:relay_activity_unique_start"`
}

func (uniqueActivityStart) TableName() string { return "relay_activities" }

type relayOriginalRow struct {
	ID   string `gorm:"type:text;primaryKey"`
	Key  string `gorm:"column:object_key;type:text;not null"`
	Name string `gorm:"type:text;not null"`
	Type string `gorm:"type:text;not null"`
}

func (relayOriginalRow) TableName() string { return "relay_originals" }

// relayOriginalReplay keeps a checksum after an unreferenced upload is removed.
type relayOriginalReplay struct {
	ID string `gorm:"type:text;primaryKey"`
}

func (relayOriginalReplay) TableName() string { return "relay_original_replays" }

type relaySourceRow struct {
	Source     string           `gorm:"type:text;primaryKey;index:relay_source_activity,priority:2;index:relay_source_filter,priority:1"`
	SourceID   string           `gorm:"type:text;primaryKey;index:relay_source_activity,priority:3"`
	ActivityID string           `gorm:"type:text;not null;index:relay_source_activity,priority:1;index:relay_source_filter,priority:2"`
	OriginalID string           `gorm:"type:text;not null;index"`
	Activity   relayActivityRow `gorm:"foreignKey:ActivityID;references:ID;constraint:relay_sources_activity_id_fkey,OnDelete:NO ACTION"`
	Original   relayOriginalRow `gorm:"foreignKey:OriginalID;references:ID;constraint:relay_sources_original_id_fkey,OnDelete:NO ACTION"`
}

func (relaySourceRow) TableName() string { return "relay_sources" }

type relayPasskeyRow struct {
	ID         []byte `gorm:"type:bytea;primaryKey"`
	Credential []byte `gorm:"type:jsonb;not null"`
}

func (relayPasskeyRow) TableName() string { return "relay_passkeys" }

const relayStateID = 1

func openPostgres(ctx context.Context, dsn string) (*gorm.DB, func(), error) {
	return openPostgresWithNativeOAuth(ctx, dsn, true)
}

func openPostgresWithNativeOAuth(ctx context.Context, dsn string, nativeOAuth bool) (*gorm.DB, func(), error) {
	config, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, nil, errors.New("invalid PostgreSQL connection string in DATABASE_URL")
	}
	pool := stdlib.OpenDB(*config)
	pool.SetMaxOpenConns(10)
	pool.SetConnMaxLifetime(30 * time.Minute)
	closeDB := func() { _ = pool.Close() }

	db, err := gorm.Open(postgres.New(postgres.Config{Conn: pool}), &gorm.Config{
		DisableAutomaticPing: true,
		Logger:               logger.Default.LogMode(logger.Silent),
	})
	if err == nil {
		err = pool.PingContext(ctx)
	}
	if err != nil {
		closeDB()
		return nil, nil, fmt.Errorf("connect to the provisioned PostgreSQL database: %w", err)
	}
	if err := migratePostgres(ctx, db, nativeOAuth); err != nil {
		closeDB()
		return nil, nil, fmt.Errorf("migrate PostgreSQL: %w", err)
	}
	return db, closeDB, nil
}

func lockRelayState(tx *gorm.DB) error {
	return tx.Select("id").Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).
		Take(&relayStateRow{}, relayStateID).Error
}

func migratePostgres(ctx context.Context, db *gorm.DB, nativeOAuth bool) error {
	db = db.WithContext(ctx)
	migrator := db.Migrator()
	if !migrator.HasTable(&relayStateRow{}) {
		// A concurrent startup may create the table between the lookup and creation.
		if err := migrator.CreateTable(&relayStateRow{}); err != nil && !migrator.HasTable(&relayStateRow{}) {
			return err
		}
	}
	if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&relayStateRow{ID: relayStateID}).Error; err != nil {
		return err
	}
	return db.Transaction(func(tx *gorm.DB) error {
		if err := lockRelayState(tx); err != nil {
			return err
		}
		models := []any{&relayStateRow{}, &relayActivityRow{}, &relayOriginalRow{}, &relaySourceRow{}, &relayPasskeyRow{}, &relayImportJob{}, &relayArchiveDeletion{}, &relayOriginalReplay{}, &relayBlogDeployRequest{}, &workoutSubscription{}, &workoutDelivery{}}
		if nativeOAuth {
			models = append(models, &mcpoauth.Grant{})
		}
		if err := tx.AutoMigrate(models...); err != nil {
			return err
		}
		if tx.Migrator().HasIndex(&relayActivityRow{}, "relay_activity_started") {
			if err := tx.Migrator().DropIndex(&relayActivityRow{}, "relay_activity_started"); err != nil {
				return err
			}
		}
		return migrateUniqueStarts(tx)
	})
}

func migrateUniqueStarts(tx *gorm.DB) error {
	const index = "relay_activity_unique_start"
	if tx.Migrator().HasIndex(&uniqueActivityStart{}, index) {
		return nil
	}
	var rows []relayActivityRow
	if err := tx.Select("id", "started").Order(clause.OrderBy{Columns: []clause.OrderByColumn{
		{Column: clause.Column{Name: "started"}},
		{Column: clause.Column{Name: "deleted"}},
		{Column: clause.Column{Name: "hidden"}},
		{Column: clause.Column{Name: "id"}},
	}}).Find(&rows).Error; err != nil {
		return err
	}
	var first relayActivityRow
	changed := false
	for _, row := range rows {
		if !first.Started.Equal(row.Started) {
			first = row
			continue
		}
		if err := tx.Model(&relaySourceRow{}).Where(&relaySourceRow{ActivityID: row.ID}).
			Update("activity_id", first.ID).Error; err != nil {
			return err
		}
		if err := tx.Delete(&relayActivityRow{ID: row.ID}).Error; err != nil {
			return err
		}
		changed = true
	}
	if changed {
		if err := tx.Model(&relayStateRow{ID: relayStateID}).Update("updated_at", time.Now().UTC()).Error; err != nil {
			return err
		}
	}
	return tx.Migrator().CreateIndex(&uniqueActivityStart{}, index)
}
