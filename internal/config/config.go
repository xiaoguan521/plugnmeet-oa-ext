package config

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Server    ServerConfig    `yaml:"server"`
	Meeting   MeetingConfig   `yaml:"meeting"`
	Admin     AdminConfig     `yaml:"admin"`
	PlugNmeet PlugNmeetConfig `yaml:"plugnmeet"`
	Redis     RedisConfig     `yaml:"redis"`
	OA        OAConfig        `yaml:"oa"`
}

type AdminConfig struct {
	Enabled    bool          `yaml:"enabled"`
	Username   string        `yaml:"username"`
	Password   string        `yaml:"password"`
	SessionTTL time.Duration `yaml:"session_ttl"`
}

type MeetingConfig struct {
	// SingleActiveRoomPerHost limits each host to at most one active meeting at a time.
	// Defaults to true when omitted.
	SingleActiveRoomPerHost *bool `yaml:"single_active_room_per_host"`
	// HostConflictAction controls behavior when SingleActiveRoomPerHost detects
	// an active room for the same host: "rejoin" (default, re-issue join token
	// for the existing room) or "block" (return HOST_HAS_ACTIVE_MEETING).
	HostConflictAction string `yaml:"host_conflict_action"`
	// MobilePasscode enables POST /ext/client/meeting/mobile-create when non-empty.
	// Supports plaintext or "sha256:<64-hex>" format.
	MobilePasscode string `yaml:"mobile_passcode"`
}

func (m MeetingConfig) IsSingleActiveRoomPerHost() bool {
	if m.SingleActiveRoomPerHost == nil {
		return true
	}
	return *m.SingleActiveRoomPerHost
}

func (m MeetingConfig) GetHostConflictAction() string {
	v := strings.ToLower(strings.TrimSpace(m.HostConflictAction))
	if v == "" {
		return "rejoin"
	}
	return v
}

type ServerConfig struct {
	Listen string `yaml:"listen"`
}

type PlugNmeetConfig struct {
	InternalURL   string        `yaml:"internal_url"`
	PublicBaseURL string        `yaml:"public_base_url"`
	APIKey        string        `yaml:"api_key"`
	Secret        string        `yaml:"secret"`
	Timeout       time.Duration `yaml:"timeout"`
}

type RedisConfig struct {
	Addr      string        `yaml:"addr"`
	Password  string        `yaml:"password"`
	DB        int           `yaml:"db"`
	KeyPrefix string        `yaml:"key_prefix"`
	TTL       time.Duration `yaml:"ttl"`
}

type OAConfig struct {
	OrgMode              string         `yaml:"org_mode"`
	OrgAPIURL            string         `yaml:"org_api_url"`
	JBY                  JBYOrgConfig   `yaml:"jby"`
	InviteMode           string         `yaml:"invite_mode"` // "hook" (default) | "jby_push"
	JBYPush              JBYPushConfig  `yaml:"jby_push"`
	DefaultInviteHookURL string         `yaml:"default_invite_hook_url"`
	AllowedHookHosts     []string       `yaml:"allowed_hook_hosts"`
	AuthHeaderName       string         `yaml:"auth_header_name"`
	AuthHeaderValue      string         `yaml:"auth_header_value"`
	Timeout              time.Duration  `yaml:"timeout"`
	InsecureSkipVerify   bool           `yaml:"insecure_skip_verify"`
}

type JBYPushConfig struct {
	SendTo    string `yaml:"send_to"`
	SendTitle string `yaml:"send_title"`
	SendType  string `yaml:"send_type"`
	SendZXBM  string `yaml:"send_zxbm"`
}

type JBYOrgConfig struct {
	TxlcxURL          string `yaml:"txlcx_url"`
	GroupSearchURL    string `yaml:"group_search_url"`
	JGBH              string `yaml:"jgbh"`
	ZXBM              string `yaml:"zxbm"`
	Client            string `yaml:"client"`
	Channel           string `yaml:"channel"`
	FFBM              string `yaml:"ffbm"`
	DefaultDeptIDs    string `yaml:"default_deptids"`
	DefaultRoles      string `yaml:"default_roles"`
	DefaultMainDeptID string `yaml:"default_main_deptid"`
	DefaultUserID     int64  `yaml:"default_userid"`
}

func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", path, err)
	}

	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse config %q: %w", path, err)
	}

	cfg.applyDefaults()
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) applyDefaults() {
	if c.Server.Listen == "" {
		c.Server.Listen = ":8090"
	}
	c.Meeting.HostConflictAction = c.Meeting.GetHostConflictAction()
	c.Admin.Username = strings.TrimSpace(c.Admin.Username)
	if c.Admin.SessionTTL <= 0 {
		c.Admin.SessionTTL = 8 * time.Hour
	}
	c.PlugNmeet.InternalURL = strings.TrimRight(c.PlugNmeet.InternalURL, "/")
	c.PlugNmeet.PublicBaseURL = strings.TrimRight(c.PlugNmeet.PublicBaseURL, "/")
	if c.PlugNmeet.Timeout <= 0 {
		c.PlugNmeet.Timeout = 10 * time.Second
	}
	if c.Redis.KeyPrefix == "" {
		c.Redis.KeyPrefix = "oa_ext:room:"
	}
	if c.Redis.TTL <= 0 {
		c.Redis.TTL = 24 * time.Hour
	}
	if c.OA.Timeout <= 0 {
		c.OA.Timeout = 5 * time.Second
	}
	c.OA.OrgMode = strings.ToLower(strings.TrimSpace(c.OA.OrgMode))
	if c.OA.OrgMode == "" {
		c.OA.OrgMode = "generic"
	}
	if c.OA.OrgMode == "jby" {
		if c.OA.JBY.Client == "" {
			c.OA.JBY.Client = "4"
		}
		if c.OA.JBY.ZXBM == "" {
			c.OA.JBY.ZXBM = c.OA.JBY.JGBH
		}
	}
	c.OA.InviteMode = strings.ToLower(strings.TrimSpace(c.OA.InviteMode))
	if c.OA.InviteMode == "" {
		c.OA.InviteMode = "hook"
	}
	if c.OA.InviteMode == "jby_push" {
		if c.OA.JBYPush.SendTitle == "" {
			c.OA.JBYPush.SendTitle = "视频会议"
		}
		if c.OA.JBYPush.SendType == "" {
			c.OA.JBYPush.SendType = "txt"
		}
		if c.OA.JBYPush.SendZXBM == "" {
			c.OA.JBYPush.SendZXBM = c.OA.JBY.ZXBM
		}
	}
}

func (c *Config) validate() error {
	if action := c.Meeting.GetHostConflictAction(); action != "rejoin" && action != "block" {
		return fmt.Errorf("config: meeting.host_conflict_action must be 'rejoin' or 'block', got %q", c.Meeting.HostConflictAction)
	}
	if c.PlugNmeet.InternalURL == "" {
		return errors.New("config: plugnmeet.internal_url is required")
	}
	if c.PlugNmeet.APIKey == "" || c.PlugNmeet.Secret == "" {
		return errors.New("config: plugnmeet.api_key and plugnmeet.secret are required")
	}
	if c.Admin.Enabled {
		if c.Admin.Username == "" || c.Admin.Password == "" {
			return errors.New("config: admin.username and admin.password are required when admin.enabled is true")
		}
	}
	if c.Redis.Addr == "" {
		return errors.New("config: redis.addr is required")
	}
	return nil
}
