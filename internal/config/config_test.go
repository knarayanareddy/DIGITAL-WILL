package config

import "testing"

func validConfig() *Config {
	cfg := &Config{}
	cfg.User.Name = "Test User"
	cfg.Server.BindAddr = "127.0.0.1"
	cfg.Server.Port = 8472
	cfg.Scheduler.IntervalSec = 60
	cfg.Scheduler.Workers = 4
	cfg.Security.PBKDF2MinIters = 600000
	cfg.Security.PBKDF2TargetMs = 500
	return cfg
}

func TestValidateConfigRejectsNonLoopbackBind(t *testing.T) {
	cfg := validConfig()
	cfg.Server.BindAddr = "0.0.0.0"
	if err := validate(cfg); err == nil {
		t.Fatal("expected non-loopback bind address to be rejected")
	}
}

func TestValidateConfigRejectsWeakPBKDF2(t *testing.T) {
	cfg := validConfig()
	cfg.Security.PBKDF2MinIters = 1000
	if err := validate(cfg); err == nil {
		t.Fatal("expected weak PBKDF2 iteration count to be rejected")
	}
}

func TestValidateConfigAcceptsLoopbackDefaults(t *testing.T) {
	cfg := validConfig()
	cfg.Server.BindAddr = "::1"
	if err := validate(cfg); err != nil {
		t.Fatalf("expected valid loopback config, got %v", err)
	}
}
