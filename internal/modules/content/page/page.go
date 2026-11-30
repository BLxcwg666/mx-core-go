package page

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/mx-space/core/internal/middleware"
	"github.com/mx-space/core/internal/models"
	"github.com/mx-space/core/internal/modules/gateway/gateway"
	"github.com/mx-space/core/internal/modules/gateway/webhook"
	"github.com/mx-space/core/internal/modules/processing/textmacro"
	"github.com/mx-space/core/internal/modules/system/util/slugtracker"
	"github.com/mx-space/core/internal/pkg/pagination"
	"github.com/mx-space/core/internal/pkg/response"
	"gorm.io/gorm"
)

type CreatePageDTO struct {
	Slug         string                 `json:"slug"          binding:"required"`
	Title        string                 `json:"title"         binding:"required"`
	Text         string                 `json:"text"`
	Subtitle     string                 `json:"subtitle"`
	Order        *int                   `json:"order"`
	Meta         map[string]interface{} `json:"meta"`
	AllowComment *bool                  `json:"allowComment"`
	Images       []models.Image         `json:"images"`
}

type UpdatePageDTO struct {
	Slug         *string                `json:"slug"`
	Title        *string                `json:"title"`
	Text         *string                `json:"text"`
	Subtitle     *string                `json:"subtitle"`
	Order        *int                   `json:"order"`
	Meta         map[string]interface{} `json:"meta"`
	AllowComment *bool                  `json:"allowComment"`
	Images       []models.Image         `json:"images"`
}

type ListQuery struct {
	SortBy    *string `form:"sortBy"`
	SortOrder *int    `form:"sortOrder"`
}

type pageResponse struct {
	ID           string                 `json:"id"`
	Slug         string                 `json:"slug"`
	Title        string                 `json:"title"`
	Text         string                 `json:"text"`
	Subtitle     string                 `json:"subtitle"`
	Order        int                    `json:"order"`
	Meta         map[string]interface{} `json:"meta"`
	AllowComment bool                   `json:"allowComment"`
	Images       []models.Image         `json:"images"`
	Created      time.Time              `json:"created"`
	Modified     *time.Time             `json:"modified"`
}

func toResponse(p *models.PageModel) pageResponse {
	images := p.Images
	if images == nil {
		images = []models.Image{}
	}
	modified := models.NullableModified(p.CreatedAt, p.UpdatedAt)
	return pageResponse{
		ID: p.ID, Slug: p.Slug, Title: p.Title, Text: p.Text,
		Subtitle: p.Subtitle, Order: p.Order, Meta: p.Meta,
		AllowComment: p.AllowComment, Images: images,
		Created: p.CreatedAt, Modified: modified,
	}
}

type Service struct {
	db          *gorm.DB
	slugTracker *slugtracker.Service
}

func NewService(db *gorm.DB) *Service { return &Service{db: db} }

// SetSlugTracker wires up slug change tracking (optional).
func (s *Service) SetSlugTracker(st *slugtracker.Service) { s.slugTracker = st }

func (s *Service) List(q pagination.Query, lq ListQuery) ([]models.PageModel, response.Pagination, error) {
	tx := s.db.Model(&models.PageModel{})
	for _, order := range pageListOrders(lq) {
		tx = tx.Order(order)
	}
	var pages []models.PageModel
	pag, err := pagination.Paginate(tx, q, &pages)
	return pages, pag, err
}

func pageListOrders(lq ListQuery) []string {
	sortBy := ""
	if lq.SortBy != nil {
		sortBy = normalizePageSortKey(*lq.SortBy)
	}
	if sortBy == "" {
		return []string{"order_num DESC"}
	}

	direction := "DESC"
	if lq.SortOrder != nil && *lq.SortOrder == 1 {
		direction = "ASC"
	}

	switch sortBy {
	case "order":
		return []string{"order_num " + direction}
	case "subtitle":
		return []string{"subtitle " + direction}
	case "title":
		return []string{"title " + direction}
	case "created", "createdat":
		return []string{"created_at " + direction}
	case "modified", "updated", "updatedat":
		return []string{"updated_at " + direction}
	default:
		return []string{"order_num DESC"}
	}
}

func normalizePageSortKey(sortBy string) string {
	replacer := strings.NewReplacer("_", "", "-", "", ".", "", " ", "")
	return strings.ToLower(replacer.Replace(strings.TrimSpace(sortBy)))
}

func (s *Service) GetBySlug(slug string) (*models.PageModel, error) {
	var p models.PageModel
	if err := s.db.Where("slug = ?", slug).First(&p).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &p, nil
}

func (s *Service) GetByID(id string) (*models.PageModel, error) {
	var p models.PageModel
	if err := s.db.First(&p, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &p, nil
}

// GetByIdentifier fetches by ID first (admin compatibility), then slug fallback.
func (s *Service) GetByIdentifier(identifier string) (*models.PageModel, error) {
	if p, err := s.GetByID(identifier); err != nil {
		return nil, err
	} else if p != nil {
		return p, nil
	}
	return s.GetBySlug(identifier)
}

func (s *Service) Create(dto *CreatePageDTO) (*models.PageModel, error) {
	var count int64
	s.db.Model(&models.PageModel{}).Where("slug = ?", dto.Slug).Count(&count)
	if count > 0 {
		return nil, fmt.Errorf("slug already exists")
	}
	p := models.PageModel{
		WriteBase: models.WriteBase{Title: dto.Title, Text: dto.Text, Images: dto.Images},
		Slug:      dto.Slug, Subtitle: dto.Subtitle, Meta: dto.Meta,
	}
	if dto.Order != nil {
		p.Order = *dto.Order
	}
	if dto.AllowComment != nil {
		p.AllowComment = *dto.AllowComment
	} else {
		p.AllowComment = true
	}
	return &p, s.db.Create(&p).Error
}

func (s *Service) Update(id string, dto *UpdatePageDTO) (*models.PageModel, error) {
	p, err := s.GetByID(id)
	if err != nil || p == nil {
		return p, err
	}
	updates := map[string]interface{}{}
	var oldSlug string
	if dto.Slug != nil && *dto.Slug != p.Slug {
		oldSlug = p.Slug
		updates["slug"] = *dto.Slug
	}
	if dto.Title != nil {
		updates["title"] = *dto.Title
	}
	if dto.Text != nil {
		updates["text"] = *dto.Text
	}
	if dto.Subtitle != nil {
		updates["subtitle"] = *dto.Subtitle
	}
	if dto.Order != nil {
		updates["order_num"] = *dto.Order
	}
	if dto.Meta != nil {
		encodedMeta, err := json.Marshal(dto.Meta)
		if err != nil {
			return nil, err
		}
		updates["meta"] = string(encodedMeta)
	}
	if dto.AllowComment != nil {
		updates["allow_comment"] = *dto.AllowComment
	}
	if dto.Images != nil {
		encodedImages, err := json.Marshal(dto.Images)
		if err != nil {
			return nil, err
		}
		updates["images"] = string(encodedImages)
	}
	edited := models.ContentEdited(updates, map[string]interface{}{
		"title": p.Title, "text": p.Text, "slug": p.Slug, "subtitle": p.Subtitle,
	})
	if err := models.ApplyUpdates(s.db.Model(p).Omit(models.UpdateOmits(edited)...), updates); err != nil {
		return nil, err
	}
	if oldSlug != "" && s.slugTracker != nil {
		go s.slugTracker.Track(oldSlug, "page", p.ID) //nolint:errcheck
	}
	return p, nil
}

func (s *Service) Delete(id string) error {
	if s.slugTracker != nil {
		go s.slugTracker.DeleteByTargetID(id) //nolint:errcheck
	}
	return s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Delete(&models.PageModel{}, "id = ?", id).Error; err != nil {
			return err
		}
		if err := models.DeleteAIDataByRef(tx, id); err != nil {
			return err
		}
		return models.DeleteCommentsByRef(tx, models.RefTypePage, id)
	})
}

func (s *Service) Reorder(id string, order int) (bool, error) {
	result := s.db.Model(&models.PageModel{}).Where("id = ?", id).UpdateColumn("order_num", order)
	return result.RowsAffected > 0, result.Error
}

type Handler struct {
	svc      *Service
	macroSvc *textmacro.Service
	hub      *gateway.Hub
	webhook  *webhook.Service
}

func NewHandler(svc *Service, hub *gateway.Hub, webhookSvc *webhook.Service, macroSvc ...*textmacro.Service) *Handler {
	h := &Handler{svc: svc, hub: hub, webhook: webhookSvc}
	if len(macroSvc) > 0 {
		h.macroSvc = macroSvc[0]
	}
	return h
}

func (h *Handler) RegisterRoutes(rg *gin.RouterGroup, authMW gin.HandlerFunc) {
	g := rg.Group("/pages")
	g.GET("", h.list)
	g.GET("/slug/:slug", h.getBySlug)
	g.GET("/:identifier", h.getByIdentifier)

	a := g.Group("", authMW)
	a.POST("", h.create)
	a.PATCH("/reorder", h.reorder)
	a.PUT("/:id", h.update)
	a.PATCH("/:id", h.update)
	a.DELETE("/:id", h.delete)
}

func (h *Handler) list(c *gin.Context) {
	q := pagination.FromContext(c)
	var lq ListQuery
	if err := c.ShouldBindQuery(&lq); err != nil {
		response.BadRequest(c, err.Error())
		return
	}
	pages, pag, err := h.svc.List(q, lq)
	if err != nil {
		response.InternalError(c, err)
		return
	}
	items := make([]pageResponse, len(pages))
	for i, p := range pages {
		items[i] = toResponse(&p)
	}
	response.Paged(c, items, pag)
}

func (h *Handler) getBySlug(c *gin.Context) {
	p, err := h.svc.GetBySlug(c.Param("slug"))
	if err != nil {
		response.InternalError(c, err)
		return
	}
	if p == nil {
		response.NotFoundMsg(c, "页面不存在")
		return
	}
	resp := toResponse(p)
	h.applyMacros(&resp, middleware.IsAuthenticated(c))
	response.OK(c, resp)
}

func (h *Handler) getByIdentifier(c *gin.Context) {
	p, err := h.svc.GetByIdentifier(c.Param("identifier"))
	if err != nil {
		response.InternalError(c, err)
		return
	}
	if p == nil {
		response.NotFoundMsg(c, "页面不存在")
		return
	}
	resp := toResponse(p)
	// Raw text for the admin editor, see posts getByIdentifier.
	if !middleware.IsAuthenticated(c) {
		h.applyMacros(&resp, false)
	}
	response.OK(c, resp)
}

func (h *Handler) create(c *gin.Context) {
	var dto CreatePageDTO
	if err := c.ShouldBindJSON(&dto); err != nil {
		response.BadRequest(c, err.Error())
		return
	}
	p, err := h.svc.Create(&dto)
	if err != nil {
		if err.Error() == "slug already exists" {
			response.Conflict(c, err.Error())
			return
		}
		response.InternalError(c, err)
		return
	}
	if h.hub != nil {
		h.hub.BroadcastPublic("PAGE_CREATE", toResponse(p))
	}
	if h.webhook != nil {
		h.webhook.DispatchScoped("PAGE_CREATE", toResponse(p), webhook.ScopeToSystem|webhook.ScopeToVisitor)
	}
	response.Created(c, toResponse(p))
}

func (h *Handler) update(c *gin.Context) {
	var dto UpdatePageDTO
	if err := c.ShouldBindJSON(&dto); err != nil {
		response.BadRequest(c, err.Error())
		return
	}

	id := c.Param("id")
	isAdmin := middleware.IsAuthenticated(c)
	_ = isAdmin

	p, err := h.svc.Update(id, &dto)
	if err != nil {
		response.InternalError(c, err)
		return
	}
	if p == nil {
		response.NotFoundMsg(c, "页面不存在")
		return
	}
	if h.webhook != nil {
		h.webhook.DispatchScoped("PAGE_UPDATE", toResponse(p), webhook.ScopeToSystem|webhook.ScopeToVisitor)
	}
	if h.hub != nil {
		h.hub.BroadcastPublic("PAGE_UPDATE", toResponse(p))
	}
	response.OK(c, toResponse(p))
}

func (h *Handler) delete(c *gin.Context) {
	id := c.Param("id")
	if err := h.svc.Delete(id); err != nil {
		response.InternalError(c, err)
		return
	}
	if h.webhook != nil {
		h.webhook.DispatchScoped("PAGE_DELETE", gin.H{"id": id}, webhook.ScopeToSystem|webhook.ScopeToVisitor)
	}
	if h.hub != nil {
		h.hub.BroadcastPublic("PAGE_DELETE", id)
	}
	response.NoContent(c)
}

type reorderItem struct {
	ID    string `json:"id"    binding:"required"`
	Order int    `json:"order"`
}

type reorderDTO struct {
	// Seq is what the admin panel sends: explicit orders, the list is sorted by order DESC.
	Seq []reorderItem `json:"seq"`
	// IDs is kept for older clients: index i gets order i.
	IDs []string `json:"ids"`
}

// PATCH /pages/reorder — reorder pages by setting Order field
func (h *Handler) reorder(c *gin.Context) {
	var dto reorderDTO
	if err := c.ShouldBindJSON(&dto); err != nil {
		response.BadRequest(c, err.Error())
		return
	}
	seq := dto.Seq
	if len(seq) == 0 {
		for i, id := range dto.IDs {
			seq = append(seq, reorderItem{ID: id, Order: i})
		}
	}
	if len(seq) == 0 {
		response.BadRequest(c, "seq is required")
		return
	}
	changed := false
	for _, item := range seq {
		updated, err := h.svc.Reorder(item.ID, item.Order)
		if err != nil {
			if changed && h.webhook != nil {
				h.webhook.DispatchContentRefresh("page-order")
			}
			response.InternalError(c, err)
			return
		}
		changed = changed || updated
	}
	if changed && h.webhook != nil {
		h.webhook.DispatchContentRefresh("page-order")
	}
	response.NoContent(c)
}

// applyMacros processes text macros in the page response if the macro service is available.
func (h *Handler) applyMacros(resp *pageResponse, isAuthenticated bool) {
	if h.macroSvc == nil {
		return
	}
	fields := textmacro.Fields{
		"title":            resp.Title,
		"slug":             resp.Slug,
		"subtitle":         resp.Subtitle,
		"id":               resp.ID,
		"created":          resp.Created,
		"modified":         resp.Modified,
		"order":            resp.Order,
		"_isAuthenticated": isAuthenticated,
	}
	resp.Text = h.macroSvc.Process(resp.Text, fields)
}
