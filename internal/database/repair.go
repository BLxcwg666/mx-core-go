package database

import (
	"encoding/hex"
	"time"

	"gorm.io/gorm"
)

// RepairData fixes rows left behind by restores of original-core backups. It is idempotent: it runs
// on every migration and again after each restore.
func RepairData(db *gorm.DB) error {
	if err := repairBaseTimestamps(db); err != nil {
		return err
	}
	if err := dedupeSlugTrackers(db); err != nil {
		return err
	}
	return deleteOrphanSessions(db)
}

// repairBaseTimestamps fills NULL created_at/updated_at. Original-core documents often lack
// `created` (readers, slug trackers) or carry `modified: null`, and a NULL scanned into time.Time
// is serialized as 0001-01-01T00:00:00Z. updated_at = created_at is how GORM stores a row that was
// never edited, and models.NullableModified maps it back to `modified: null`.
func repairBaseTimestamps(db *gorm.DB) error {
	now := time.Now()
	for _, model := range schemaModels {
		stmt := &gorm.Statement{DB: db}
		if err := stmt.Parse(model); err != nil {
			return err
		}
		if stmt.Schema.LookUpField("created_at") == nil || stmt.Schema.LookUpField("updated_at") == nil {
			continue
		}
		table := stmt.Schema.Table

		var rows []struct {
			ID        string
			UpdatedAt *time.Time
		}
		if err := db.Table(table).Select("id, updated_at").Where("created_at IS NULL").Find(&rows).Error; err != nil {
			return err
		}
		for _, row := range rows {
			createdAt := now
			if t, ok := objectIDTime(row.ID); ok {
				createdAt = t
			} else if row.UpdatedAt != nil && !row.UpdatedAt.IsZero() {
				createdAt = *row.UpdatedAt
			}
			if err := db.Exec("UPDATE `"+table+"` SET created_at = ? WHERE id = ? AND created_at IS NULL", createdAt, row.ID).Error; err != nil {
				return err
			}
		}
		if err := db.Exec("UPDATE `" + table + "` SET updated_at = created_at WHERE updated_at IS NULL").Error; err != nil {
			return err
		}
	}
	return nil
}

// objectIDTime returns the creation time embedded in a MongoDB ObjectID (rows imported from the original core keep their _id).
func objectIDTime(id string) (time.Time, bool) {
	if len(id) != 24 {
		return time.Time{}, false
	}
	raw, err := hex.DecodeString(id)
	if err != nil {
		return time.Time{}, false
	}
	sec := int64(raw[0])<<24 | int64(raw[1])<<16 | int64(raw[2])<<8 | int64(raw[3])
	t := time.Unix(sec, 0)
	if t.Year() < 2009 || t.After(time.Now().Add(24*time.Hour)) {
		return time.Time{}, false
	}
	return t, true
}

// dedupeSlugTrackers keeps the newest row per (slug, type). The original core inserted a tracker on
// every save, so imported data repeats the same mapping many times; Track now upserts on (slug, type).
func dedupeSlugTrackers(db *gorm.DB) error {
	return db.Exec("DELETE s FROM `slug_trackers` s JOIN `slug_trackers` k " +
		"ON k.slug = s.slug AND k.type = s.type " +
		"AND (k.created_at > s.created_at OR (k.created_at = s.created_at AND k.id > s.id))").Error
}

// deleteOrphanSessions drops sessions whose user no longer exists. Restoring an original-core backup
// maps its reader `sessions` collection onto user_sessions, keyed by reader IDs instead of the owner.
func deleteOrphanSessions(db *gorm.DB) error {
	return db.Exec("DELETE FROM `user_sessions` WHERE NOT EXISTS (SELECT 1 FROM `users` u WHERE u.id = `user_sessions`.user_id)").Error
}
