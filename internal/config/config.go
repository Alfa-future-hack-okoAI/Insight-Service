package config

import (
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	defaultListenAddress   = ":8082"
	defaultMaxJSONBytes    = int64(8 << 20)
	maxMaxJSONBytes        = int64(20 << 20)
	defaultMaxHistoryBytes = int64(24 << 20)
	maxMaxHistoryBytes     = int64(24 << 20)
	defaultHTTPTimeout     = 5 * time.Second
	defaultDBTimeout       = 3 * time.Second
	defaultMLTimeout       = 180 * time.Second
	maxMLTimeout           = 10 * time.Minute
)

// Config contains only the service's allowed BI and ML upstreams.
type Config struct {
	ListenAddress      string
	BIURL              *url.URL
	MLURL              *url.URL
	DatabaseURL        string
	DigestServiceToken string
	BIChatAccessToken  string
	MaxJSONBytes       int64
	MaxHistoryBytes    int64
	DBMinConns         int32
	DBMaxConns         int32
	DBTimeout          time.Duration
	HTTPTimeout        time.Duration
	MLTimeout          time.Duration
}

func Load() (Config, error) {
	biURL, err := parseBaseURL("BI_URL", os.Getenv("BI_URL"), true)
	if err != nil {
		return Config{}, err
	}
	mlURL, err := parseBaseURL("ML_URL", os.Getenv("ML_URL"), true)
	if err != nil {
		return Config{}, err
	}
	databaseURL, err := parseDatabaseURL(os.Getenv("DATABASE_URL"))
	if err != nil {
		return Config{}, err
	}

	maxJSONBytes := defaultMaxJSONBytes
	if raw := strings.TrimSpace(os.Getenv("MAX_JSON_BYTES")); raw != "" {
		maxJSONBytes, err = strconv.ParseInt(raw, 10, 64)
		if err != nil || maxJSONBytes < 1 || maxJSONBytes > maxMaxJSONBytes {
			return Config{}, fmt.Errorf("MAX_JSON_BYTES must be between 1 and %d", maxMaxJSONBytes)
		}
	}

	maxHistoryBytes := defaultMaxHistoryBytes
	if raw := strings.TrimSpace(os.Getenv("MAX_HISTORY_BYTES")); raw != "" {
		maxHistoryBytes, err = strconv.ParseInt(raw, 10, 64)
		if err != nil || maxHistoryBytes > maxMaxHistoryBytes {
			return Config{}, fmt.Errorf("MAX_HISTORY_BYTES must be between %d and %d", maxJSONBytes+int64(8000+64<<10), maxMaxHistoryBytes)
		}
	}
	minHistoryBytes := maxJSONBytes + int64(8000+64<<10)
	if maxHistoryBytes < minHistoryBytes || maxHistoryBytes > maxMaxHistoryBytes {
		return Config{}, fmt.Errorf("MAX_HISTORY_BYTES must be between %d and %d", minHistoryBytes, maxMaxHistoryBytes)
	}

	dbMinConns := int32(1)
	if raw := strings.TrimSpace(os.Getenv("DB_MIN_CONNS")); raw != "" {
		value, parseErr := strconv.ParseInt(raw, 10, 32)
		if parseErr != nil || value < 0 || value > 50 {
			return Config{}, fmt.Errorf("DB_MIN_CONNS must be between 0 and 50")
		}
		dbMinConns = int32(value)
	}
	dbMaxConns := int32(10)
	if raw := strings.TrimSpace(os.Getenv("DB_MAX_CONNS")); raw != "" {
		value, parseErr := strconv.ParseInt(raw, 10, 32)
		if parseErr != nil || value < 1 || value > 50 {
			return Config{}, fmt.Errorf("DB_MAX_CONNS must be between 1 and 50")
		}
		dbMaxConns = int32(value)
	}
	if dbMinConns > dbMaxConns {
		return Config{}, fmt.Errorf("DB_MIN_CONNS must not exceed DB_MAX_CONNS")
	}
	dbTimeout := defaultDBTimeout
	if raw := strings.TrimSpace(os.Getenv("DB_TIMEOUT")); raw != "" {
		dbTimeout, err = time.ParseDuration(raw)
		if err != nil || dbTimeout <= 0 || dbTimeout > time.Minute {
			return Config{}, fmt.Errorf("DB_TIMEOUT must be a positive duration no greater than 1m")
		}
	}

	httpTimeout := defaultHTTPTimeout
	if raw := strings.TrimSpace(os.Getenv("HTTP_TIMEOUT")); raw != "" {
		httpTimeout, err = time.ParseDuration(raw)
		if err != nil || httpTimeout <= 0 || httpTimeout > 2*time.Minute {
			return Config{}, fmt.Errorf("HTTP_TIMEOUT must be a positive duration no greater than 2m")
		}
	}

	mlTimeout := defaultMLTimeout
	if raw := strings.TrimSpace(os.Getenv("ML_TIMEOUT")); raw != "" {
		mlTimeout, err = time.ParseDuration(raw)
		if err != nil || mlTimeout <= 0 || mlTimeout > maxMLTimeout {
			return Config{}, fmt.Errorf("ML_TIMEOUT must be a positive duration no greater than 10m")
		}
	}

	listenAddress := strings.TrimSpace(os.Getenv("LISTEN_ADDR"))
	if listenAddress == "" {
		listenAddress = defaultListenAddress
	}
	digestServiceToken := os.Getenv("DIGEST_SERVICE_TOKEN")
	if len(digestServiceToken) > 1024 || strings.TrimSpace(digestServiceToken) != digestServiceToken || strings.ContainsAny(digestServiceToken, "\r\n\t ") {
		return Config{}, fmt.Errorf("DIGEST_SERVICE_TOKEN must be at most 1024 bytes and must not contain whitespace")
	}
	biChatAccessToken := os.Getenv("BI_CHAT_ACCESS_TOKEN")
	if biChatAccessToken != "" && !validScopedToken(biChatAccessToken) {
		return Config{}, fmt.Errorf("BI_CHAT_ACCESS_TOKEN must be 24 to 1024 printable ASCII bytes without whitespace")
	}
	if biChatAccessToken != "" && biChatAccessToken == digestServiceToken {
		return Config{}, fmt.Errorf("BI_CHAT_ACCESS_TOKEN must not reuse DIGEST_SERVICE_TOKEN")
	}

	return Config{
		ListenAddress:      listenAddress,
		BIURL:              biURL,
		MLURL:              mlURL,
		DatabaseURL:        databaseURL,
		DigestServiceToken: digestServiceToken,
		BIChatAccessToken:  biChatAccessToken,
		MaxJSONBytes:       maxJSONBytes,
		MaxHistoryBytes:    maxHistoryBytes,
		DBMinConns:         dbMinConns,
		DBMaxConns:         dbMaxConns,
		DBTimeout:          dbTimeout,
		HTTPTimeout:        httpTimeout,
		MLTimeout:          mlTimeout,
	}, nil
}

func validScopedToken(token string) bool {
	if len(token) < 24 || len(token) > 1024 {
		return false
	}
	for _, char := range []byte(token) {
		if char < 0x21 || char > 0x7e {
			return false
		}
	}
	return true
}

func parseDatabaseURL(raw string) (string, error) {
	if raw == "" || strings.TrimSpace(raw) != raw || strings.ContainsAny(raw, "\r\n\t ") {
		return "", fmt.Errorf("DATABASE_URL is required and must be a valid PostgreSQL URL")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Host == "" || u.Opaque != "" || u.Fragment != "" {
		return "", fmt.Errorf("DATABASE_URL is required and must be a valid PostgreSQL URL")
	}
	return raw, nil
}

func parseBaseURL(name, raw string, required bool) (*url.URL, error) {
	if strings.TrimSpace(raw) != raw {
		return nil, fmt.Errorf("%s contains invalid whitespace", name)
	}
	if raw == "" {
		if required {
			return nil, fmt.Errorf("%s is required", name)
		}
		return nil, nil
	}

	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" || u.Opaque != "" {
		return nil, fmt.Errorf("%s must be an absolute HTTP(S) URL", name)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("%s scheme must be http or https", name)
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, fmt.Errorf("%s must not contain user info, query, or fragment", name)
	}
	if strings.ContainsAny(raw, "\r\n\t ") {
		return nil, fmt.Errorf("%s contains invalid whitespace", name)
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = strings.TrimRight(u.RawPath, "/")
	return u, nil
}
