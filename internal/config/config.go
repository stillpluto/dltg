package config

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

const (
	DefaultListen          = "127.0.0.1:18787"
	DefaultMaxMediaBytes   = 50 * 1024 * 1024 // 50 MiB
	DefaultIntervalSeconds = 2
	DefaultBurst           = 5
	DefaultQueueCapacity   = 32
	MinTokenLen            = 16
)

// Config 描述 dltg 的完整本地运行配置。
type Config struct {
	Listen        string          `toml:"listen"`
	AuthToken     string          `toml:"auth_token"`
	MaxMediaBytes int64           `toml:"max_media_bytes"`
	Telegram      TelegramConfig  `toml:"telegram"`
	Target        TargetConfig    `toml:"target"`
	RateLimit     RateLimitConfig `toml:"rate_limit"`
}

// TelegramConfig 保存 MTProto 客户端凭证、代理与会话路径。
type TelegramConfig struct {
	APIID       int    `toml:"api_id"`
	APIHash     string `toml:"api_hash"`
	ProxyURL    string `toml:"proxy_url"`
	SessionPath string `toml:"session_path"`
}

// TargetConfig 保存预先绑定并二次确认的唯一接收账号。
type TargetConfig struct {
	UserID           int64  `toml:"user_id"`
	AccessHash       int64  `toml:"access_hash"`
	UsernameSnapshot string `toml:"username_snapshot"`
	DisplayName      string `toml:"display_name"`
}

// RateLimitConfig 控制串行发送令牌桶与队列容量。
type RateLimitConfig struct {
	IntervalSeconds int `toml:"interval_seconds"`
	Burst           int `toml:"burst"`
	QueueCapacity   int `toml:"queue_capacity"`
}

// Default 返回带安全默认值的配置模板。
func Default() (*Config, error) {
	sessionPath, err := DefaultSessionPath()
	if err != nil {
		return nil, err
	}
	return &Config{
		Listen:        DefaultListen,
		MaxMediaBytes: DefaultMaxMediaBytes,
		Telegram: TelegramConfig{
			SessionPath: sessionPath,
		},
		RateLimit: RateLimitConfig{
			IntervalSeconds: DefaultIntervalSeconds,
			Burst:           DefaultBurst,
			QueueCapacity:   DefaultQueueCapacity,
		},
	}, nil
}

// DefaultConfigPath 返回默认配置文件路径 ~/.config/dltg/config.toml。
func DefaultConfigPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".config", "dltg", "config.toml"), nil
}

// DefaultSessionPath 返回默认会话文件路径 ~/.local/share/dltg/session.json。
func DefaultSessionPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".local", "share", "dltg", "session.json"), nil
}

// DefaultLockPath 根据 sessionPath 推导同目录下的排他锁文件路径。
func DefaultLockPath(sessionPath string) string {
	dir := filepath.Dir(sessionPath)
	return filepath.Join(dir, "session.lock")
}

// DefaultLogDir 返回 macOS LaunchAgent 默认日志目录 ~/Library/Logs/dltg。
func DefaultLogDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, "Library", "Logs", "dltg"), nil
}

// ResolveConfigPath 按优先级解析配置文件路径：显式参数 -> 环境变量 DLTG_CONFIG -> 默认路径。
func ResolveConfigPath(explicit string) (string, error) {
	if p := strings.TrimSpace(explicit); p != "" {
		return ExpandHome(p)
	}
	if p := strings.TrimSpace(os.Getenv("DLTG_CONFIG")); p != "" {
		return ExpandHome(p)
	}
	return DefaultConfigPath()
}

// ExpandHome 将 ~/ 前缀展开为当前用户主目录。
func ExpandHome(path string) (string, error) {
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home directory: %w", err)
		}
		if path == "~" {
			return home, nil
		}
		return filepath.Join(home, path[2:]), nil
	}
	return path, nil
}

// Load 从磁盘读取并填充默认值，同时校验路径字段展开。
func Load(path string) (*Config, error) {
	expanded, err := ExpandHome(path)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(expanded)
	if err != nil {
		return nil, err
	}
	cfg, err := Default()
	if err != nil {
		return nil, err
	}
	if err := toml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parse config %q: %w", expanded, err)
	}
	if err := cfg.ApplyDefaults(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// ApplyDefaults 补全零值字段并展开路径。
func (c *Config) ApplyDefaults() error {
	if strings.TrimSpace(c.Listen) == "" {
		c.Listen = DefaultListen
	}
	if c.MaxMediaBytes <= 0 {
		c.MaxMediaBytes = DefaultMaxMediaBytes
	}
	if strings.TrimSpace(c.Telegram.SessionPath) == "" {
		sp, err := DefaultSessionPath()
		if err != nil {
			return err
		}
		c.Telegram.SessionPath = sp
	} else {
		sp, err := ExpandHome(c.Telegram.SessionPath)
		if err != nil {
			return err
		}
		c.Telegram.SessionPath = sp
	}
	if c.RateLimit.IntervalSeconds <= 0 {
		c.RateLimit.IntervalSeconds = DefaultIntervalSeconds
	}
	if c.RateLimit.Burst <= 0 {
		c.RateLimit.Burst = DefaultBurst
	}
	if c.RateLimit.QueueCapacity <= 0 {
		c.RateLimit.QueueCapacity = DefaultQueueCapacity
	}
	return nil
}

// ValidateTelegramAndProxy 校验 Telegram 基础凭证与代理格式（login 与 serve 共用）。
func (c *Config) ValidateTelegramAndProxy() error {
	if c.Telegram.APIID <= 0 {
		return errors.New("telegram.api_id must be a positive integer")
	}
	if strings.TrimSpace(c.Telegram.APIHash) == "" {
		return errors.New("telegram.api_hash must not be empty")
	}
	if strings.TrimSpace(c.Telegram.SessionPath) == "" {
		return errors.New("telegram.session_path must not be empty")
	}
	if err := ValidateProxyURL(c.Telegram.ProxyURL); err != nil {
		return err
	}
	return nil
}

// ValidateForServe 在启动守护进程前执行完整安全与参数校验。
func (c *Config) ValidateForServe() error {
	if err := ValidateListen(c.Listen); err != nil {
		return err
	}
	if len(strings.TrimSpace(c.AuthToken)) < MinTokenLen {
		return fmt.Errorf("auth_token must be at least %d characters", MinTokenLen)
	}
	if err := c.ValidateTelegramAndProxy(); err != nil {
		return err
	}
	if c.Target.UserID <= 0 {
		return errors.New("target.user_id must be pinned (run `dltg login` or `dltg target set` first)")
	}
	if c.MaxMediaBytes <= 0 {
		return errors.New("max_media_bytes must be positive")
	}
	if c.RateLimit.IntervalSeconds <= 0 || c.RateLimit.Burst <= 0 || c.RateLimit.QueueCapacity <= 0 {
		return errors.New("rate_limit parameters must be positive")
	}
	return nil
}

// ValidateListen 强制限制监听地址必须为本机回环或本地 Unix Domain Socket。
func ValidateListen(listen string) error {
	listen = strings.TrimSpace(listen)
	if listen == "" {
		return errors.New("listen address must not be empty")
	}
	if strings.HasPrefix(listen, "unix://") {
		sockPath := strings.TrimPrefix(listen, "unix://")
		if sockPath == "" || !filepath.IsAbs(sockPath) {
			return fmt.Errorf("unix socket path must be absolute: %q", listen)
		}
		if len(sockPath) >= 104 {
			return fmt.Errorf("unix socket path exceeds 103-byte macOS limit (%d bytes): %q", len(sockPath), sockPath)
		}
		return nil
	}
	host, portStr, err := net.SplitHostPort(listen)
	if err != nil {
		return fmt.Errorf("invalid listen address %q: %w", listen, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("invalid listen port in %q", listen)
	}
	switch strings.ToLower(host) {
	case "127.0.0.1", "::1", "localhost":
		return nil
	default:
		return fmt.Errorf("listen host %q is forbidden: only 127.0.0.1, ::1, localhost, or unix:// are allowed", host)
	}
}

// ValidateProxyURL 校验可选代理地址格式（支持空值、socks5://、socks5h://、http://）。
func ValidateProxyURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid telegram.proxy_url %q: %w", raw, err)
	}
	switch strings.ToLower(u.Scheme) {
	case "socks5", "socks5h", "http":
	default:
		return fmt.Errorf("unsupported proxy scheme %q: must be socks5, socks5h, or http", u.Scheme)
	}
	if u.Host == "" {
		return fmt.Errorf("proxy url %q missing host:port", raw)
	}
	if _, _, err := net.SplitHostPort(u.Host); err != nil {
		return fmt.Errorf("proxy url %q must specify host:port: %w", raw, err)
	}
	return nil
}

// CheckFilePermissions 确认敏感文件（配置/会话）仅对当前用户可读写（0600）。
func CheckFilePermissions(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	mode := info.Mode().Perm()
	if mode&0o077 != 0 {
		return fmt.Errorf("insecure permissions %04o on %q (expected 0600; run `chmod 600 %s`)", mode, path, path)
	}
	return nil
}

// SaveAtomic 以 0700 目录与 0600 文件权限原子持久化配置。
func SaveAtomic(path string, cfg *Config) error {
	expanded, err := ExpandHome(path)
	if err != nil {
		return err
	}
	if err := cfg.ApplyDefaults(); err != nil {
		return err
	}
	dir := filepath.Dir(expanded)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create config directory %q: %w", dir, err)
	}
	var buf bytes.Buffer
	enc := toml.NewEncoder(&buf)
	if err := enc.Encode(cfg); err != nil {
		return fmt.Errorf("encode config: %w", err)
	}

	tmp, err := os.CreateTemp(dir, ".config-*.toml.tmp")
	if err != nil {
		return fmt.Errorf("create temp config file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp config: %w", err)
	}
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp config: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp config: %w", err)
	}
	if err := os.Rename(tmpName, expanded); err != nil {
		return fmt.Errorf("rename config file: %w", err)
	}
	cleanup = false
	return nil
}

// GenerateToken 生成 32 字节（64 位十六进制）加密强随机 Bearer Token。
func GenerateToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate random token: %w", err)
	}
	return hex.EncodeToString(b), nil
}
