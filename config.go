package metrixwire

import (
	"os"
	"strings"
	"time"
)

const (
	defaultEndpoint = "https://metrixwire.com/ingest"
	flushInterval   = 5 * time.Second
	sendTimeout     = 3 * time.Second
	maxBatch        = 20
	queueSize       = 2048
	maxSpans        = 2000
	exitFlushLimit  = 3 * time.Second
)

// config is read once from the environment. Zero-config: the only thing a user
// must supply is METRIXWIRE_KEY; without it the SDK stays disabled.
type config struct {
	apiKey   string
	endpoint string
	enabled  bool
	// environment labels where this app runs (METRIXWIRE_ENVIRONMENT): free-form.
	environment string
	// visitor forwards request context (METRIXWIRE_VISITOR=off disables it).
	visitor bool
}

func loadConfig() config {
	key := strings.TrimSpace(os.Getenv("METRIXWIRE_KEY"))
	return config{
		apiKey:   key,
		endpoint: normalizeEndpoint(os.Getenv("METRIXWIRE_ENDPOINT")),
		enabled:  parseBool(os.Getenv("METRIXWIRE_ENABLED"), true) && key != "",

		environment: truncate(strings.TrimSpace(os.Getenv("METRIXWIRE_ENVIRONMENT")), 64),
		visitor:     parseBool(os.Getenv("METRIXWIRE_VISITOR"), true),
	}
}

// normalizeEndpoint accepts either a base URL or a full /ingest URL.
func normalizeEndpoint(raw string) string {
	url := strings.TrimSpace(raw)
	if url == "" {
		url = defaultEndpoint
	}
	url = strings.TrimRight(url, "/")
	if !strings.HasSuffix(url, "/ingest") {
		url += "/ingest"
	}
	return url
}

func parseBool(v string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "true", "1", "yes", "on":
		return true
	case "false", "0", "no", "off":
		return false
	}
	return def
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
