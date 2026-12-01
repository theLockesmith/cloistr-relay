package config

import (
	"testing"
	"time"
)

func TestLoad_EventBudget(t *testing.T) {
	for _, tt := range []struct {
		env  string
		want time.Duration
	}{
		{"", 8 * time.Second},
		{"5000", 5 * time.Second},
		{"0", 0},
		{"-1", 8 * time.Second},
		{"soon", 8 * time.Second},
	} {
		clearEnv(t)
		if tt.env != "" {
			t.Setenv("EVENT_BUDGET_MS", tt.env)
		}
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() with EVENT_BUDGET_MS=%q: %v", tt.env, err)
		}
		if cfg.EventBudget != tt.want {
			t.Errorf("EVENT_BUDGET_MS=%q: EventBudget = %v, want %v", tt.env, cfg.EventBudget, tt.want)
		}
	}
}
