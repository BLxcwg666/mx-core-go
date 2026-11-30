package database

import (
	"fmt"

	"github.com/mx-space/core/internal/config"
	"github.com/mx-space/core/internal/models"
	"github.com/mx-space/core/internal/pkg/cluster"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// DB is the global database instance.
var DB *gorm.DB

// Connect opens a MySQL connection and optionally runs auto-migration.
func Connect(cfg *config.AppConfig, autoMigrate bool) (*gorm.DB, error) {
	db, err := openDB(cfg, resolveLogLevel(cfg))
	if err != nil {
		return nil, err
	}

	if autoMigrate {
		if err := migrate(db); err != nil {
			return nil, fmt.Errorf("migration failed: %w", err)
		}
	}

	DB = db
	return db, nil
}

// EnsureSchema applies database migration in a short-lived setup connection.
func EnsureSchema(cfg *config.AppConfig) error {
	db, err := openDB(cfg, resolveLogLevel(cfg))
	if err != nil {
		return err
	}

	sqlDB, err := db.DB()
	if err != nil {
		return fmt.Errorf("resolve sql db: %w", err)
	}
	defer sqlDB.Close()

	if err := migrate(db); err != nil {
		return fmt.Errorf("migration failed: %w", err)
	}
	return nil
}

func resolveLogLevel(cfg *config.AppConfig) logger.LogLevel {
	logLevel := logger.Silent
	if cfg.IsDev() {
		if cluster.ShouldLogDevDiagnostics() {
			logLevel = logger.Info
		} else {
			logLevel = logger.Silent
		}
	}
	return logLevel
}

func openDB(cfg *config.AppConfig, logLevel logger.LogLevel) (*gorm.DB, error) {
	db, err := gorm.Open(mysql.New(mysql.Config{
		DSN:               cfg.DSN,
		DefaultStringSize: 191,
	}), &gorm.Config{
		Logger: logger.Default.LogMode(logLevel),
	})
	if err != nil {
		return nil, fmt.Errorf("database connection failed: %w", err)
	}
	return db, nil
}

var schemaModels = []interface{}{
	&models.UserModel{},
	&models.UserSession{},
	&models.APIToken{},
	&models.OAuth2Token{},
	&models.AuthnModel{},
	&models.ReaderModel{},
	&models.CategoryModel{},
	&models.TopicModel{},
	&models.PostModel{},
	&models.NoteModel{},
	&models.PageModel{},
	&models.CommentModel{},
	&models.RecentlyModel{},
	&models.DraftModel{},
	&models.DraftHistoryModel{},
	&models.AISummaryModel{},
	&models.AIDeepReadingModel{},
	&models.AnalyzeModel{},
	&models.ActivityModel{},
	&models.SlugTrackerModel{},
	&models.FileReferenceModel{},
	&models.WebhookModel{},
	&models.WebhookEventModel{},
	&models.SnippetModel{},
	&models.ProjectModel{},
	&models.LinkModel{},
	&models.SayModel{},
	&models.SubscribeModel{},
	&models.MetaPresetModel{},
	&models.ServerlessStorageModel{},
	&models.OptionModel{},
}

// migrate runs GORM auto-migration for all models.
func migrate(db *gorm.DB) error {
	if err := db.AutoMigrate(schemaModels...); err != nil {
		return err
	}
	if err := dropSoftDelete(db); err != nil {
		return err
	}

	if db.Dialector.Name() == "mysql" {
		if err := db.Exec("ALTER TABLE `analyzes` MODIFY COLUMN `ua` LONGTEXT NULL").Error; err != nil {
			return err
		}
		if err := db.Exec("ALTER TABLE `posts` MODIFY COLUMN `images` LONGTEXT NULL").Error; err != nil {
			return err
		}
		if err := db.Exec("ALTER TABLE `notes` MODIFY COLUMN `images` LONGTEXT NULL").Error; err != nil {
			return err
		}
		if err := db.Exec("ALTER TABLE `pages` MODIFY COLUMN `images` LONGTEXT NULL").Error; err != nil {
			return err
		}
		if err := db.Exec("ALTER TABLE `activities` MODIFY COLUMN `payload` LONGTEXT NULL").Error; err != nil {
			return err
		}
		if err := db.Exec("ALTER TABLE `meta_presets` MODIFY COLUMN `options` LONGTEXT NULL").Error; err != nil {
			return err
		}
		if err := db.Exec("ALTER TABLE `meta_presets` MODIFY COLUMN `children` LONGTEXT NULL").Error; err != nil {
			return err
		}
	}

	if err := RepairData(db); err != nil {
		return err
	}
	return backfillUserLastSeen(db)
}

// backfillUserLastSeen seeds users.last_seen_* from session activity, so after upgrading the
// first "上次登录" shows real recent activity instead of the legacy password-login record.
func backfillUserLastSeen(db *gorm.DB) error {
	return db.Exec(`UPDATE users SET
		last_seen_ip = (SELECT COALESCE(NULLIF(s.last_seen_ip, ''), s.ip) FROM user_sessions s WHERE s.user_id = users.id ORDER BY s.updated_at DESC LIMIT 1),
		last_seen_at = (SELECT MAX(s.updated_at) FROM user_sessions s WHERE s.user_id = users.id)
		WHERE last_seen_at IS NULL`).Error
}

// dropSoftDelete removes the legacy deleted_at column. Rows that were soft-deleted are purged first,
// otherwise they would reappear once the column is gone.
func dropSoftDelete(db *gorm.DB) error {
	migrator := db.Migrator()
	for _, model := range schemaModels {
		if !migrator.HasColumn(model, "deleted_at") {
			continue
		}
		if err := db.Where("deleted_at IS NOT NULL").Delete(model).Error; err != nil {
			return err
		}
		if err := migrator.DropColumn(model, "deleted_at"); err != nil {
			return err
		}
	}
	return nil
}
