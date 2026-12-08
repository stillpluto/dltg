package nativehost

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	// HostName 是 Chrome Native Messaging Host 的固定标识名。
	HostName = "com.pluto.dltg"

	// DefaultExtensionID 由 extensions/chrome/manifest.json 中的固定公钥派生。
	DefaultExtensionID = "ainlhncehlmdlegipeaanojomjfilnga"
)

type nativeManifest struct {
	Name           string   `json:"name"`
	Description    string   `json:"description"`
	Path           string   `json:"path"`
	Type           string   `json:"type"`
	AllowedOrigins []string `json:"allowed_origins"`
}

// DeriveExtensionID 根据 Chrome manifest.json 中的 Base64 DER 公钥计算 32 位扩展 ID。
func DeriveExtensionID(base64DERKey string) (string, error) {
	cleaned := strings.TrimSpace(base64DERKey)
	if cleaned == "" {
		return "", errors.New("extension public key must not be empty")
	}
	der, err := base64.StdEncoding.DecodeString(cleaned)
	if err != nil {
		return "", fmt.Errorf("decode base64 DER public key: %w", err)
	}
	if len(der) == 0 {
		return "", errors.New("decoded public key is empty")
	}
	sum := sha256.Sum256(der)
	var b strings.Builder
	b.Grow(32)
	for _, v := range sum[:16] {
		b.WriteByte('a' + (v >> 4))
		b.WriteByte('a' + (v & 0x0f))
	}
	return b.String(), nil
}

// ValidateExtensionID 校验 Chrome 扩展 ID 格式（32 位小写 a-p 字符）。
func ValidateExtensionID(id string) error {
	id = strings.TrimSpace(id)
	if len(id) != 32 {
		return fmt.Errorf("invalid extension id %q: must be 32 characters", id)
	}
	for i := 0; i < len(id); i++ {
		if id[i] < 'a' || id[i] > 'p' {
			return fmt.Errorf("invalid extension id %q: character %q out of range a-p", id, id[i])
		}
	}
	return nil
}

// ManifestPath 返回 macOS 下指定浏览器的 NativeMessagingHosts manifest 文件路径。
func ManifestPath(browser string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	b := strings.ToLower(strings.TrimSpace(browser))
	if b == "" {
		b = "chrome"
	}

	var relDir string
	switch b {
	case "chrome":
		relDir = filepath.Join("Library", "Application Support", "Google", "Chrome", "NativeMessagingHosts")
	case "chromium":
		relDir = filepath.Join("Library", "Application Support", "Chromium", "NativeMessagingHosts")
	case "brave":
		relDir = filepath.Join("Library", "Application Support", "BraveSoftware", "Brave-Browser", "NativeMessagingHosts")
	case "edge":
		relDir = filepath.Join("Library", "Application Support", "Microsoft Edge", "NativeMessagingHosts")
	case "arc":
		relDir = filepath.Join("Library", "Application Support", "Arc", "User Data", "NativeMessagingHosts")
	default:
		return "", fmt.Errorf("unsupported browser %q: must be chrome, chromium, brave, edge, or arc", browser)
	}
	return filepath.Join(home, relDir, HostName+".json"), nil
}

// BuildManifest 构造 NativeMessagingHosts JSON 配置字节内容。
func BuildManifest(binPath string, extensionIDs []string) ([]byte, error) {
	binPath = strings.TrimSpace(binPath)
	if binPath == "" || !filepath.IsAbs(binPath) {
		return nil, fmt.Errorf("binary path must be absolute: %q", binPath)
	}

	seen := make(map[string]struct{}, len(extensionIDs))
	origins := make([]string, 0, len(extensionIDs))
	for _, raw := range extensionIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if err := ValidateExtensionID(id); err != nil {
			return nil, err
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		origins = append(origins, "chrome-extension://"+id+"/")
	}
	if len(origins) == 0 {
		return nil, errors.New("at least one valid extension id is required")
	}

	m := nativeManifest{
		Name:           HostName,
		Description:    "dltg local Telegram proxy native messaging host",
		Path:           binPath,
		Type:           "stdio",
		AllowedOrigins: origins,
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal native messaging manifest: %w", err)
	}
	return append(data, '\n'), nil
}

// InstallManifest 为指定浏览器生成并原子写入 NativeMessagingHosts manifest。
func InstallManifest(browser, binPath string, extensionIDs []string) (string, error) {
	targetPath, err := ManifestPath(browser)
	if err != nil {
		return "", err
	}
	data, err := BuildManifest(binPath, extensionIDs)
	if err != nil {
		return "", err
	}

	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create NativeMessagingHosts directory %q: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, "."+HostName+"-*.json.tmp")
	if err != nil {
		return "", fmt.Errorf("create temp manifest: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("chmod temp manifest: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("write temp manifest: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close temp manifest: %w", err)
	}
	if err := os.Rename(tmpName, targetPath); err != nil {
		return "", fmt.Errorf("install manifest %q: %w", targetPath, err)
	}
	cleanup = false
	return targetPath, nil
}

// UninstallManifest 删除指定浏览器的 NativeMessagingHosts manifest（不存在时幂等成功）。
func UninstallManifest(browser string) (string, error) {
	targetPath, err := ManifestPath(browser)
	if err != nil {
		return "", err
	}
	if err := os.Remove(targetPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("remove manifest %q: %w", targetPath, err)
	}
	return targetPath, nil
}
