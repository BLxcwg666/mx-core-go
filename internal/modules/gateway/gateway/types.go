package gateway

import (
	"sync"
	"time"

	"github.com/mx-space/core/internal/modules/gateway/webhook"
	pkgredis "github.com/mx-space/core/internal/pkg/redis"
	socketio "github.com/zishang520/socket.io/v2/socket"
	"go.uber.org/zap"
)

const (
	RoomAdmin       = "admin"
	RoomPublic      = "public"
	namespaceAdmin  = "/admin"
	namespaceWeb    = "/web"
	redisChanAdmin  = "mx:gateway:admin"
	redisChanPublic = "mx:gateway:public"

	redisKeyMaxOnlineCount      = "mx:max_online_count"
	redisKeyMaxOnlineCountTotal = "mx:max_online_count:total"
	eventVisitorOnline          = "VISITOR_ONLINE"
	eventVisitorOffline         = "VISITOR_OFFLINE"
	eventActivityLeavePresence  = "ACTIVITY_LEAVE_PRESENCE"

	messageJoin       = "join"
	messageLeave      = "leave"
	messageUpdateSID  = "updateSid"
	messageUpdateLang = "updateLang"

	nativeLogSnapshotChunkSize = 32 * 1024
	onlineStatsFlushDelay      = time.Second
)

// Message is the envelope used by hub broadcasts and Redis fan-out.
type Message struct {
	Event   string      `json:"event"`
	Payload interface{} `json:"payload"`
	Code    *int        `json:"code,omitempty"`
	Room    string      `json:"room,omitempty"`
	// Origin identifies the publishing process so its own Redis echo is not delivered twice.
	Origin string `json:"origin,omitempty"`
}

type gatewayPayload struct {
	Type string      `json:"type"`
	Data interface{} `json:"data"`
	Code *int        `json:"code,omitempty"`
}

type clientMeta struct {
	sid       string
	room      string
	sessionID string
}

type adminLogSubscription struct {
	streamID int
	stopCh   chan struct{}
}

// Hub manages socket.io namespaces and cluster fan-out.
type Hub struct {
	mu sync.RWMutex

	sidRoom            map[string]string
	sidSession         map[string]string
	sidIdentity        map[string]string
	roomCount          map[string]int
	publicSessionCount map[string]int
	sidJoinedRooms     map[string]map[string]struct{}
	joinedRoomCount    map[string]int

	logSubMu sync.Mutex
	logSubs  map[string]adminLogSubscription

	onlineStatsMu           sync.Mutex
	onlineStatsTimer        *time.Timer
	onlineStatsPendingMax   int
	onlineStatsPendingTotal int64

	broadcast  chan Message
	register   chan clientMeta
	unregister chan clientMeta

	instanceID          string
	rc                  *pkgredis.Client
	logger              *zap.Logger
	sio                 *socketio.Server
	adminTokenValidator func(string) bool
	webhook             *webhook.Service
}
