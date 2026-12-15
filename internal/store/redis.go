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
	CreatedBy     string `json:"created_by,omitempty"`
	CreatedAt     int64  `json:"created_at"`
	EmptyTimeout  uint32 `json:"empty_timeout,omitempty"`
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
