package main

import (
	"testing"
	"time"
)

func TestParseServeConfigRoomTimingFlags(t *testing.T) {
	cfg, err := parseServeConfig(nil, mapGetenv(nil))
	if err != nil || cfg.ClarifyTimeout != 0 || cfg.DisconnectGrace != 0 || cfg.LongQuestionGrace != 0 {
		t.Fatalf("unset defaults should be zero (room defaults apply): %+v, %v", cfg, err)
	}

	cfg, err = parseServeConfig(nil, mapGetenv(map[string]string{
		"LOCKIN_CLARIFY_TIMEOUT":     "90s",
		"LOCKIN_DISCONNECT_GRACE":    "-1s",
		"LOCKIN_LONG_QUESTION_GRACE": "2m",
	}))
	if err != nil || cfg.ClarifyTimeout != 90*time.Second || cfg.DisconnectGrace != -time.Second || cfg.LongQuestionGrace != 2*time.Minute {
		t.Fatalf("env: %+v, %v", cfg, err)
	}

	cfg, err = parseServeConfig(
		[]string{"--clarify-timeout", "3m", "--disconnect-grace", "5s", "--long-question-grace", "0s"},
		mapGetenv(map[string]string{"LOCKIN_CLARIFY_TIMEOUT": "90s", "LOCKIN_DISCONNECT_GRACE": "1s"}),
	)
	if err != nil || cfg.ClarifyTimeout != 3*time.Minute || cfg.DisconnectGrace != 5*time.Second || cfg.LongQuestionGrace != 0 {
		t.Fatalf("flag override: %+v, %v", cfg, err)
	}

	if _, err := parseServeConfig(nil, mapGetenv(map[string]string{"LOCKIN_DISCONNECT_GRACE": "15"})); err == nil {
		t.Fatal("bare-number LOCKIN_DISCONNECT_GRACE should be rejected (needs a unit)")
	}
	if _, err := parseServeConfig([]string{"--clarify-timeout", "-5s"}, mapGetenv(nil)); err == nil {
		t.Fatal("negative --clarify-timeout should be rejected")
	}
}
