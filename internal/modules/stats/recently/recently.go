package recently

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/mx-space/core/internal/models"
	"github.com/mx-space/core/internal/modules/gateway/gateway"
	"github.com/mx-space/core/internal/modules/gateway/webhook"
	appconfigs "github.com/mx-space/core/internal/modules/system/core/configs"
	"github.com/mx-space/core/internal/pkg/pagination"
	"github.com/mx-space/core/internal/pkg/response"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

var (
	errRecentlyRefModelNotFound = errors.New("ref model not found")
	errRecentlyNotFound         = errors.New("recently not found")
)

// AttitudeResult mirrors RecentlyAttitudeResultEnum in @mx-space/api-client.
type AttitudeResult int

const (
	AttitudeInc AttitudeResult = 1
	AttitudeDec AttitudeResult = -1
)

const (
	attitudeUp   = "up"
	attitudeDown = "down"
)

func attitudeKey(id string) string { return "mx:recently:attitude:" + id }

// attitudeScript atomically toggles one visitor's attitude and returns the
// previous one ("" when none), so concurrent clicks from the same IP can never
// be counted twice. Repeating the same attitude cancels it; the other one
// switches to it — the same semantics as the original mx-core.
var attitudeScript = redis.NewScript(`
local prev = redis.call('HGET', KEYS[1], ARGV[1])
if prev == ARGV[2] then
  redis.call('HDEL', KEYS[1], ARGV[1])
else
  redis.call('HSET', KEYS[1], ARGV[1], ARGV[2])
end
return prev or ''
`)

type CreateRecentlyDTO struct {
	Content      string          `json:"content"       binding:"required"`
	Type         string          `json:"type"`
	Metadata     models.JSONMap  `json:"metadata"`
	RefType      *models.RefType `json:"ref_type"`
	RefID        *string         `json:"ref_id"`
	AllowComment *bool           `json:"allow_comment"`
}

type UpdateRecentlyDTO struct {
	Content      *string         `json:"content"`
	Type         *string         `json:"type"`
	Metadata     models.JSONMap  `json:"metadata"`
	RefType      *models.RefType `json:"ref_type"`
	RefID        *string         `json:"ref_id"`
	AllowComment *bool           `json:"allow_comment"`
}

type recentlyResponse struct {
	ID           string          `json:"id"`
	Content      string          `json:"content"`
	Type         string          `json:"type"`
	Metadata     models.JSONMap  `json:"metadata,omitempty"`
	RefType      *models.RefType `json:"ref_type"`
	RefID        *string         `json:"ref_id"`
	UpCount      int             `json:"up"`
	DownCount    int             `json:"down"`
	AllowComment bool            `json:"allow_comment"`
	Comments     int             `json:"comments"`
	Ref          RefSummary      `json:"ref,omitempty"`
	Created      time.Time       `json:"created"`
	Modified     *time.Time      `json:"modified"`
}

// RefSummary is the referenced post/note/page, trimmed to what clients need to
// render a title and build its URL (post: category+slug, note: nid, page: slug+order).
type RefSummary map[string]interface{}

func toResponse(r *models.RecentlyModel) recentlyResponse {
	modified := models.NullableModified(r.CreatedAt, r.UpdatedAt)
	return recentlyResponse{
		ID: r.ID, Content: r.Content,
		Type: r.Type, Metadata: r.Metadata,
		RefType: r.RefType, RefID: r.RefID,
		UpCount: r.UpCount, DownCount: r.DownCount,
		AllowComment: r.AllowComment,
		Created:      r.CreatedAt, Modified: modified,
	}
}

type Service struct {
	db  *gorm.DB
	rdb *redis.Client
}

func NewService(db *gorm.DB, rdb *redis.Client) *Service { return &Service{db: db, rdb: rdb} }

type commentCount struct {
	RefID string `gorm:"column:ref_id"`
	Count int    `gorm:"column:cnt"`
}

// CountCommentsByRefIDs counts non-spam comments for each recently item.
// When shouldAudit is true, only CommentRead comments are counted;
// otherwise both CommentRead and CommentUnread are counted.
func (s *Service) CountCommentsByRefIDs(ids []string, shouldAudit bool) (map[string]int, error) {
	if len(ids) == 0 {
		return map[string]int{}, nil
	}
	states := []models.CommentState{models.CommentRead}
	if !shouldAudit {
		states = append(states, models.CommentUnread)
	}
	var counts []commentCount
	err := s.db.Model(&models.CommentModel{}).
		Select("ref_id, COUNT(*) as cnt").
		Where("ref_id IN ? AND state IN ?", ids, states).
		Group("ref_id").
		Scan(&counts).Error
	if err != nil {
		return nil, err
	}
	m := make(map[string]int, len(counts))
	for _, c := range counts {
		m[c.RefID] = c.Count
	}
	return m, nil
}

// LoadPublicRefs returns the referenced contents keyed by ID. Unpublished posts
// and notes (including scheduled notes not yet public) are left out so their
// titles never reach visitors.
func (s *Service) LoadPublicRefs(ids map[models.RefType][]string) (map[string]RefSummary, error) {
	out := map[string]RefSummary{}

	if postIDs := ids[models.RefTypePost]; len(postIDs) > 0 {
		var posts []models.PostModel
		if err := s.db.Preload("Category").Select("id, title, slug, category_id").
			Where("id IN ? AND is_published = ?", postIDs, true).Find(&posts).Error; err != nil {
			return nil, err
		}
		for _, p := range posts {
			// Clients build post URLs from the category slug; skip rather than emit a broken link.
			if p.Category == nil {
				continue
			}
			out[p.ID] = RefSummary{
				"id": p.ID, "title": p.Title, "slug": p.Slug,
				"category": RefSummary{"id": p.Category.ID, "name": p.Category.Name, "slug": p.Category.Slug},
			}
		}
	}

	if noteIDs := ids[models.RefTypeNote]; len(noteIDs) > 0 {
		var notes []models.NoteModel
		if err := s.db.Select("id, title, n_id").
			Where("id IN ? AND is_published = ? AND (public_at IS NULL OR public_at <= ?)", noteIDs, true, time.Now()).
			Find(&notes).Error; err != nil {
			return nil, err
		}
		for _, n := range notes {
			// No slug on purpose: clients treat title+slug without order as a post.
			out[n.ID] = RefSummary{"id": n.ID, "title": n.Title, "nid": n.NID}
		}
	}

	if pageIDs := ids[models.RefTypePage]; len(pageIDs) > 0 {
		var pages []models.PageModel
		if err := s.db.Select("id, title, slug, order_num").Where("id IN ?", pageIDs).Find(&pages).Error; err != nil {
			return nil, err
		}
		for _, p := range pages {
			out[p.ID] = RefSummary{"id": p.ID, "title": p.Title, "slug": p.Slug, "order": p.Order}
		}
	}

	return out, nil
}

func (s *Service) List(q pagination.Query) ([]models.RecentlyModel, response.Pagination, error) {
	tx := s.db.Model(&models.RecentlyModel{}).Order("created_at DESC")
	var items []models.RecentlyModel
	pag, err := pagination.Paginate(tx, q, &items)
	return items, pag, err
}

func (s *Service) ListByCursor(before, after string, size int) ([]models.RecentlyModel, error) {
	if size <= 0 {
		size = 10
	}
	if size > 100 {
		size = 100
	}

	tx := s.db.Model(&models.RecentlyModel{})

	if before != "" {
		var ref models.RecentlyModel
		if err := s.db.Select("created_at").First(&ref, "id = ?", before).Error; err == nil {
			tx = tx.Where("created_at < ? OR (created_at = ? AND id < ?)",
				ref.CreatedAt, ref.CreatedAt, before)
		}
	} else if after != "" {
		var ref models.RecentlyModel
		if err := s.db.Select("created_at").First(&ref, "id = ?", after).Error; err == nil {
			tx = tx.Where("created_at > ? OR (created_at = ? AND id > ?)",
				ref.CreatedAt, ref.CreatedAt, after)
		}
	}

	var items []models.RecentlyModel
	err := tx.Order("created_at DESC").Limit(size).Find(&items).Error
	return items, err
}

func (s *Service) ListAll() ([]models.RecentlyModel, error) {
	var items []models.RecentlyModel
	return items, s.db.Order("created_at DESC").Find(&items).Error
}

func (s *Service) GetByID(id string) (*models.RecentlyModel, error) {
	var r models.RecentlyModel
	if err := s.db.First(&r, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &r, nil
}

func (s *Service) GetLatest() (*models.RecentlyModel, error) {
	var r models.RecentlyModel
	if err := s.db.Order("created_at DESC").First(&r).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &r, nil
}

func (s *Service) Create(dto *CreateRecentlyDTO) (*models.RecentlyModel, error) {
	var refID *string
	var refType *models.RefType
	if dto.RefID != nil {
		trimmedRefID := strings.TrimSpace(*dto.RefID)
		if trimmedRefID != "" {
			detectedRefType, err := s.resolveRefTypeByID(trimmedRefID)
			if err != nil {
				return nil, err
			}
			if detectedRefType == nil {
				return nil, errRecentlyRefModelNotFound
			}
			refID = &trimmedRefID
			refType = detectedRefType
		}
	}

	r := models.RecentlyModel{
		Content: dto.Content, Type: normalizeRecentlyType(dto.Type), Metadata: dto.Metadata, RefType: refType, RefID: refID,
		AllowComment: true,
	}
	if dto.AllowComment != nil {
		r.AllowComment = *dto.AllowComment
	}
	return &r, s.db.Create(&r).Error
}

func (s *Service) Delete(id string) error {
	result := s.db.Delete(&models.RecentlyModel{}, "id = ?", id)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	if err := s.rdb.Del(context.Background(), attitudeKey(id)).Err(); err != nil {
		zap.L().Named("RecentlyService").Warn("delete attitude records failed", zap.String("id", id), zap.Error(err))
	}
	return models.DeleteCommentsByRef(s.db, models.RefTypeRecently, id)
}

func (s *Service) Update(id string, dto *UpdateRecentlyDTO) (*models.RecentlyModel, error) {
	r, err := s.GetByID(id)
	if err != nil || r == nil {
		return r, err
	}
	updates := map[string]interface{}{}
	if dto.Content != nil {
		updates["content"] = *dto.Content
	}
	if dto.Type != nil {
		updates["type"] = normalizeRecentlyType(*dto.Type)
	}
	if dto.Metadata != nil {
		updates["metadata"] = dto.Metadata
	}
	if dto.RefType != nil {
		updates["ref_type"] = *dto.RefType
	}
	if dto.RefID != nil {
		updates["ref_id"] = *dto.RefID
	}
	if dto.AllowComment != nil {
		updates["allow_comment"] = *dto.AllowComment
	}
	if len(updates) == 0 {
		return r, nil
	}
	if err := s.db.Model(r).Updates(updates).Error; err != nil {
		return nil, err
	}
	return s.GetByID(id)
}

// Attitude records the visitor's (keyed by IP) attitude and returns the result
// together with the updated item.
func (s *Service) Attitude(ctx context.Context, id, ip string, up bool) (AttitudeResult, *models.RecentlyModel, error) {
	r, err := s.GetByID(id)
	if err != nil {
		return 0, nil, err
	}
	if r == nil {
		return 0, nil, errRecentlyNotFound
	}

	attitude, col, other := attitudeDown, "down_count", "up_count"
	if up {
		attitude, col, other = attitudeUp, "up_count", "down_count"
	}

	key := attitudeKey(id)
	prev, err := attitudeScript.Run(ctx, s.rdb, []string{key}, ip, attitude).Text()
	if err != nil {
		return 0, nil, fmt.Errorf("attitude state: %w", err)
	}

	incr := func(column string) interface{} { return gorm.Expr(column + " + 1") }
	decr := func(column string) interface{} {
		return gorm.Expr("CASE WHEN " + column + " > 0 THEN " + column + " - 1 ELSE 0 END")
	}

	result := AttitudeInc
	updates := map[string]interface{}{}
	switch prev {
	case "":
		updates[col] = incr(col)
	case attitude:
		updates[col] = decr(col)
		result = AttitudeDec
	default:
		updates[col] = incr(col)
		updates[other] = decr(other)
	}

	if err := s.db.Model(&models.RecentlyModel{}).Where("id = ?", id).UpdateColumns(updates).Error; err != nil {
		s.restoreAttitude(ctx, key, ip, prev)
		return 0, nil, err
	}

	r, err = s.GetByID(id)
	if err != nil {
		return 0, nil, err
	}
	if r == nil {
		return 0, nil, errRecentlyNotFound
	}
	return result, r, nil
}

func (s *Service) restoreAttitude(ctx context.Context, key, ip, prev string) {
	var err error
	if prev == "" {
		err = s.rdb.HDel(ctx, key, ip).Err()
	} else {
		err = s.rdb.HSet(ctx, key, ip, prev).Err()
	}
	if err != nil {
		zap.L().Named("RecentlyService").Warn("restore attitude state failed", zap.String("key", key), zap.Error(err))
	}
}

func (s *Service) resolveRefTypeByID(refID string) (*models.RefType, error) {
	refID = strings.TrimSpace(refID)
	if refID == "" {
		return nil, nil
	}
	check := func(model interface{}, refType models.RefType) (*models.RefType, error) {
		var count int64
		if err := s.db.Model(model).Where("id = ?", refID).Count(&count).Error; err != nil {
			return nil, err
		}
		if count > 0 {
			detected := refType
			return &detected, nil
		}
		return nil, nil
	}

	for _, item := range []struct {
		model   interface{}
		refType models.RefType
	}{
		{model: &models.PostModel{}, refType: models.RefTypePost},
		{model: &models.NoteModel{}, refType: models.RefTypeNote},
		{model: &models.PageModel{}, refType: models.RefTypePage},
		{model: &models.RecentlyModel{}, refType: models.RefTypeRecently},
	} {
		refType, err := check(item.model, item.refType)
		if err != nil {
			return nil, err
		}
		if refType != nil {
			return refType, nil
		}
	}
	return nil, nil
}

func normalizeRecentlyType(raw string) string {
	v := strings.TrimSpace(strings.ToLower(raw))
	if v == "" {
		return "text"
	}
	return v
}

type Handler struct {
	svc     *Service
	cfgSvc  *appconfigs.Service
	hub     *gateway.Hub
	webhook *webhook.Service
}

func NewHandler(svc *Service, cfgSvc *appconfigs.Service, hub *gateway.Hub, webhookSvc *webhook.Service) *Handler {
	return &Handler{svc: svc, cfgSvc: cfgSvc, hub: hub, webhook: webhookSvc}
}

func (h *Handler) shouldAuditComment() bool {
	if h.cfgSvc == nil {
		return false
	}
	cfg, err := h.cfgSvc.Get()
	if err != nil || cfg == nil {
		return false
	}
	return cfg.CommentOptions.CommentShouldAudit
}

// enrich fills comment counts and referenced contents in place.
func (h *Handler) enrich(items []recentlyResponse) {
	if len(items) == 0 {
		return
	}
	ids := make([]string, len(items))
	refIDs := map[models.RefType][]string{}
	for i, item := range items {
		ids[i] = item.ID
		if item.RefType != nil && item.RefID != nil && *item.RefID != "" {
			t := models.RefType(strings.ToLower(string(*item.RefType)))
			refIDs[t] = append(refIDs[t], *item.RefID)
		}
	}

	if counts, err := h.svc.CountCommentsByRefIDs(ids, h.shouldAuditComment()); err == nil {
		for i := range items {
			items[i].Comments = counts[items[i].ID]
		}
	} else {
		zap.L().Named("RecentlyService").Warn("count comments failed", zap.Error(err))
	}

	if len(refIDs) == 0 {
		return
	}
	refs, err := h.svc.LoadPublicRefs(refIDs)
	if err != nil {
		zap.L().Named("RecentlyService").Warn("load refs failed", zap.Error(err))
		return
	}
	for i := range items {
		if items[i].RefID != nil {
			if ref, ok := refs[*items[i].RefID]; ok {
				items[i].Ref = ref
			}
		}
	}
}

func (h *Handler) detail(r *models.RecentlyModel) recentlyResponse {
	out := []recentlyResponse{toResponse(r)}
	h.enrich(out)
	return out[0]
}

// NotifyCommentsChanged pushes a recently item's fresh comment count to
// connected clients. It is the comment module's hook for creates, deletes and
// state changes, so the count stays consistent with audit/spam rules.
func (h *Handler) NotifyCommentsChanged(refType models.RefType, refID string) {
	if h.hub == nil || !strings.EqualFold(string(refType), string(models.RefTypeRecently)) {
		return
	}
	r, err := h.svc.GetByID(refID)
	if err != nil || r == nil {
		return
	}
	h.hub.BroadcastPublic("RECENTLY_UPDATE", h.detail(r))
}

func (h *Handler) RegisterRoutes(rg *gin.RouterGroup, authMW gin.HandlerFunc) {
	for _, prefix := range []string{"/recently", "/shorthand"} {
		g := rg.Group(prefix)
		g.GET("", h.list)
		g.GET("/all", h.listAll)
		g.GET("/latest", h.latest)
		g.GET("/attitude/:id", h.attitude)
		g.GET("/:id", h.get)
		g.POST("/:id/up", h.voteUp)
		g.POST("/:id/down", h.voteDown)

		a := g.Group("", authMW)
		a.POST("", h.create)
		a.PUT("/:id", h.update)
		a.DELETE("/:id", h.delete)
	}
}

func (h *Handler) list(c *gin.Context) {
	before := strings.TrimSpace(c.Query("before"))
	after := strings.TrimSpace(c.Query("after"))

	if before != "" || after != "" {
		size, _ := strconv.Atoi(c.DefaultQuery("size", "10"))
		items, err := h.svc.ListByCursor(before, after, size)
		if err != nil {
			response.InternalError(c, err)
			return
		}
		out := make([]recentlyResponse, len(items))
		for i, r := range items {
			out[i] = toResponse(&r)
		}
		h.enrich(out)
		response.OK(c, out)
		return
	}

	q := pagination.FromContext(c)
	items, pag, err := h.svc.List(q)
	if err != nil {
		response.InternalError(c, err)
		return
	}
	out := make([]recentlyResponse, len(items))
	for i, r := range items {
		out[i] = toResponse(&r)
	}
	h.enrich(out)
	response.Paged(c, out, pag)
}

func (h *Handler) get(c *gin.Context) {
	r, err := h.svc.GetByID(c.Param("id"))
	if err != nil {
		response.InternalError(c, err)
		return
	}
	if r == nil {
		response.NotFoundMsg(c, "内容不存在")
		return
	}
	response.OK(c, h.detail(r))
}

func (h *Handler) listAll(c *gin.Context) {
	items, err := h.svc.ListAll()
	if err != nil {
		response.InternalError(c, err)
		return
	}
	out := make([]recentlyResponse, len(items))
	for i, r := range items {
		out[i] = toResponse(&r)
	}
	h.enrich(out)
	response.OK(c, out)
}

func (h *Handler) latest(c *gin.Context) {
	r, err := h.svc.GetLatest()
	if err != nil {
		response.InternalError(c, err)
		return
	}
	if r == nil {
		response.NotFoundMsg(c, "内容不存在")
		return
	}
	response.OK(c, h.detail(r))
}

func (h *Handler) voteUp(c *gin.Context) {
	if _, _, ok := h.applyAttitude(c, true); ok {
		response.NoContent(c)
	}
}

func (h *Handler) voteDown(c *gin.Context) {
	if _, _, ok := h.applyAttitude(c, false); ok {
		response.NoContent(c)
	}
}

func (h *Handler) attitude(c *gin.Context) {
	isUp, ok := parseAttitude(c.Query("attitude"))
	if !ok {
		response.BadRequest(c, "attitude must be up|down|0|1")
		return
	}
	result, r, ok := h.applyAttitude(c, isUp)
	if !ok {
		return
	}
	response.OK(c, gin.H{"code": result, "up": r.UpCount, "down": r.DownCount})
}

func (h *Handler) applyAttitude(c *gin.Context, up bool) (AttitudeResult, *models.RecentlyModel, bool) {
	result, r, err := h.svc.Attitude(c.Request.Context(), c.Param("id"), c.ClientIP(), up)
	if err != nil {
		if errors.Is(err, errRecentlyNotFound) {
			response.NotFoundMsg(c, "内容不存在")
		} else {
			response.InternalError(c, err)
		}
		return 0, nil, false
	}
	// Socket only: a webhook per vote would make consumers revalidate public
	// content on every click.
	if h.hub != nil {
		h.hub.BroadcastPublic("RECENTLY_UPDATE", h.detail(r))
	}
	return result, r, true
}

func parseAttitude(raw string) (isUp bool, ok bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "up", "like", "0":
		return true, true
	case "down", "hate", "1":
		return false, true
	default:
		return false, false
	}
}

func (h *Handler) create(c *gin.Context) {
	var dto CreateRecentlyDTO
	if err := c.ShouldBindJSON(&dto); err != nil {
		response.BadRequest(c, err.Error())
		return
	}
	r, err := h.svc.Create(&dto)
	if err != nil {
		if errors.Is(err, errRecentlyRefModelNotFound) {
			response.NotFoundMsg(c, "引用模型不存在")
			return
		}
		response.InternalError(c, err)
		return
	}
	resp := h.detail(r)
	if h.hub != nil {
		h.hub.BroadcastPublic("RECENTLY_CREATE", resp)
	}
	if h.webhook != nil {
		h.webhook.DispatchScoped("RECENTLY_CREATE", resp, webhook.ScopeToSystem|webhook.ScopeToVisitor)
	}
	response.Created(c, resp)
}

func (h *Handler) delete(c *gin.Context) {
	id := c.Param("id")
	if err := h.svc.Delete(id); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			response.NotFoundMsg(c, "内容不存在")
			return
		}
		response.InternalError(c, err)
		return
	}
	if h.hub != nil {
		h.hub.BroadcastPublic("RECENTLY_DELETE", id)
	}
	if h.webhook != nil {
		h.webhook.DispatchScoped("RECENTLY_DELETE", gin.H{"id": id}, webhook.ScopeToSystem|webhook.ScopeToVisitor)
	}
	response.NoContent(c)
}

func (h *Handler) update(c *gin.Context) {
	var dto UpdateRecentlyDTO
	if err := c.ShouldBindJSON(&dto); err != nil {
		response.BadRequest(c, err.Error())
		return
	}
	r, err := h.svc.Update(c.Param("id"), &dto)
	if err != nil {
		response.InternalError(c, err)
		return
	}
	if r == nil {
		response.NotFoundMsg(c, "内容不存在")
		return
	}
	resp := h.detail(r)
	if h.hub != nil {
		h.hub.BroadcastPublic("RECENTLY_UPDATE", resp)
	}
	if h.webhook != nil {
		h.webhook.DispatchScoped("RECENTLY_UPDATE", resp, webhook.ScopeToSystem|webhook.ScopeToVisitor)
	}
	response.OK(c, resp)
}
