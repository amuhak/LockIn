package main

import "testing"

func TestParseServeConfigVisionDefaultsToPrimaryLLM(t *testing.T) {
	cfg, err := parseServeConfig([]string{"--llm-url", "http://h:8001", "--llm-model", "m", "--llm-api-key", "k"}, mapGetenv(nil))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.VisionURL != "http://h:8001" || cfg.VisionModel != "m" || cfg.VisionAPIKey != "k" {
		t.Errorf("vision did not default to llm: %+v", cfg)
	}
	if cfg.VisionPagesPerCall != 5 || cfg.VisionConcurrency != 1 {
		t.Errorf("defaults: pages=%d concurrency=%d, want 5 and 1", cfg.VisionPagesPerCall, cfg.VisionConcurrency)
	}
}

func TestParseServeConfigVisionOverrides(t *testing.T) {
	cfg, err := parseServeConfig([]string{
		"--llm-url", "http://llm", "--llm-model", "text-model", "--llm-api-key", "llmkey",
		"--vision-url", "http://vis", "--vision-model", "vl", "--vision-api-key", "viskey",
		"--vision-pages-per-call", "3", "--vision-concurrency", "2",
	}, mapGetenv(nil))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.VisionURL != "http://vis" || cfg.VisionModel != "vl" || cfg.VisionAPIKey != "viskey" || cfg.VisionPagesPerCall != 3 || cfg.VisionConcurrency != 2 {
		t.Errorf("overrides ignored: %+v", cfg)
	}

	cfg, err = parseServeConfig([]string{"--llm-url", "http://llm", "--llm-model", "text-model"}, mapGetenv(map[string]string{
		"LOCKIN_VISION_MODEL": "env-vl", "LOCKIN_VISION_PAGES_PER_CALL": "8", "LOCKIN_VISION_CONCURRENCY": "4",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.VisionModel != "env-vl" || cfg.VisionURL != "http://llm" || cfg.VisionPagesPerCall != 8 || cfg.VisionConcurrency != 4 {
		t.Errorf("env not honored: %+v", cfg)
	}
}

func TestParseServeConfigVisionUnconfiguredAndInvalid(t *testing.T) {
	cfg, err := parseServeConfig(nil, mapGetenv(nil))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.VisionURL != "" || cfg.VisionModel != "" {
		t.Errorf("vision should be off without any LLM: %+v", cfg)
	}
	if _, err := parseServeConfig([]string{"--vision-pages-per-call", "0"}, mapGetenv(nil)); err == nil {
		t.Error("pages-per-call 0 should be rejected")
	}
	if _, err := parseServeConfig([]string{"--vision-concurrency", "0"}, mapGetenv(nil)); err == nil {
		t.Error("concurrency 0 should be rejected")
	}
}
