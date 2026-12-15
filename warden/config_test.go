package main

import (
	"os"
	"path/filepath"
	"testing"
)

func writeCfg(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "warden.toml")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDefaultsAreMomValues(t *testing.T) {
	cfg := defaultConfig()
	if cfg.Limits.IPHOUR != 2000 || cfg.Limits.PubkWeek != 40000 {
		t.Fatalf("mom limits: %+v", cfg.Limits)
	}
	if cfg.Limits.IPDAY != 10000 {
		t.Fatalf("ip_day default: %v", cfg.Limits.IPDAY)
	}
	if cfg.Limits.IPWEEK != 15000 {
		t.Fatalf("ip_week default: %v", cfg.Limits.IPWEEK)
	}
	if cfg.Pen.URLLow != 20 || cfg.Pen.PicVid != 50 {
		t.Fatalf("mom penalties: %+v", cfg.Pen)
	}
	if cfg.Algo5.RepFightToBan != -0.10 {
		t.Fatalf("mom rep_fight: %v", cfg.Algo5.RepFightToBan)
	}
	if cfg.Limits.Valve5min != 5000 {
		t.Fatalf("valve: %v", cfg.Limits.Valve5min)
	}
	if cfg.Kinds.AddressableWeight != 2 {
		t.Fatalf("addressable_weight default: %v", cfg.Kinds.AddressableWeight)
	}
}

func TestConfigOverrideAndStrictness(t *testing.T) {
	p := writeCfg(t, `
# a comment
[relay]
name = "testrelay"

[limits]
ip_hour = 2222
ip_day = 3333
`)
	cfg, err := loadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Relay.Name != "testrelay" || cfg.Limits.IPHOUR != 2222 || cfg.Limits.IPDAY != 3333 {
		t.Fatalf("overrides not applied: %+v", cfg)
	}
	if cfg.Limits.Valve5min != 5000 {
		t.Fatal("default lost")
	}

	// unknown key -> error
	p2 := writeCfg(t, "[limits]\nvalve_5min = 10\noops = 1\n")
	if _, err := loadConfig(p2); err == nil {
		t.Fatal("unknown key must error")
	}

	// bad type -> error
	p3 := writeCfg(t, "[limits]\nip_hour = \"fast\"\n")
	if _, err := loadConfig(p3); err == nil {
		t.Fatal("bad type must error")
	}

	// shadow_mult <= reject_band -> error
	p4 := writeCfg(t, "[limits]\nshadow_mult = 1.0\n")
	if _, err := loadConfig(p4); err == nil {
		t.Fatal("shadow_mult must be > reject_band")
	}

	// arrays
	p5 := writeCfg(t, "[kinds]\nwell_known = [1, 2, 3]\n[barzakh]\nkinds = [42, 1311]\n")
	cfg5, err := loadConfig(p5)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg5.Kinds.WellKnown) != 3 || cfg5.Kinds.WellKnown[2] != 3 {
		t.Fatalf("well_known: %v", cfg5.Kinds.WellKnown)
	}
	p6 := writeCfg(t, "[kinds]\naddressable_weight = 3\n")
	cfg6, err := loadConfig(p6)
	if err != nil {
		t.Fatal(err)
	}
	if cfg6.Kinds.AddressableWeight != 3 {
		t.Fatalf("addressable_weight override: %v", cfg6.Kinds.AddressableWeight)
	}
	p7 := writeCfg(t, "[kinds]\naddressable_weight = 0\n")
	if _, err := loadConfig(p7); err == nil {
		t.Fatal("addressable_weight must be positive")
	}
	if len(cfg5.Barzakh.Kinds) != 2 || cfg5.Barzakh.Kinds[1] != 1311 {
		t.Fatalf("barzakh kinds: %v", cfg5.Barzakh.Kinds)
	}
}

func TestConfigStrings(t *testing.T) {
	p := writeCfg(t, `[db]
dir = "state/dir with spaces"
wot_path = "/etc/warden/wot"
`)
	cfg, err := loadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DB.Dir != "state/dir with spaces" || cfg.DB.WoTPath != "/etc/warden/wot" {
		t.Fatalf("strings: %+v", cfg.DB)
	}
}
