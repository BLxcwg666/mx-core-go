package link

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/mx-space/core/internal/models"
	"github.com/mx-space/core/internal/pkg/pagination"
	"github.com/mx-space/core/internal/pkg/response"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

type Service struct {
	db     *gorm.DB
	logger *zap.Logger
}

func NewService(db *gorm.DB, opts ...ServiceOption) *Service {
	s := &Service{db: db, logger: zap.NewNop()}
	for _, o := range opts {
		o(s)
	}
	return s
}

// ServiceOption configures a link Service.
type ServiceOption func(*Service)

// WithLogger sets the logger for the link service.
func WithLogger(l *zap.Logger) ServiceOption {
	return func(s *Service) {
		if l != nil {
			s.logger = l.Named("LinkService")
		}
	}
}

// NewServiceWithLogger creates a link Service with a logger.
func NewServiceWithLogger(db *gorm.DB, logger *zap.Logger) *Service {
	s := &Service{db: db, logger: zap.NewNop()}
	if logger != nil {
		s.logger = logger.Named("LinkService")
	}
	return s
}

func (s *Service) List(q pagination.Query, state *models.LinkState, linkType *models.LinkType) ([]models.LinkModel, response.Pagination, error) {
	tx := s.db.Model(&models.LinkModel{}).Order("created_at DESC")
	if state != nil {
		tx = tx.Where("state = ?", *state)
	}
	if linkType != nil {
		tx = tx.Where("type = ?", *linkType)
	}
	var items []models.LinkModel
	pag, err := pagination.Paginate(tx, q, &items)
	return items, pag, err
}

var hiddenLinkStates = []models.LinkState{models.LinkAudit, models.LinkReject}

func isPublicLinkState(state models.LinkState) bool {
	for _, hidden := range hiddenLinkStates {
		if state == hidden {
			return false
		}
	}
	return true
}

// ListAll returns all links in the given state (or all publicly visible links when state is nil),
// optionally restricted to one link type.
func (s *Service) ListAll(state *models.LinkState, linkType *models.LinkType) ([]models.LinkModel, error) {
	tx := s.db.Model(&models.LinkModel{}).Order("created_at DESC")
	if state != nil {
		tx = tx.Where("state = ?", *state)
	} else {
		tx = tx.Where("state NOT IN ?", hiddenLinkStates)
	}
	if linkType != nil {
		tx = tx.Where("type = ?", *linkType)
	}
	var items []models.LinkModel
	err := tx.Find(&items).Error
	return items, err
}

func (s *Service) GetByID(id string) (*models.LinkModel, error) {
	var l models.LinkModel
	if err := s.db.First(&l, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &l, nil
}

// Apply creates a link (Audit state for public, optionally Pass for admin).
func (s *Service) Apply(dto *ApplyLinkDTO, isAdmin bool) (*models.LinkModel, error) {
	var existed models.LinkModel
	err := s.db.Where("url = ? OR name = ?", dto.URL, dto.Name).First(&existed).Error
	if err == nil {
		if isAdmin {
			return nil, errDuplicateLink
		}
		switch existed.State {
		case models.LinkPass, models.LinkAudit:
			return nil, errDuplicateLink
		case models.LinkBanned:
			return nil, errLinkDisabled
		case models.LinkReject, models.LinkOutdate:
			if updateErr := s.db.Model(&existed).UpdateColumn("state", models.LinkAudit).Error; updateErr != nil {
				return nil, updateErr
			}
			existed.State = models.LinkAudit
			return &existed, nil
		default:
			return nil, errDuplicateLink
		}
	}
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}

	linkType := models.LinkTypeFriend
	if dto.Type != nil {
		linkType = *dto.Type
	}
	state := models.LinkAudit
	if isAdmin && dto.State != nil {
		state = *dto.State
	} else if isAdmin {
		state = models.LinkPass
	}

	l := models.LinkModel{
		Name: dto.Name, URL: dto.URL, Avatar: dto.Avatar,
		Description: dto.Description, Email: dto.Email,
		Type: linkType, State: state,
	}
	return &l, s.db.Create(&l).Error
}

func (s *Service) Update(id string, dto *UpdateLinkDTO) (*models.LinkModel, error) {
	l, err := s.GetByID(id)
	if err != nil || l == nil {
		return l, err
	}
	updates := map[string]interface{}{}
	if dto.Name != nil {
		updates["name"] = *dto.Name
	}
	if dto.URL != nil {
		updates["url"] = *dto.URL
	}
	if dto.Avatar != nil {
		updates["avatar"] = *dto.Avatar
	}
	if dto.Description != nil {
		updates["description"] = *dto.Description
	}
	if dto.State != nil {
		updates["state"] = *dto.State
	}
	if dto.Type != nil {
		updates["type"] = *dto.Type
	}
	if dto.Email != nil {
		updates["email"] = *dto.Email
	}
	return l, models.ApplyUpdates(s.db.Model(l), updates)
}

func (s *Service) Delete(id string) error {
	return s.db.Delete(&models.LinkModel{}, "id = ?", id).Error
}

// Approve sets link state to Pass and returns the updated link.
func (s *Service) Approve(id string) (*models.LinkModel, error) {
	l, err := s.GetByID(id)
	if err != nil || l == nil {
		return l, err
	}
	if err := s.db.Model(l).UpdateColumn("state", models.LinkPass).Error; err != nil {
		return nil, err
	}
	l.State = models.LinkPass
	return l, nil
}

// StateCount returns counts per state.
func (s *Service) StateCount() map[string]int64 {
	type row struct {
		State models.LinkState
		Count int64
	}
	var rows []row
	s.db.Model(&models.LinkModel{}).Select("state, COUNT(*) as count").Group("state").Scan(&rows)

	counts := map[string]int64{
		"pass": 0, "audit": 0, "outdate": 0, "banned": 0, "reject": 0,
		"friends": 0, "collection": 0,
	}
	stateNames := map[models.LinkState]string{
		models.LinkPass:    "pass",
		models.LinkAudit:   "audit",
		models.LinkOutdate: "outdate",
		models.LinkBanned:  "banned",
		models.LinkReject:  "reject",
	}
	for _, r := range rows {
		if name, ok := stateNames[r.State]; ok {
			counts[name] = r.Count
		}
	}

	var typeCounts []struct {
		Type  models.LinkType
		Count int64
	}
	s.db.Model(&models.LinkModel{}).Where("state = ?", models.LinkPass).
		Select("type, COUNT(*) as count").Group("type").Scan(&typeCounts)
	for _, tc := range typeCounts {
		if tc.Type == models.LinkTypeFriend {
			counts["friends"] = tc.Count
		} else if tc.Type == models.LinkTypeCollection {
			counts["collection"] = tc.Count
		}
	}
	return counts
}

func (s *Service) HealthCheck(states ...models.LinkState) map[string]HealthResult {
	targetStates := states
	if len(targetStates) == 0 {
		targetStates = []models.LinkState{models.LinkPass, models.LinkOutdate}
	}

	var links []models.LinkModel
	s.db.Where("state IN ?", targetStates).Find(&links)

	result := make(map[string]HealthResult, len(links))
	client := &http.Client{Timeout: 10 * time.Second}

	// Checked concurrently: one by one, a handful of dead links (10s timeout each) outlasted the
	// admin panel's request timeout.
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, healthCheckConcurrency)
	for _, l := range links {
		wg.Add(1)
		sem <- struct{}{}
		go func(l models.LinkModel) {
			defer wg.Done()
			defer func() { <-sem }()
			r := s.checkLinkHealth(client, l)
			mu.Lock()
			result[l.ID] = r
			mu.Unlock()
		}(l)
	}
	wg.Wait()
	return result
}

const healthCheckConcurrency = 8

func (s *Service) checkLinkHealth(client *http.Client, l models.LinkModel) HealthResult {
	s.logger.Debug(fmt.Sprintf("检查友链 %s 的健康状态：GET -> %s", l.Name, l.URL))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, l.URL, nil)
	if err != nil {
		s.logger.Debug(fmt.Sprintf("友链 %s 检查失败", l.Name), zap.Error(err))
		return HealthResult{ID: l.ID, Status: 0, Message: err.Error()}
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; Mix-Space Friend Link Checker; +https://github.com/BLxcwg666/mx-core-go)")
	resp, err := client.Do(req)
	if err != nil {
		s.logger.Debug(fmt.Sprintf("友链 %s 检查失败", l.Name), zap.Error(err))
		return HealthResult{ID: l.ID, Status: 0, Message: err.Error()}
	}
	resp.Body.Close()
	if resp.StatusCode >= http.StatusBadRequest && resp.StatusCode != http.StatusForbidden {
		s.logger.Debug(fmt.Sprintf("友链 %s 不可用：HTTP %d", l.Name, resp.StatusCode))
		return HealthResult{ID: l.ID, Status: resp.StatusCode, Message: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	return HealthResult{ID: l.ID, Status: resp.StatusCode}
}
