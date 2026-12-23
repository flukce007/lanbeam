package config

import (
	"path/filepath"
	"testing"
)

func TestConfigPersistenceAndKnownDevices(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "lanbeam-config.json")

	cfg1 := Load(cfgPath, 0, "")
	if cfg1.GetDeviceID() == "" {
		t.Fatal("expected generated DeviceID")
	}
	rem1 := cfg1.GetRemoteSettings()
	if !rem1.Enabled || rem1.Token == "" {
		t.Fatalf("expected default remote enabled with token, got %+v", rem1)
	}

	if cfg1.IsKnownDevice("dev-abc") {
		t.Fatal("unknown device should not be known")
	}
	if err := cfg1.RememberDevice(KnownDevice{
		ID:         "dev-abc",
		Name:       "MyPhone",
		DeviceType: "android",
		LastIP:     "192.168.1.55",
		Port:       8765,
	}); err != nil {
		t.Fatal(err)
	}
	if !cfg1.IsKnownDevice("dev-abc") {
		t.Fatal("expected dev-abc to be known")
	}

	disabled := false
	customURL := "http://10.126.126.1:8765"
	rem2, err := cfg1.UpdateRemoteSettings(&disabled, &customURL, true)
	if err != nil {
		t.Fatal(err)
	}
	if rem2.Enabled || rem2.CustomURL != customURL || rem2.Token == rem1.Token {
		t.Fatalf("unexpected updated remote settings: %+v", rem2)
	}

	// Reload from disk and verify everything persisted cleanly
	cfg2 := Load(cfgPath, 0, "")
	if cfg2.GetDeviceID() != cfg1.GetDeviceID() {
		t.Fatalf("DeviceID changed across reload: %s vs %s", cfg2.GetDeviceID(), cfg1.GetDeviceID())
	}
	if !cfg2.IsKnownDevice("dev-abc") {
		t.Fatal("known device did not persist across reload")
	}
	remReload := cfg2.GetRemoteSettings()
	if remReload.Enabled || remReload.Token != rem2.Token || remReload.CustomURL != customURL {
		t.Fatalf("remote settings did not persist: %+v", remReload)
	}

	if err := cfg2.ForgetDevice("dev-abc"); err != nil {
		t.Fatal(err)
	}
	if cfg2.IsKnownDevice("dev-abc") {
		t.Fatal("device should be forgotten")
	}
}
