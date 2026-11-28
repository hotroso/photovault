// Package config loads runtime configuration from a .env file and OS
// environment variables using only the Go standard library.
package config

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Config holds all runtime settings for PhotoVault.
type Config struct {
	ListenAddr  string // server bind address, e.g. 0.0.0.0:8081
	PublicURL   string // public URL seen by clients, e.g. https://192.168.1.55:8081
	User        string // single-user LAN username
	DisplayName string // display name returned via OCS
	DataDir     string // root directory for raw photo/video storage

	TLSCert string // TLS certificate path (empty = plain HTTP / reverse proxy)
	TLSKey  string // TLS private key path

	PGDSN string // PostgreSQL DSN (dedicated database, isolated from Immich)

	RedisAddr     string
	RedisPassword string
	RedisDB       int
	RedisPrefix   string

	NCVersion       string // emulated Nextcloud version, e.g. 28.0.0.0
	NCVersionString string // emulated version string, e.g. 28.0.0

	LogLevel string // debug|info|warn|error
}

// Load reads key-value pairs from envPath (if it exists), overlays OS
// environment variables, and populates Config with sensible defaults.
func Load(envPath string) (*Config, error) {
	if err := loadDotenv(envPath); err != nil {
		return nil, err
	}

	redisDB, err := strconv.Atoi(getenv("APP_REDIS_DB", "15"))
	if err != nil {
		return nil, fmt.Errorf("APP_REDIS_DB is not an integer: %w", err)
	}

	cfg := &Config{
		ListenAddr:      getenv("APP_LISTEN_ADDR", "0.0.0.0:8081"),
		PublicURL:       strings.TrimRight(getenv("APP_PUBLIC_URL", "https://127.0.0.1:8081"), "/"),
		User:            getenv("APP_USER", "me"),
		DisplayName:     getenv("APP_DISPLAY_NAME", "Me"),
		DataDir:         getenv("APP_DATA_DIR", "./data"),
		TLSCert:         getenv("APP_TLS_CERT", ""),
		TLSKey:          getenv("APP_TLS_KEY", ""),
		PGDSN:           getenv("APP_PG_DSN", ""),
		RedisAddr:       getenv("APP_REDIS_ADDR", "127.0.0.1:6379"),
		RedisPassword:   getenv("APP_REDIS_PASSWORD", ""),
		RedisDB:         redisDB,
		RedisPrefix:     getenv("APP_REDIS_PREFIX", "photovault:"),
		NCVersion:       getenv("APP_NC_VERSION", "28.0.0.0"),
		NCVersionString: getenv("APP_NC_VERSION_STRING", "28.0.0"),
		LogLevel:        getenv("APP_LOG_LEVEL", "info"),
	}
	return cfg, nil
}

// UsesTLS reports whether the server is configured to terminate TLS directly.
func (c *Config) UsesTLS() bool {
	return c.TLSCert != "" && c.TLSKey != ""
}

// loadDotenv parses KEY=VALUE lines from path into the process environment
// without overriding variables already set. Missing files are ignored.
func loadDotenv(path string) error {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, found := strings.Cut(line, "=")
		if !found {
			return fmt.Errorf("%s line %d: missing '='", path, lineNo)
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		// Strip matching surrounding quotes if present.
		if len(val) >= 2 {
			if (val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'') {
				val = val[1 : len(val)-1]
			}
		}
		if _, exists := os.LookupEnv(key); !exists {
			_ = os.Setenv(key, val)
		}
	}
	return sc.Err()
}

func getenv(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}
