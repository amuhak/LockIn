package main

import "testing"

func TestParseServeConfigJoinLimits(t *testing.T) {
	cfg, err := parseServeConfig(nil, mapGetenv(nil))
	if err != nil || cfg.MaxPlayers != 100 || cfg.JoinRateLimit != 60 {
		t.Fatalf("defaults: %+v, %v", cfg, err)
	}
	cfg, err = parseServeConfig(nil, mapGetenv(map[string]string{"LOCKIN_MAX_PLAYERS": "7", "LOCKIN_JOIN_RATE_LIMIT": "9"}))
	if err != nil || cfg.MaxPlayers != 7 || cfg.JoinRateLimit != 9 {
		t.Fatalf("env: %+v, %v", cfg, err)
	}
	cfg, err = parseServeConfig([]string{"--max-players", "2000", "--join-rate-limit", "0"}, mapGetenv(map[string]string{"LOCKIN_MAX_PLAYERS": "7"}))
	if err != nil || cfg.MaxPlayers != 2000 || cfg.JoinRateLimit != 0 {
		t.Fatalf("flag override: %+v, %v", cfg, err)
	}
	if unlimitedIfZero(0) != -1 || unlimitedIfZero(5) != 5 {
		t.Fatal("unlimitedIfZero")
	}
	if _, err := parseServeConfig([]string{"--max-players", "-1"}, mapGetenv(nil)); err == nil {
		t.Fatal("negative --max-players should be rejected")
	}
}

func TestNoTrustProxyFlagAndEnv(t *testing.T) {
	cfg, err := parseServeConfig(nil, mapGetenv(nil))
	if err != nil || cfg.NoTrustProxy {
		t.Fatalf("default should trust proxy: %+v %v", cfg, err)
	}
	cfg, err = parseServeConfig([]string{"--no-trust-proxy"}, mapGetenv(nil))
	if err != nil || !cfg.NoTrustProxy {
		t.Fatalf("--no-trust-proxy not honored: %+v %v", cfg, err)
	}
	cfg, err = parseServeConfig(nil, mapGetenv(map[string]string{"LOCKIN_NO_TRUST_PROXY": "true"}))
	if err != nil || !cfg.NoTrustProxy {
		t.Fatalf("LOCKIN_NO_TRUST_PROXY not honored: %+v %v", cfg, err)
	}
}
