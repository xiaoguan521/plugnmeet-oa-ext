package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// RoomHookMeta stores per-meeting OA callback context in Redis.
type RoomHookMeta struct {
	RoomID        string `json:"room_id"`
	RoomSID       string `json:"room_sid,omitempty"`
	OAMeetingID   string `json:"oa_meeting_id,omitempty"`
	RoomTitle     string `json:"room_title,omitempty"`
	InviteHookURL string `json:"invite_hook_url,omitempty"`
	JGBH          string `json:"jgbh,omitempty"`
	PTURL         string `json:"pt_url,omitempty"`
	ShareCode     string `json:"share_code,omitempty"`
	CreatedBy            string           `json:"created_by,omitempty"`
	CreatedAt            int64            `json:"created_at"`
	EmptyTimeout         uint32           `json:"empty_timeout,omitempty"`
	VoluntarilyLeftUsers map[string]int64 `json:"voluntarily_left_users,omitempty"`
}

type RoomStore interface {
	SaveRoom(ctx context.Context, meta RoomHookMeta) error
	GetRoom(ctx context.Context, roomID string) (*RoomHookMeta, error)
}

type RedisRoomStore struct {
	client    *redis.Client
	keyPrefix string
	ttl       time.Duration
}

func NewRedisRoomStore(addr, password string, db int, keyPrefix string, ttl time.Duration) *RedisRoomStore {
	return &RedisRoomStore{
		client: redis.NewClient(&redis.Options{
			Addr:     addr,
			Password: password,
			DB:       db,
		}),
		keyPrefix: keyPrefix,
		ttl:       ttl,
	}
}

func (s *RedisRoomStore) Ping(ctx context.Context) error {
	return s.client.Ping(ctx).Err()
}

func (s *RedisRoomStore) Close() error {
	return s.client.Close()
}

func (s *RedisRoomStore) Client() *redis.Client {
	if s == nil {
		return nil
	}
	return s.client
}

func (s *RedisRoomStore) SaveRoom(ctx context.Context, meta RoomHookMeta) error {
	data, err := json.Marshal(meta)
	if err != nil {
		return fmt.Errorf("marshal room meta: %w", err)
	}
	return s.client.Set(ctx, s.keyPrefix+meta.RoomID, data, s.ttl).Err()
}

func (s *RedisRoomStore) GetRoom(ctx context.Context, roomID string) (*RoomHookMeta, error) {
	val, err := s.client.Get(ctx, s.keyPrefix+roomID).Bytes()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return nil, nil
		}
		return nil, err
	}
	var meta RoomHookMeta
	if err := json.Unmarshal(val, &meta); err != nil {
		return nil, fmt.Errorf("unmarshal room meta: %w", err)
	}
	return &meta, nil
}

func (s *RedisRoomStore) avatarKey(scope, userID string) string {
	if scope == "" {
		scope = "default"
	}
	return s.keyPrefix + "avatar:" + scope + ":" + userID
}

// GetUserAvatars fetches cached user avatars from Redis.
// Returned map only contains keys present in Redis (empty string means cached negative lookup).
func (s *RedisRoomStore) GetUserAvatars(ctx context.Context, scope string, userIDs []string) (map[string]string, error) {
	result := make(map[string]string)
	if s == nil || s.client == nil || len(userIDs) == 0 {
		return result, nil
	}
	keys := make([]string, len(userIDs))
	for i, uid := range userIDs {
		keys[i] = s.avatarKey(scope, uid)
	}
	vals, err := s.client.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, err
	}
	for i, v := range vals {
		if v == nil {
			continue
		}
		if str, ok := v.(string); ok {
			result[userIDs[i]] = str
		}
	}
	return result, nil
}

// SetUserAvatars writes a batch of user avatars (including empty negative entries) to Redis.
func (s *RedisRoomStore) SetUserAvatars(ctx context.Context, scope string, avatars map[string]string, ttl time.Duration) error {
	if s == nil || s.client == nil || len(avatars) == 0 {
		return nil
	}
	pipe := s.client.Pipeline()
	for uid, avatar := range avatars {
		if uid == "" {
			continue
		}
		pipe.Set(ctx, s.avatarKey(scope, uid), avatar, ttl)
	}
	_, err := pipe.Exec(ctx)
	return err
}
