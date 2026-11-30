package app

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/mx-space/core/internal/config"
	"github.com/mx-space/core/internal/middleware"
	"github.com/mx-space/core/internal/models"
	"github.com/mx-space/core/internal/modules/auth/auth"
	"github.com/mx-space/core/internal/modules/auth/authn"
	"github.com/mx-space/core/internal/modules/auth/user"
	"github.com/mx-space/core/internal/modules/content/activity"
	"github.com/mx-space/core/internal/modules/content/category"
	"github.com/mx-space/core/internal/modules/content/comment"
	"github.com/mx-space/core/internal/modules/content/draft"
	"github.com/mx-space/core/internal/modules/content/link"
	"github.com/mx-space/core/internal/modules/content/note"
	"github.com/mx-space/core/internal/modules/content/page"
	"github.com/mx-space/core/internal/modules/content/post"
	search2 "github.com/mx-space/core/internal/modules/content/search"
	"github.com/mx-space/core/internal/modules/content/snippet"
	"github.com/mx-space/core/internal/modules/content/topic"
	"github.com/mx-space/core/internal/modules/gateway/gateway"
	"github.com/mx-space/core/internal/modules/gateway/notify"
	"github.com/mx-space/core/internal/modules/gateway/pageproxy"
	"github.com/mx-space/core/internal/modules/gateway/webhook"
	"github.com/mx-space/core/internal/modules/processing/ai"
	"github.com/mx-space/core/internal/modules/processing/markdown"
	"github.com/mx-space/core/internal/modules/processing/render"
	"github.com/mx-space/core/internal/modules/processing/say"
	"github.com/mx-space/core/internal/modules/processing/textmacro"
	"github.com/mx-space/core/internal/modules/serverless"
	"github.com/mx-space/core/internal/modules/stats/aggregate"
	"github.com/mx-space/core/internal/modules/stats/analyze"
	"github.com/mx-space/core/internal/modules/stats/recently"
	"github.com/mx-space/core/internal/modules/storage/backup"
	"github.com/mx-space/core/internal/modules/storage/file"
	"github.com/mx-space/core/internal/modules/storage/imagesync"
	"github.com/mx-space/core/internal/modules/syndication/feed"
	"github.com/mx-space/core/internal/modules/syndication/reader"
	"github.com/mx-space/core/internal/modules/syndication/sitemap"
	"github.com/mx-space/core/internal/modules/syndication/subscribe"
	appconfigs "github.com/mx-space/core/internal/modules/system/core/configs"
	"github.com/mx-space/core/internal/modules/system/core/dependency"
	"github.com/mx-space/core/internal/modules/system/core/health"
	init_ "github.com/mx-space/core/internal/modules/system/core/init"
	"github.com/mx-space/core/internal/modules/system/core/option"
	"github.com/mx-space/core/internal/modules/system/core/update"
	"github.com/mx-space/core/internal/modules/system/util/debug"
	"github.com/mx-space/core/internal/modules/system/util/helper"
	"github.com/mx-space/core/internal/modules/system/util/metapreset"
	"github.com/mx-space/core/internal/modules/system/util/project"
	"github.com/mx-space/core/internal/modules/system/util/pty"
	"github.com/mx-space/core/internal/modules/system/util/servertime"
	"github.com/mx-space/core/internal/modules/system/util/slugtracker"
	"github.com/mx-space/core/internal/modules/tasks/ack"
	"github.com/mx-space/core/internal/modules/tasks/crontask"
	"github.com/mx-space/core/internal/pkg/bark"
	pkgredis "github.com/mx-space/core/internal/pkg/redis"
	"github.com/mx-space/core/internal/pkg/response"
	"github.com/mx-space/core/internal/pkg/taskqueue"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (a *App) registerRoutes(rc *pkgredis.Client) {
	r := a.router
	db := a.db
	authMW := middleware.Auth(db)

	r.NoRoute(func(c *gin.Context) {
		response.NotFound(c)
	})
	r.NoMethod(func(c *gin.Context) {
		response.MethodNotAllowed(c)
	})

	appInfo := gin.H{
		"name":     "mx-space-core",
		"author":   "libxcnya.so <me@xcnya.cn> / Innei <https://innei.in>",
		"version":  "2.2.0",
		"homepage": "https://github.com/BLxcwg666/mx-core-go",
		"issues":   "https://github.com/BLxcwg666/mx-core-go/issues",
	}

	r.Use(analyze.Middleware(db))

	apiPrefix := config.APIPrefix

	// Shared services
	cfgSvc := appconfigs.NewService(db, appconfigs.WithLogger(a.logger))
	searchSvc := search2.NewService(db, cfgSvc, a.cfg, search2.WithLogger(a.logger))

	// Bark push service for rate-limit alerts.
	barkSvc := bark.New(func() (key, serverURL, siteTitle string) {
		cfg, err := cfgSvc.Get()
		if err != nil || cfg == nil || !cfg.BarkOptions.Enable {
			return "", "", ""
		}
		return cfg.BarkOptions.Key, cfg.BarkOptions.ServerURL, cfg.SEO.Title
	}, func() bool {
		cfg, err := cfgSvc.Get()
		return err == nil && cfg != nil && cfg.BarkOptions.EnableThrottleGuard
	})

	// Rate limiting and idempotence run on every route (requires Redis).
	r.Use(middleware.RateLimit(rc.Raw(), barkSvc))
	r.Use(middleware.Idempotence(rc.Raw()))

	taskSvc := taskqueue.NewService(rc)

	// Webhook service (used by notify).
	webhookSvc := webhook.NewService(db)
	a.hub.SetWebhookService(webhookSvc)

	// Subscribe service (used by notify).
	subscribeSvc := subscribe.NewService(db)

	// Notification service (email, bark push, webhook, newsletter).
	notifySvc := notify.New(db, cfgSvc, webhookSvc, barkSvc, subscribeSvc, notify.WithLogger(a.logger))

	// Image sync service.
	imageSyncSvc := imagesync.NewService(db, cfgSvc)
	notifySvc.SetImageSync(imageSyncSvc.SyncContentImages)

	// Text macro service.
	macroSvc := textmacro.NewService(cfgSvc)

	// Root-level endpoints
	root := r.Group("")
	sitemap.RegisterRoutes(root, db, cfgSvc)
	feed.RegisterRoutes(root, db, cfgSvc) // /feed.xml, /atom.xml
	render.NewHandler(db, cfgSvc).RegisterRoutes(root, authMW)
	pageproxy.NewHandler(cfgSvc, a.cfg).RegisterRoutes(root)

	// Versioned API
	api := r.Group(apiPrefix)
	routesLogger := a.logger.Named("AppRoutes")
	api.Use(middleware.OptionalAuth(db))
	api.Use(middleware.HTTPCache(rc.Raw(), middleware.HTTPCacheOptions{
		TTL:                    15 * time.Second,
		EnableCDNHeader:        true,
		EnableForceCacheHeader: false,
		Disable:                a.cfg.IsDev(),
		SkipPaths:              httpCacheSkipPaths(apiPrefix),
	}))

	// Infrastructure
	health.RegisterRoutes(api, db, a.sched, cfgSvc, authMW, a.logger)
	aggregate.RegisterRoutes(api, db, cfgSvc, a.hub, rc)
	ack.NewHandler(db, a.hub, webhookSvc).RegisterRoutes(api)
	if apiPrefix != "" {
		feed.RegisterRoutes(api, db, cfgSvc) // also at /api/v2/feed
		sitemap.RegisterRoutes(api, db, cfgSvc)
	}
	servertime.RegisterRoutes(api)

	// Init (setup wizard)
	init_.NewHandler(db, cfgSvc, webhookSvc).RegisterRoutes(api)

	// App info endpoint
	api.GET("", func(c *gin.Context) { c.PureJSON(http.StatusOK, appInfo) })
	api.GET("/info", func(c *gin.Context) { c.PureJSON(http.StatusOK, appInfo) })
	api.GET("/ping", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"data": "pong"}) })
	api.GET("/uptime", func(c *gin.Context) {
		uptimeMs := time.Since(a.cfgStartTime()).Milliseconds()
		c.JSON(http.StatusOK, gin.H{
			"timestamp": uptimeMs,
			"humanize":  humanizeDuration(time.Duration(uptimeMs) * time.Millisecond),
		})
	})

	api.GET("/like_this", func(c *gin.Context) {
		var opt models.OptionModel
		if err := db.Where("name = ?", "like").First(&opt).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				c.JSON(http.StatusOK, 0)
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"ok": 0, "code": http.StatusInternalServerError, "message": err.Error()})
			return
		}
		n, err := strconv.ParseInt(strings.TrimSpace(opt.Value), 10, 64)
		if err != nil {
			c.JSON(http.StatusOK, 0)
			return
		}
		c.JSON(http.StatusOK, n)
	})
	api.POST("/like_this", func(c *gin.Context) {
		ip := c.ClientIP()
		date := time.Now().Format("2006-01-02")
		key := fmt.Sprintf("mx:like_site:%s:%s", date, ip)
		set, err := rc.Raw().SetNX(c.Request.Context(), key, 1, 24*time.Hour).Result()
		if err != nil {
			routesLogger.Warn("like dedupe redis check failed",
				zap.String("ip", ip),
				zap.String("key", key),
				zap.Error(err),
			)
		}
		if err == nil && !set {
			c.JSON(http.StatusBadRequest, gin.H{"ok": 0, "code": http.StatusBadRequest, "message": "already liked today"})
			return
		}
		err = db.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "name"}},
			DoUpdates: clause.Assignments(map[string]interface{}{
				"value": gorm.Expr("CAST(value AS UNSIGNED) + 1"),
			}),
		}).Create(&models.OptionModel{
			Name:  "like",
			Value: "1",
		}).Error
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"ok": 0, "code": http.StatusInternalServerError, "message": err.Error()})
			return
		}
		c.Status(http.StatusNoContent)
	})

	cleanCache := func(c *gin.Context) {
		cfgSvc.Invalidate()
		deleted, err := middleware.PurgeHTTPCache(c.Request.Context(), rc.Raw())
		if err != nil {
			routesLogger.Error("purge http cache failed", zap.Error(err))
			c.JSON(http.StatusInternalServerError, gin.H{
				"ok":      0,
				"code":    http.StatusInternalServerError,
				"message": err.Error(),
			})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true, "deleted": deleted})
	}
	api.GET("/clean_cache", authMW, cleanCache)
	api.GET("/clean_catch", authMW, cleanCache) // legacy typo compatibility
	api.GET("/clean_redis", authMW, func(c *gin.Context) {
		if err := rc.Raw().FlushDB(c.Request.Context()).Err(); err != nil {
			routesLogger.Error("flush redis failed", zap.Error(err))
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})

	// Config
	appconfigs.NewHandler(cfgSvc, webhookSvc).RegisterRoutes(api, authMW)

	// Auth & User
	auth.NewHandler(auth.NewService(db)).RegisterRoutes(api, authMW)
	auth.NewOAuthHandler(db, cfgSvc).RegisterRoutes(api)
	authn.NewHandler(db).RegisterRoutes(api, authMW)
	user.NewHandler(user.NewService(db), cfgSvc, webhookSvc).RegisterRoutes(api, authMW)
	reader.NewHandler(db).RegisterRoutes(api, authMW)

	// Content
	postSvc := post.NewService(db)
	pageSvc := page.NewService(db)
	slugTrackerSvc := slugtracker.NewService(db)
	postSvc.SetSlugTracker(slugTrackerSvc)
	pageSvc.SetSlugTracker(slugTrackerSvc)

	post.NewHandler(postSvc, notifySvc, webhookSvc, macroSvc, a.hub).RegisterRoutes(api, authMW)
	note.NewHandler(note.NewService(db), notifySvc, webhookSvc, macroSvc, a.hub).RegisterRoutes(api, authMW)
	page.NewHandler(pageSvc, a.hub, webhookSvc, macroSvc).RegisterRoutes(api, authMW)
	recentlyHandler := recently.NewHandler(recently.NewService(db, rc.Raw()), cfgSvc, a.hub, webhookSvc)
	recentlyHandler.RegisterRoutes(api, authMW)
	draft.NewHandler(draft.NewService(db), webhookSvc).RegisterRoutes(api, authMW)

	// Taxonomy
	category.NewHandler(category.NewService(db), webhookSvc).RegisterRoutes(api, authMW)
	topic.NewHandler(topic.NewService(db), webhookSvc).RegisterRoutes(api, authMW)

	// Comments
	comment.NewHandler(
		comment.NewService(db),
		notifySvc,
		comment.WithLogger(a.logger),
		comment.WithHub(a.hub),
		comment.WithWebhook(webhookSvc),
		comment.WithRefCommentsChanged(recentlyHandler.NotifyCommentsChanged),
	).RegisterRoutes(api, authMW)

	// Extras
	say.NewHandler(say.NewService(db), a.hub, webhookSvc).RegisterRoutes(api, authMW)
	link.NewHandler(link.NewService(db, link.WithLogger(a.logger)), cfgSvc, a.hub, webhookSvc).RegisterRoutes(api, authMW)
	subscribe.NewHandler(subscribeSvc, cfgSvc, subscribe.WithLogger(a.logger)).RegisterRoutes(api, authMW)
	snippet.NewHandler(snippet.NewService(db), webhookSvc).RegisterRoutes(api, authMW)
	project.NewHandler(project.NewService(db), webhookSvc).RegisterRoutes(api, authMW)
	helper.NewHandler(db, cfgSvc).RegisterRoutes(api, authMW)
	activity.NewHandler(db, a.hub, webhookSvc).RegisterRoutes(api, authMW)
	metapreset.NewHandler(db).RegisterRoutes(api, authMW)
	serverlessHandler := serverless.NewHandler(db, a.hub, rc)
	serverlessHandler.RegisterRoutes(api, authMW)
	go func() {
		if err := serverlessHandler.EnsureBuiltIns(); err != nil {
			routesLogger.Warn("seed built-in functions failed", zap.Error(err))
		}
	}()
	dependency.NewHandler().RegisterRoutes(api, authMW)
	update.NewHandler().RegisterRoutes(api, authMW)
	debug.NewHandler(a.hub, serverlessHandler).RegisterRoutes(api, authMW)
	pty.NewHandler().RegisterRoutes(api, authMW)

	// Webhooks
	webhook.NewHandler(webhookSvc).RegisterRoutes(api, authMW)

	// Markdown import/export
	markdown.NewHandler(db, webhookSvc).RegisterRoutes(api, authMW)
	file.NewHandler(db, cfgSvc).RegisterRoutes(api, authMW)

	// Backups
	backup.NewHandler(db, cfgSvc, rc, backup.WithLogger(a.logger), backup.WithWebhook(webhookSvc), backup.WithHub(a.hub)).RegisterRoutes(api, authMW)

	// Analytics (admin)
	analyze.NewHandler(db).RegisterRoutes(api, authMW)

	// Options (key-value store)
	option.NewHandler(db, cfgSvc, webhookSvc).RegisterRoutes(api, authMW)

	// Slug tracker (admin + public redirect)
	slugtracker.NewHandler(slugTrackerSvc).RegisterRoutes(api, authMW)

	// Cron task management (admin)
	crontask.NewHandler(a.sched, taskSvc).RegisterRoutes(api, authMW)

	// Search
	search2.NewHandler(searchSvc).RegisterRoutes(api, authMW)

	// WebSocket gateway
	gateway.RegisterRoutes(root, a.hub)
	api.GET("/gateway/stats", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{
			"public": a.hub.ClientCount(gateway.RoomPublic),
			"admin":  a.hub.ClientCount(gateway.RoomAdmin),
			"total":  a.hub.ClientCount(""),
		})
	})

	aiSvc := ai.NewService(db, cfgSvc, taskSvc)
	notifySvc.SetSummaryHook(aiSvc.AutoGenerateSummary)
	ai.NewHandler(aiSvc).RegisterRoutes(api, authMW)
}

func httpCacheSkipPaths(apiPrefix string) []string {
	p := strings.TrimSuffix(strings.TrimSpace(apiPrefix), "/")
	if p == "" {
		p = "/api/v2"
	}
	return []string{
		p + "/uptime",
		p + "/like_this",
		// GET but mutating: a cached response would swallow other visitors' votes.
		p + "/recently/attitude/*",
		p + "/shorthand/attitude/*",
		p + "/clean_cache",
		p + "/clean_catch",
		p + "/clean_redis",
		p + "/server-time",
		p + "/search",
		p + "/search/",
		p + "/search/type/*",
		p + "/master/allow-login",
		p + "/master/check_logged",
		p + "/user/allow-login",
		p + "/user/check_logged",
		p + "/owner/allow-login",
		p + "/owner/check_logged",
	}
}
