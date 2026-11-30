package session

import (
	"strings"
	"time"

	"github.com/mx-space/core/internal/models"
	jwtpkg "github.com/mx-space/core/internal/pkg/jwt"
	"gorm.io/gorm"
)

const (
	DefaultTTL = 30 * 24 * time.Hour

	// touchInterval throttles last-seen writes; an IP change is always written immediately.
	touchInterval = time.Minute
	// visitGap is how long the owner must be idle before the next activity counts as a new visit.
	visitGap = 30 * time.Minute
)

// Issue creates a DB session for a fresh login and signs a JWT bound to that session.
func Issue(db *gorm.DB, userID, ip, ua string, ttl time.Duration) (string, *models.UserSession, error) {
	return issue(db, userID, ip, ua, ttl, nil, true)
}

// Rotate replaces prevSessionID with a fresh session that keeps the original login time and IP,
// so a token refresh is not shown as a new login.
func Rotate(db *gorm.DB, userID, prevSessionID, ip, ua string, ttl time.Duration) (string, *models.UserSession, error) {
	var prev *models.UserSession
	if id := strings.TrimSpace(prevSessionID); id != "" {
		var s models.UserSession
		if err := db.Select("id, created_at, ip").Where("id = ? AND user_id = ?", id, userID).Take(&s).Error; err == nil {
			prev = &s
		}
	}
	return issue(db, userID, ip, ua, ttl, prev, false)
}

func issue(db *gorm.DB, userID, ip, ua string, ttl time.Duration, prev *models.UserSession, login bool) (string, *models.UserSession, error) {
	if ttl <= 0 {
		ttl = DefaultTTL
	}

	now := time.Now()
	ip = strings.TrimSpace(ip)
	s := &models.UserSession{
		UserID:     userID,
		IP:         ip,
		LastSeenIP: ip,
		UA:         strings.TrimSpace(ua),
		ExpiresAt:  now.Add(ttl),
	}
	if prev != nil {
		s.CreatedAt = prev.CreatedAt
		if prev.IP != "" {
			s.IP = prev.IP
		}
	}
	if err := db.Create(s).Error; err != nil {
		return "", nil, err
	}

	token, err := jwtpkg.SignWithOptions(userID, ttl, jwtpkg.SignOptions{
		SessionID: s.ID,
		IP:        ip,
		UA:        s.UA,
	})
	if err != nil {
		_ = db.Delete(s).Error
		return "", nil, err
	}
	recordActivity(db, userID, ip, now, login)
	return token, s, nil
}

func IsActive(db *gorm.DB, userID, sessionID string) (bool, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		// Legacy token without sid.
		return true, nil
	}

	var count int64
	err := db.Model(&models.UserSession{}).
		Where("id = ? AND user_id = ? AND revoked_at IS NULL AND expires_at > ?", sessionID, userID, time.Now()).
		Count(&count).Error
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// Touch records activity on a session: updated_at is its last-seen time and last_seen_ip its last-seen IP.
func Touch(db *gorm.DB, userID, sessionID, ip string) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return
	}
	ip = strings.TrimSpace(ip)
	now := time.Now()
	res := db.Model(&models.UserSession{}).
		Where("id = ? AND user_id = ? AND revoked_at IS NULL AND expires_at > ?", sessionID, userID, now).
		Where("(updated_at < ? OR last_seen_ip IS NULL OR last_seen_ip <> ?)", now.Add(-touchInterval), ip).
		Updates(map[string]interface{}{"updated_at": now, "last_seen_ip": ip})
	if res.Error == nil && res.RowsAffected > 0 {
		recordActivity(db, userID, ip, now, false)
	}
}

// recordActivity keeps users.last_seen_* as the current visit and, when a new visit starts,
// rolls the finished one into users.last_login_*, which is what the admin shows as "上次登录".
// A new visit is an explicit login or any activity after visitGap of idleness; without the
// idle rule, a 30-day session would leave that value stuck at the original login.
func recordActivity(db *gorm.DB, userID, ip string, now time.Time, login bool) {
	rollBefore := now.Add(-visitGap)
	if login {
		rollBefore = now
	}
	// MySQL evaluates single-table UPDATE assignments left to right, so last_login_* must be
	// assigned from last_seen_* before last_seen_* is overwritten. Do not reorder.
	res := db.Exec(
		"UPDATE users SET last_login_time = last_seen_at, last_login_ip = last_seen_ip, last_seen_at = ?, last_seen_ip = ? "+
			"WHERE id = ? AND last_seen_at IS NOT NULL AND last_seen_at < ?",
		now, ip, userID, rollBefore,
	)
	if res.Error != nil || res.RowsAffected > 0 {
		return
	}
	_ = db.Exec(
		"UPDATE users SET last_seen_at = ?, last_seen_ip = ? "+
			"WHERE id = ? AND (last_seen_at IS NULL OR last_seen_at < ? OR last_seen_ip IS NULL OR last_seen_ip <> ?)",
		now, ip, userID, now.Add(-touchInterval), ip,
	).Error
}

func ListActive(db *gorm.DB, userID string) ([]models.UserSession, error) {
	var sessions []models.UserSession
	err := db.Where("user_id = ? AND revoked_at IS NULL AND expires_at > ?", userID, time.Now()).
		Order("updated_at DESC, created_at DESC").
		Find(&sessions).Error
	return sessions, err
}

func Revoke(db *gorm.DB, userID, sessionID string) error {
	now := time.Now()
	res := db.Model(&models.UserSession{}).
		Where("id = ? AND user_id = ? AND revoked_at IS NULL", sessionID, userID).
		UpdateColumn("revoked_at", &now)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

func RevokeAfter(db *gorm.DB, userID, sessionID string, delay time.Duration) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return
	}
	if delay <= 0 {
		_ = Revoke(db, userID, sessionID)
		return
	}
	time.AfterFunc(delay, func() {
		_ = Revoke(db, userID, sessionID)
	})
}

func RevokeAllExcept(db *gorm.DB, userID, keepSessionID string) error {
	now := time.Now()
	query := db.Model(&models.UserSession{}).
		Where("user_id = ? AND revoked_at IS NULL", userID)
	if strings.TrimSpace(keepSessionID) != "" {
		query = query.Where("id <> ?", keepSessionID)
	}
	return query.UpdateColumn("revoked_at", &now).Error
}
