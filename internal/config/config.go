package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const AppVersion = "1.4.3"

type KnownDevice struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	DeviceType string `json:"deviceType"`
	LastIP     string `json:"lastIp"`
	Port       int    `json:"port"`
	LastSeen   int64  `json:"lastSeen"`
}

type RemoteSettings struct {
	Enabled         bool   `json:"enabled"`
	Token           string `json:"token"`
	CustomURL       string `json:"customUrl"`
	TunnelAutoStart bool   `json:"tunnelAutoStart"`
}

type diskConfig struct {
	DestDir         string        `json:"destDir"`
	Port            int           `json:"port"`
	DeviceName      string        `json:"deviceName"`
	DeviceID        string        `json:"deviceId"`
	RemoteEnabled   *bool         `json:"remoteEnabled,omitempty"`
	RemoteToken     string        `json:"remoteToken,omitempty"`
	RemoteCustomURL string        `json:"remoteCustomUrl,omitempty"`
	TunnelAutoStart *bool         `json:"tunnelAutoStart,omitempty"`
	KnownDevices    []KnownDevice `json:"knownDevices,omitempty"`
}

type Config struct {
	mu              sync.RWMutex
	path            string
	DestDir         string
	Port            int
	configuredPort  int
	DeviceName      string
	DeviceID        string
	RemoteEnabled   bool
	RemoteToken     string
	RemoteCustomURL string
	TunnelAutoStart bool
	KnownDevices    []KnownDevice
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return hex.EncodeToString([]byte(time.Now().Format("20060102150405")))
	}
	return hex.EncodeToString(b)
}

func generateToken() string {
	// Compact, easy-to-verify URL-safe token (12 hex chars = 48 bits entropy, formatted cleanly)
	return "LB-" + strings.ToUpper(randomHex(6))
}

func DefaultDestDir() string {
	home := os.Getenv("USERPROFILE")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if home != "" {
		dir := filepath.Join(home, "Downloads", "LanBeam")
		if err := os.MkdirAll(dir, 0o755); err == nil {
			return dir
		}
	}
	wd, _ := os.Getwd()
	dir := filepath.Join(wd, "LanBeam")
	_ = os.MkdirAll(dir, 0o755)
	return dir
}

func Load(configPath string, overridePort int, overrideDest string) *Config {
	hostname, _ := os.Hostname()
	if hostname == "" {
		hostname = "Windows-PC"
	}
	cfg := &Config{
		path:          configPath,
		DestDir:       DefaultDestDir(),
		Port:          8765,
		DeviceName:    hostname,
		DeviceID:      "",
		RemoteEnabled: true,
		RemoteToken:   "",
		KnownDevices:  nil,
	}

	hadConfig := false
	needSave := false
	if data, err := os.ReadFile(configPath); err == nil {
		var dc diskConfig
		if json.Unmarshal(data, &dc) == nil {
			hadConfig = true
			if dc.DestDir != "" {
				cfg.DestDir = dc.DestDir
			}
			if dc.Port > 0 {
				cfg.Port = dc.Port
			}
			if dc.DeviceName != "" {
				cfg.DeviceName = dc.DeviceName
			}
			cfg.DeviceID = strings.TrimSpace(dc.DeviceID)
			if dc.RemoteEnabled != nil {
				cfg.RemoteEnabled = *dc.RemoteEnabled
			}
			cfg.RemoteToken = strings.TrimSpace(dc.RemoteToken)
			cfg.RemoteCustomURL = strings.TrimSpace(dc.RemoteCustomURL)
			if dc.TunnelAutoStart != nil {
				cfg.TunnelAutoStart = *dc.TunnelAutoStart
			}
			cfg.KnownDevices = dc.KnownDevices
		}
	}

	if cfg.DeviceID == "" {
		cfg.DeviceID = "pc-" + randomHex(6)
		needSave = true
	}
	if cfg.RemoteToken == "" {
		cfg.RemoteToken = generateToken()
		needSave = true
	}

	overridden := false
	if overridePort > 0 {
		cfg.Port = overridePort
		overridden = true
	}
	if overrideDest != "" {
		cfg.DestDir = overrideDest
		overridden = true
	}
	cfg.configuredPort = cfg.Port

	// Verify DestDir exists; fallback if external drive was unplugged
	if st, err := os.Stat(cfg.DestDir); err != nil || !st.IsDir() {
		cfg.DestDir = DefaultDestDir()
	}

	if (!hadConfig || needSave) && !overridden {
		_ = cfg.Save()
	}
	return cfg
}

func (c *Config) GetDestDir() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.DestDir
}

func (c *Config) SetDestDir(dir string) error {
	clean := filepath.Clean(dir)
	if err := os.MkdirAll(clean, 0o755); err != nil {
		return err
	}
	c.mu.Lock()
	c.DestDir = clean
	c.mu.Unlock()
	return c.Save()
}

func (c *Config) GetPort() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.Port
}

// SetRuntimePort updates the active listening port in memory (e.g. after automatic port fallback)
// without overwriting the user's configured default port on disk.
func (c *Config) SetRuntimePort(port int) {
	if port <= 0 || port > 65535 {
		return
	}
	c.mu.Lock()
	c.Port = port
	c.mu.Unlock()
}

func (c *Config) GetDeviceName() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.DeviceName
}

func (c *Config) GetDeviceID() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.DeviceID
}

func (c *Config) GetRemoteSettings() RemoteSettings {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return RemoteSettings{
		Enabled:         c.RemoteEnabled,
		Token:           c.RemoteToken,
		CustomURL:       c.RemoteCustomURL,
		TunnelAutoStart: c.TunnelAutoStart,
	}
}

func (c *Config) UpdateRemoteSettings(enabled *bool, customURL *string, regenerateToken bool) (RemoteSettings, error) {
	return c.UpdateRemoteSettingsEx(enabled, customURL, nil, regenerateToken)
}

func (c *Config) UpdateRemoteSettingsEx(enabled *bool, customURL *string, tunnelAutoStart *bool, regenerateToken bool) (RemoteSettings, error) {
	c.mu.Lock()
	if enabled != nil {
		c.RemoteEnabled = *enabled
	}
	if customURL != nil {
		c.RemoteCustomURL = strings.TrimSpace(*customURL)
	}
	if tunnelAutoStart != nil {
		c.TunnelAutoStart = *tunnelAutoStart
	}
	if regenerateToken || c.RemoteToken == "" {
		c.RemoteToken = generateToken()
	}
	res := RemoteSettings{
		Enabled:         c.RemoteEnabled,
		Token:           c.RemoteToken,
		CustomURL:       c.RemoteCustomURL,
		TunnelAutoStart: c.TunnelAutoStart,
	}
	c.mu.Unlock()
	return res, c.Save()
}

func (c *Config) GetKnownDevices() []KnownDevice {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]KnownDevice, len(c.KnownDevices))
	copy(out, c.KnownDevices)
	return out
}

func (c *Config) IsKnownDevice(id string) bool {
	if id == "" {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, d := range c.KnownDevices {
		if d.ID == id {
			return true
		}
	}
	return false
}

func (c *Config) RememberDevice(dev KnownDevice) error {
	dev.ID = strings.TrimSpace(dev.ID)
	if dev.ID == "" {
		return nil
	}
	if dev.LastSeen == 0 {
		dev.LastSeen = time.Now().UnixMilli()
	}
	c.mu.Lock()
	found := false
	for i := range c.KnownDevices {
		if c.KnownDevices[i].ID == dev.ID {
			if dev.Name != "" {
				c.KnownDevices[i].Name = dev.Name
			}
			if dev.DeviceType != "" {
				c.KnownDevices[i].DeviceType = dev.DeviceType
			}
			if dev.LastIP != "" {
				c.KnownDevices[i].LastIP = dev.LastIP
			}
			if dev.Port > 0 {
				c.KnownDevices[i].Port = dev.Port
			}
			c.KnownDevices[i].LastSeen = dev.LastSeen
			found = true
			break
		}
	}
	if !found {
		c.KnownDevices = append(c.KnownDevices, dev)
	}
	c.mu.Unlock()
	return c.Save()
}

func (c *Config) ForgetDevice(id string) error {
	c.mu.Lock()
	out := make([]KnownDevice, 0, len(c.KnownDevices))
	for _, d := range c.KnownDevices {
		if d.ID != id {
			out = append(out, d)
		}
	}
	c.KnownDevices = out
	c.mu.Unlock()
	return c.Save()
}

func (c *Config) Save() error {
	c.mu.RLock()
	remEnabled := c.RemoteEnabled
	tunAuto := c.TunnelAutoStart
	savePort := c.configuredPort
	if savePort <= 0 {
		savePort = c.Port
	}
	dc := diskConfig{
		DestDir:         c.DestDir,
		Port:            savePort,
		DeviceName:      c.DeviceName,
		DeviceID:        c.DeviceID,
		RemoteEnabled:   &remEnabled,
		RemoteToken:     c.RemoteToken,
		RemoteCustomURL: c.RemoteCustomURL,
		TunnelAutoStart: &tunAuto,
		KnownDevices:    c.KnownDevices,
	}
	data, err := json.MarshalIndent(dc, "", "  ")
	p := c.path
	c.mu.RUnlock()
	if err != nil {
		return err
	}
	return os.WriteFile(p, data, 0o644)
}
