package main

import (
	"testing"
	"time"
)

func TestBackupConfig(t *testing.T) {
	cfg, err := parseServeConfig(nil, mapGetenv(nil))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.BackupInterval != 24*time.Hour || cfg.BackupKeep != 7 || cfg.BackupDir != "" {
		t.Fatalf("defaults: %+v", cfg)
	}

	cfg, err = parseServeConfig(nil, mapGetenv(map[string]string{
		"LOCKIN_BACKUP_INTERVAL": "0", "LOCKIN_BACKUP_DIR": "/b", "LOCKIN_BACKUP_KEEP": "3",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.BackupInterval != 0 || cfg.BackupDir != "/b" || cfg.BackupKeep != 3 {
		t.Fatalf("env: %+v", cfg)
	}

	cfg, err = parseServeConfig([]string{"--backup-interval", "1h"}, mapGetenv(map[string]string{"LOCKIN_BACKUP_INTERVAL": "0"}))
	if err != nil || cfg.BackupInterval != time.Hour {
		t.Fatalf("flag must override env: %+v %v", cfg, err)
	}

	for _, env := range []map[string]string{
		{"LOCKIN_BACKUP_INTERVAL": "-1h"},
		{"LOCKIN_BACKUP_INTERVAL": "soon"},
		{"LOCKIN_BACKUP_KEEP": "0"},
	} {
		if _, err := parseServeConfig(nil, mapGetenv(env)); err == nil {
			t.Errorf("env %v accepted", env)
		}
	}
}
