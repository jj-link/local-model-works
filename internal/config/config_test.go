package config

import (
	"strings"
	"testing"
)

func TestNormalizedPublicAgentURL(t *testing.T) {
	cfg := Server{ServerName: "lmw.example.test", PublicNodeURL: "https://LMW.EXAMPLE.TEST:9443/"}
	got, err := cfg.NormalizedPublicNodeURL()
	if err != nil {
		t.Fatalf("valid agent URL: %v", err)
	}
	if got != "https://lmw.example.test:9443" {
		t.Fatalf("normalized URL = %q", got)
	}
	for _, value := range []string{"", "http://lmw.example.test:9443", "https://other.example.test:9443", "https://lmw.example.test/path"} {
		cfg.PublicNodeURL = value
		if _, err := cfg.NormalizedPublicNodeURL(); err == nil {
			t.Fatalf("invalid URL %q accepted", value)
		}
	}
}

func TestLoadServerRequiresExplicitPublicURLs(t *testing.T) {
	t.Setenv(EnvPublicOrigin, "https://ui.example.test")
	t.Setenv(EnvPublicNodeURL, "https://agent.example.test:9443")
	t.Setenv(EnvServerName, "agent.example.test")
	cfg := LoadServer()
	if !strings.Contains(cfg.PublicOrigin, "ui.example.test") || !strings.Contains(cfg.PublicNodeURL, "agent.example.test") {
		t.Fatalf("server public URLs not loaded: %+v", cfg)
	}
}

func TestAgentHostAuthorityRequiresExplicitTrue(t *testing.T) {
	for _, value := range []string{"", "false", "true", "yes"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv(EnvNodeUpstreamExecution, value)
			cfg, err := LoadNode()
			if value == "yes" {
				if err == nil {
					t.Fatal("ambiguous host authority setting accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.UpstreamExecution != (value == "true") {
				t.Fatalf("host authority for %q = %t", value, cfg.UpstreamExecution)
			}
		})
	}
}
