package config

import (
	"strings"
	"testing"
	"time"
)

func TestLoadUsesBoundedDefaultsAndOnlyConfiguredUpstreams(t *testing.T) {
	t.Setenv("BI_URL", "http://bi.local:8000")
	t.Setenv("ML_URL", "http://ml.local:8090")
	t.Setenv("DATABASE_URL", "postgres://insight:local-only@localhost:5432/insight?sslmode=disable")
	t.Setenv("LISTEN_ADDR", "")
	t.Setenv("MAX_JSON_BYTES", "")
	t.Setenv("HTTP_TIMEOUT", "")
	t.Setenv("DIGEST_SERVICE_TOKEN", "")

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ListenAddress != ":8082" {
		t.Fatalf("ListenAddress = %q, want :8082", cfg.ListenAddress)
	}
	if cfg.BIURL.String() != "http://bi.local:8000" || cfg.MLURL.String() != "http://ml.local:8090" {
		t.Fatalf("unexpected upstream configuration: BI=%v ML=%v", cfg.BIURL, cfg.MLURL)
	}
	if cfg.MaxJSONBytes != 8<<20 || cfg.HTTPTimeout != 5*time.Second || cfg.MLTimeout != 180*time.Second {
		t.Fatalf("unexpected defaults: max=%d BI timeout=%s ML timeout=%s", cfg.MaxJSONBytes, cfg.HTTPTimeout, cfg.MLTimeout)
	}
	if cfg.DigestServiceToken != "" {
		t.Fatalf("empty DIGEST_SERVICE_TOKEN was not preserved as disabled: %q", cfg.DigestServiceToken)
	}
}

func TestLoadConfiguresDigestServiceTokenAndRejectsWhitespace(t *testing.T) {
	t.Setenv("BI_URL", "https://bi.local")
	t.Setenv("ML_URL", "https://ml.local")
	t.Setenv("DATABASE_URL", "postgres://insight:local-only@localhost:5432/insight?sslmode=disable")
	t.Setenv("DIGEST_SERVICE_TOKEN", "test-secret-value")
	cfg, err := Load()
	if err != nil || cfg.DigestServiceToken != "test-secret-value" {
		t.Fatalf("digest service token was not loaded: token=%q err=%v", cfg.DigestServiceToken, err)
	}
	t.Setenv("DIGEST_SERVICE_TOKEN", "test secret")
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted whitespace in DIGEST_SERVICE_TOKEN")
	}
	t.Setenv("DIGEST_SERVICE_TOKEN", " test-secret-value ")
	if _, err := Load(); err == nil {
		t.Fatal("Load() silently trimmed DIGEST_SERVICE_TOKEN")
	}
}

func TestLoadRejectsUnsafeOrMalformedUpstreamURLs(t *testing.T) {
	for _, value := range []string{
		"https://user:secret@bi.local",
		"https://bi.local/?role=admin",
		"https://bi.local/#fragment",
		"file:///tmp/bi",
		"https://bi.local/with space",
	} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("BI_URL", value)
			_, err := Load()
			if err == nil {
				t.Fatal("Load() succeeded for an invalid BI_URL")
			}
			if strings.Contains(err.Error(), "secret") {
				t.Fatalf("configuration error exposed URL content: %v", err)
			}
		})
	}
}

func TestLoadRejectsResponseLimitAboveHardCap(t *testing.T) {
	t.Setenv("BI_URL", "https://bi.local")
	t.Setenv("ML_URL", "https://ml.local")
	t.Setenv("DATABASE_URL", "postgres://insight:local-only@localhost:5432/insight?sslmode=disable")
	t.Setenv("MAX_JSON_BYTES", "67108865")
	if _, err := Load(); err == nil {
		t.Fatal("Load() succeeded above the 64 MiB hard cap")
	}
}

func TestLoadRejectsMalformedDatabaseURLWithoutLeakingCredentials(t *testing.T) {
	t.Setenv("BI_URL", "https://bi.local")
	t.Setenv("ML_URL", "https://ml.local")
	for _, raw := range []string{
		"postgres://insight:sentinelsecret@/insight",
		"postgres://insight:sentinelsecret@localhost:5432/insight#bad",
		"not-a-dsn-sentinelsecret",
	} {
		t.Setenv("DATABASE_URL", raw)
		_, err := Load()
		if err == nil || strings.Contains(err.Error(), "sentinelsecret") {
			t.Fatalf("DATABASE_URL parse result leaked or accepted invalid input: %v", err)
		}
	}
}
