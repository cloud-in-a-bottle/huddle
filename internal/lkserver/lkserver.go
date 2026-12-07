// Package lkserver generates livekit-server's config and supervises it as a child process.
package lkserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/cloud-in-a-bottle/huddle/internal/config"
	"github.com/cloud-in-a-bottle/huddle/internal/store"
)

// Keys is the API key pair livekit-server and this app share.
type Keys struct {
	APIKey    string `json:"api_key"`
	APISecret string `json:"api_secret"`
}

// LoadOrCreateKeys reads the API key pair from dataDir, generating it on first boot.
func LoadOrCreateKeys(dataDir string) (*Keys, error) {
	path := filepath.Join(dataDir, "livekit-keys.json")
	b, err := os.ReadFile(path)
	if err == nil {
		var k Keys
		if err := json.Unmarshal(b, &k); err != nil {
			return nil, fmt.Errorf("parsing %s: %w", path, err)
		}
		return &k, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	k := &Keys{APIKey: "API" + store.RandomToken(9), APISecret: store.RandomToken(32)}
	b, err = json.Marshal(k)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return nil, err
	}
	return k, nil
}

// WriteConfig writes livekit-server's config file and returns its path.
//
// Media takes a single port for both UDP and ICE-TCP so the manifest needs only one [[ports]] entry. The node
// discovers its public IP over STUN and also advertises its interface addresses, so it is reachable both from the
// internet and from clients on the same LAN (or the same host, as in tests).
func WriteConfig(cfg *config.Config, keys *Keys, webhookURL string) (string, error) {
	// JSON is valid YAML, which saves a dependency.
	conf := map[string]any{
		"port":           cfg.LiveKitHTTPPort,
		"bind_addresses": []string{"127.0.0.1"},
		"rtc": map[string]any{
			"udp_port":              cfg.RTCPort,
			"tcp_port":              cfg.RTCPort,
			"use_external_ip":       true,
			"advertise_internal_ip": true,
		},
		"keys": map[string]string{keys.APIKey: keys.APISecret},
		"room": map[string]any{
			"empty_timeout":     300,
			"departure_timeout": 20,
		},
		"webhook": map[string]any{
			"api_key": keys.APIKey,
			"urls":    []string{webhookURL},
		},
		"logging": map[string]any{
			"level": "info",
		},
	}
	b, err := json.MarshalIndent(conf, "", "  ")
	if err != nil {
		return "", err
	}
	path := filepath.Join(cfg.DataDir, "livekit.yaml")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return "", err
	}
	return path, nil
}

// Supervisor runs livekit-server and restarts it if it exits.
type Supervisor struct {
	binary     string
	configPath string
	healthURL  string
	healthy    atomic.Bool
}

// NewSupervisor builds a supervisor for the given binary and config.
func NewSupervisor(cfg *config.Config, configPath string) *Supervisor {
	return &Supervisor{binary: cfg.LiveKitBinary, configPath: configPath, healthURL: cfg.LiveKitHTTPURL() + "/"}
}

// Healthy reports whether livekit-server answered its last health probe.
func (s *Supervisor) Healthy() bool { return s.healthy.Load() }

// Run keeps livekit-server running until ctx is cancelled, then stops it gracefully.
func (s *Supervisor) Run(ctx context.Context) {
	go s.probe(ctx)
	backoff := time.Second
	for ctx.Err() == nil {
		started := time.Now()
		err := s.runOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		slog.Error("livekit-server exited, restarting", "err", err, "backoff", backoff)
		if time.Since(started) > time.Minute {
			backoff = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

func (s *Supervisor) runOnce(ctx context.Context) error {
	cmd := exec.Command(s.binary, "--config", s.configPath)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		// livekit-server drains participants on SIGTERM; give it a moment before killing it.
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
		return ctx.Err()
	}
}

func (s *Supervisor) probe(ctx context.Context) {
	client := &http.Client{Timeout: 2 * time.Second}
	for {
		resp, err := client.Get(s.healthURL)
		ok := err == nil && resp.StatusCode == http.StatusOK
		if resp != nil {
			_ = resp.Body.Close()
		}
		s.healthy.Store(ok)
		select {
		case <-ctx.Done():
			return
		case <-time.After(probeInterval(ok)):
		}
	}
}

// probeInterval polls quickly until livekit-server first comes up, then settles down.
func probeInterval(healthy bool) time.Duration {
	if healthy {
		return 2 * time.Second
	}
	return 250 * time.Millisecond
}
