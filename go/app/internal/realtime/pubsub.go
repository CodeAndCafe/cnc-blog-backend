package realtime

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
)

const (
	// ChannelComments is the Redis Pub/Sub channel for live blog comment updates.
	ChannelComments = "cnc:v1:pubsub:comments"
	// ChannelNotifications is the Redis Pub/Sub channel for per-user notification events.
	ChannelNotifications = "cnc:v1:pubsub:notifications"
	// ChannelChat is the Redis Pub/Sub channel for per-user chat & call events.
	ChannelChat = "cnc:v1:pubsub:chat"
	// ChannelPresence is the Redis Pub/Sub channel for foreground presence updates.
	ChannelPresence = "cnc:v1:pubsub:presence"
	// ChannelCacheInvalidate is the Redis Pub/Sub channel for cross-instance L1 cache eviction.
	ChannelCacheInvalidate = "cnc:v1:pubsub:cache"
	// ChannelJWTRevoked is the Redis Pub/Sub channel for cross-instance JWT jti revocation sync.
	ChannelJWTRevoked = "cnc:v1:pubsub:jwt_revoked"
	// ChannelMinigame is the Redis Pub/Sub channel for live minigame room state updates.
	ChannelMinigame = "cnc:v1:pubsub:minigame"

	pubsubOutboxCapacity   = 2048
	pubsubPublishBatchMax  = 64
	pubsubPublishTimeout   = 1 * time.Second
	pubsubReconnectBackoff = 1 * time.Second
)

type pubsubOutbound struct {
	channel string
	data    []byte
}

type pubsubOutboundEnvelope struct {
	InstanceID      string     `json:"instanceId"`
	RecipientUserID *uuid.UUID `json:"recipientUserId,omitempty"`
	Payload         any        `json:"payload"`
}

type pubsubEnvelope struct {
	InstanceID      string          `json:"instanceId"`
	RecipientUserID *uuid.UUID      `json:"recipientUserId,omitempty"`
	Payload         json.RawMessage `json:"payload"`
}

// InstanceID returns this hub's unique instance identifier used for echo suppression.
func (h *RealtimeHub) InstanceID() string {
	if h == nil {
		return ""
	}
	return h.instanceID
}

// StartRedisBridge starts the background Redis Pub/Sub fan-out publisher and subscriber loops.
// Idempotent; stops cleanly when ctx cancels or TriggerShutdown is called.
func (h *RealtimeHub) StartRedisBridge(ctx context.Context, c *redisclient.Client) {
	if h == nil || c == nil || c.Raw() == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}

	h.bridgeOnce.Do(func() {
		h.redis = c
		h.outbox = make(chan pubsubOutbound, pubsubOutboxCapacity)
		h.bridgeActive.Store(true)

		bridgeCtx, cancelBridge := context.WithCancel(ctx)
		go func() {
			select {
			case <-h.shutdownCh:
				cancelBridge()
			case <-bridgeCtx.Done():
			}
		}()

		go h.runPubSubPublisher(bridgeCtx)
		go h.runPubSubSubscriber(bridgeCtx, cancelBridge)
	})
}

func (h *RealtimeHub) enqueuePubSub(channel string, recipientUserID *uuid.UUID, payload any) {
	if h == nil || !h.bridgeActive.Load() {
		return
	}
	var recipCopy *uuid.UUID
	if recipientUserID != nil {
		cp := *recipientUserID
		recipCopy = &cp
	}
	envBytes, err := json.Marshal(pubsubOutboundEnvelope{
		InstanceID:      h.instanceID,
		RecipientUserID: recipCopy,
		Payload:         payload,
	})
	if err != nil {
		slog.Warn("Failed marshaling Pub/Sub envelope", "channel", channel, "error", err)
		return
	}
	select {
	case h.outbox <- pubsubOutbound{channel: channel, data: envBytes}:
	default:
		slog.Warn("Pub/Sub outbox full; dropping cross-instance event", "channel", channel)
	}
}

func (h *RealtimeHub) runPubSubPublisher(ctx context.Context) {
	raw := h.redis.Raw()
	batch := make([]pubsubOutbound, 0, pubsubPublishBatchMax)
	for {
		select {
		case <-ctx.Done():
			return
		case first := <-h.outbox:
			batch = append(batch[:0], first)
		drain:
			for len(batch) < pubsubPublishBatchMax {
				select {
				case next := <-h.outbox:
					batch = append(batch, next)
				default:
					break drain
				}
			}

			pubCtx, cancel := context.WithTimeout(ctx, pubsubPublishTimeout)
			if len(batch) == 1 {
				if err := raw.Publish(pubCtx, batch[0].channel, batch[0].data).Err(); err != nil && ctx.Err() == nil {
					slog.Warn("Redis Pub/Sub publish failed", "channel", batch[0].channel, "error", err)
				}
			} else {
				pipe := raw.Pipeline()
				for i := range batch {
					pipe.Publish(pubCtx, batch[i].channel, batch[i].data)
				}
				if _, err := pipe.Exec(pubCtx); err != nil && ctx.Err() == nil {
					slog.Warn("Redis Pub/Sub pipelined publish failed", "count", len(batch), "error", err)
				}
			}
			cancel()
		}
	}
}

func (h *RealtimeHub) runPubSubSubscriber(ctx context.Context, _ context.CancelFunc) {
	raw := h.redis.Raw()
	channels := []string{
		ChannelComments,
		ChannelNotifications,
		ChannelChat,
		ChannelPresence,
		ChannelCacheInvalidate,
		ChannelJWTRevoked,
		ChannelMinigame,
	}

	defer h.pubsubConnected.Store(false)

	for {
		if ctx.Err() != nil {
			return
		}

		pubsub := raw.Subscribe(ctx, channels...)
		if _, err := pubsub.Receive(ctx); err != nil {
			h.pubsubConnected.Store(false)
			_ = pubsub.Close()
			if ctx.Err() != nil {
				return
			}
			slog.Warn("Redis Pub/Sub subscribe failed; retrying", "error", err)
			if !waitBackoff(ctx, pubsubReconnectBackoff) {
				return
			}
			continue
		}

		h.pubsubConnected.Store(true)
		h.dispatchPubSubReconnect()

	readLoop:
		for {
			msg, err := pubsub.ReceiveMessage(ctx)
			if err != nil {
				h.pubsubConnected.Store(false)
				_ = pubsub.Close()
				if ctx.Err() != nil {
					return
				}
				slog.Warn("Redis Pub/Sub connection dropped; reconnecting", "error", err)
				break readLoop
			}
			h.handlePubSubMessage(msg.Channel, msg.Payload)
		}

		if !waitBackoff(ctx, pubsubReconnectBackoff) {
			return
		}
	}
}

func waitBackoff(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (h *RealtimeHub) handlePubSubMessage(channel, data string) {
	var env pubsubEnvelope
	if err := json.Unmarshal([]byte(data), &env); err != nil {
		slog.Warn("Invalid Redis Pub/Sub envelope", "channel", channel, "error", err)
		return
	}
	if env.InstanceID == "" || env.InstanceID == h.instanceID {
		return
	}

	switch channel {
	case ChannelComments:
		var ev CommentStreamEvent
		if err := json.Unmarshal(env.Payload, &ev); err != nil {
			slog.Warn("Invalid Pub/Sub comment payload", "error", err)
			return
		}
		h.comments.publishKey(ev.PostID, ev)

	case ChannelNotifications:
		if env.RecipientUserID == nil {
			return
		}
		var ev NotificationStreamEvent
		if err := json.Unmarshal(env.Payload, &ev); err != nil {
			slog.Warn("Invalid Pub/Sub notification payload", "error", err)
			return
		}
		ev.RecipientUserID = *env.RecipientUserID
		h.notifications.publishKey(ev.RecipientUserID, ev)

	case ChannelChat:
		if env.RecipientUserID == nil {
			return
		}
		var ev ChatStreamEvent
		if err := json.Unmarshal(env.Payload, &ev); err != nil {
			slog.Warn("Invalid Pub/Sub chat payload", "error", err)
			return
		}
		ev.RecipientUserID = *env.RecipientUserID
		h.recordCallActivityIfRelevant(ev.Kind)
		h.chat.publishKey(ev.RecipientUserID, ev)

	case ChannelPresence:
		if env.RecipientUserID == nil {
			return
		}
		var ev PresenceStreamEvent
		if err := json.Unmarshal(env.Payload, &ev); err != nil {
			slog.Warn("Invalid Pub/Sub presence payload", "error", err)
			return
		}
		ev.RecipientUserID = *env.RecipientUserID
		if ev.OnlineClients == nil {
			ev.OnlineClients = []string{}
		}
		h.presence.publishKey(ev.RecipientUserID, ev)

	case ChannelCacheInvalidate:
		var ev CacheInvalidationEvent
		if err := json.Unmarshal(env.Payload, &ev); err != nil {
			slog.Warn("Invalid Pub/Sub cache invalidation payload", "error", err)
			return
		}
		h.dispatchCacheInvalidation(ev)

	case ChannelJWTRevoked:
		var ev JWTRevocationEvent
		if err := json.Unmarshal(env.Payload, &ev); err != nil {
			slog.Warn("Invalid Pub/Sub JWT revocation payload", "error", err)
			return
		}
		h.dispatchJWTRevocation(ev)

	case ChannelMinigame:
		var ev MinigameRoomEvent
		if err := json.Unmarshal(env.Payload, &ev); err != nil {
			slog.Warn("Invalid Pub/Sub minigame payload", "error", err)
			return
		}
		h.minigame.publishKey(ev.RoomID, ev)
	}
}
