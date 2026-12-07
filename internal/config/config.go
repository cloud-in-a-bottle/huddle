// Package config reads the app's runtime configuration from the environment Cloud in a Bottle provides.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
)

// Config is the resolved runtime configuration.
type Config struct {
	// HTTPAddr is where the app's own HTTP server listens (the port the router proxies to).
	HTTPAddr string
	// LiveKitBinary is the path to the livekit-server executable.
	LiveKitBinary string
	// LiveKitHTTPPort is the loopback port livekit-server serves signaling and its API on.
	LiveKitHTTPPort int
	// RTCPort is the single port livekit-server takes media on, over both UDP and TCP (ICE-TCP fallback).
	// It must equal the host port published by the manifest, because that is the port ICE candidates advertise.
	RTCPort int
	// DataDir holds small persistent state: the API key, the generated livekit config.
	DataDir string
	// SQLitePath is the app database.
	SQLitePath string
	// RecordingsDir is where recordings are written: the archive tier when the instance provides one.
	RecordingsDir string
}

// Load builds a Config from the environment, with defaults that work for local development.
func Load() (*Config, error) {
	dataDir := firstEnv("BOTTLE_APP_DATA_DIR", "OPENHOST_APP_DATA_DIR")
	if dataDir == "" {
		dataDir = "./dev-data"
	}
	sqlitePath := firstEnv("BOTTLE_SQLITE_MAIN", "OPENHOST_SQLITE_MAIN")
	if sqlitePath == "" {
		sqlitePath = filepath.Join(dataDir, "sqlite", "main.db")
	}
	recordingsDir := firstEnv("BOTTLE_APP_ARCHIVE_DIR", "OPENHOST_APP_ARCHIVE_DIR")
	if recordingsDir == "" {
		recordingsDir = dataDir
	}
	recordingsDir = filepath.Join(recordingsDir, "recordings")

	rtcPort, err := intEnv("HUDDLE_RTC_PORT", 7881)
	if err != nil {
		return nil, err
	}
	lkPort, err := intEnv("HUDDLE_LIVEKIT_PORT", 7880)
	if err != nil {
		return nil, err
	}
	binary := os.Getenv("HUDDLE_LIVEKIT_BINARY")
	if binary == "" {
		binary = "livekit-server"
	}
	addr := os.Getenv("HUDDLE_HTTP_ADDR")
	if addr == "" {
		addr = "0.0.0.0:8080"
	}

	for _, d := range []string{dataDir, filepath.Dir(sqlitePath), recordingsDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return nil, fmt.Errorf("creating %s: %w", d, err)
		}
	}

	return &Config{
		HTTPAddr:        addr,
		LiveKitBinary:   binary,
		LiveKitHTTPPort: lkPort,
		RTCPort:         rtcPort,
		DataDir:         dataDir,
		SQLitePath:      sqlitePath,
		RecordingsDir:   recordingsDir,
	}, nil
}

// LiveKitURL is the loopback websocket URL for server-side clients (the recorder, the room service API).
func (c *Config) LiveKitURL() string {
	return fmt.Sprintf("ws://127.0.0.1:%d", c.LiveKitHTTPPort)
}

// LiveKitHTTPURL is the loopback HTTP URL of livekit-server.
func (c *Config) LiveKitHTTPURL() string {
	return fmt.Sprintf("http://127.0.0.1:%d", c.LiveKitHTTPPort)
}

func firstEnv(names ...string) string {
	for _, n := range names {
		if v := os.Getenv(n); v != "" {
			return v
		}
	}
	return ""
}

func intEnv(name string, def int) (int, error) {
	v := os.Getenv(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	return n, nil
}
