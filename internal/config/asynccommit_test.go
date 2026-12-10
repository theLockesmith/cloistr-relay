package config

import "testing"

func TestLoad_DBAsyncCommit(t *testing.T) {
	for _, tt := range []struct {
		env  string
		want bool
	}{
		{"", false},
		{"true", true},
		{"1", true},
		{"false", false},
		{"yes", false},
	} {
		clearEnv(t)
		if tt.env != "" {
			t.Setenv("DB_ASYNC_COMMIT", tt.env)
		}
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() with DB_ASYNC_COMMIT=%q: %v", tt.env, err)
		}
		if cfg.DBAsyncCommit != tt.want {
			t.Errorf("DB_ASYNC_COMMIT=%q: DBAsyncCommit = %v, want %v", tt.env, cfg.DBAsyncCommit, tt.want)
		}
	}
}
