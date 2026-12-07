// Command huddle runs the video conferencing app: livekit-server as a supervised child, the recorder, and the
// HTTP front end.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/cloud-in-a-bottle/huddle/internal/config"
	"github.com/cloud-in-a-bottle/huddle/internal/lkserver"
	"github.com/cloud-in-a-bottle/huddle/internal/recorder"
	"github.com/cloud-in-a-bottle/huddle/internal/server"
	"github.com/cloud-in-a-bottle/huddle/internal/store"
)

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})))
	if err := run(); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	st, err := store.Open(cfg.SQLitePath)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := st.FinishInterruptedRecordings(); err != nil {
		return err
	}

	keys, err := lkserver.LoadOrCreateKeys(cfg.DataDir)
	if err != nil {
		return err
	}
	_, httpPort, err := net.SplitHostPort(cfg.HTTPAddr)
	if err != nil {
		return err
	}
	confPath, err := lkserver.WriteConfig(cfg, keys, "http://127.0.0.1:"+httpPort+"/internal/livekit-webhook")
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	// livekit-server gets its own context so it outlives the signal long enough for recordings to finalize.
	lkCtx, stopLK := context.WithCancel(context.Background())
	defer stopLK()
	sup := lkserver.NewSupervisor(cfg, confPath)
	lkDone := make(chan struct{})
	go func() { sup.Run(lkCtx); close(lkDone) }()

	// Chat is deleted when a call ends; this catches calls whose end was missed (eg a restart mid-call).
	go func() {
		for {
			if err := st.PruneChat(time.Now().Add(-48 * time.Hour)); err != nil {
				slog.Error("pruning chat", "err", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Hour):
			}
		}
	}()

	rec := recorder.NewManager(cfg.LiveKitURL(), keys.APIKey, keys.APISecret, cfg.RecordingsDir, st)
	srv, err := server.New(server.Options{
		Store:          st,
		Recorder:       rec,
		LiveKitHTTPURL: cfg.LiveKitHTTPURL(),
		APIKey:         keys.APIKey,
		APISecret:      keys.APISecret,
		RecordingsDir:  cfg.RecordingsDir,
		LiveKitHealthy: sup.Healthy,
	})
	if err != nil {
		return err
	}
	// Cloud in a Bottle treats the app as ready once it answers HTTP, so hold the listener until livekit-server is
	// up (it spends a second or two discovering its public IP). Give up waiting after a while so /health can still
	// report the problem.
	waitHealthy(ctx, sup, 30*time.Second)

	httpServer := &http.Server{Addr: cfg.HTTPAddr, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	httpErr := make(chan error, 1)
	go func() {
		slog.Info("listening", "addr", cfg.HTTPAddr, "rtc_port", cfg.RTCPort)
		httpErr <- httpServer.ListenAndServe()
	}()

	select {
	case <-ctx.Done():
	case err := <-httpErr:
		if !errors.Is(err, http.ErrServerClosed) {
			stopLK()
			<-lkDone
			return err
		}
	}

	slog.Info("shutting down")
	// Finalize recordings first, while livekit-server is still up to receive the recorder's goodbye.
	rec.StopAll()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(shutdownCtx)
	stopLK()
	<-lkDone
	return nil
}

func waitHealthy(ctx context.Context, sup *lkserver.Supervisor, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for !sup.Healthy() && time.Now().Before(deadline) && ctx.Err() == nil {
		time.Sleep(200 * time.Millisecond)
	}
	if !sup.Healthy() {
		slog.Warn("livekit-server is not healthy yet; serving anyway")
	}
}
