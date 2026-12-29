package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ricolehn/expunge/internal/brokers"
	"github.com/ricolehn/expunge/internal/config"
	"github.com/ricolehn/expunge/internal/store"
	"github.com/ricolehn/expunge/internal/web"
	"github.com/ricolehn/expunge/internal/worker"
)

// serve runs the website and the worker until ctx ends.
func (p program) serve(ctx context.Context, c *config.Config) error {
	log := slog.New(slog.NewTextHandler(p.log, nil))
	for _, w := range c.Warnings {
		log.Warn(w)
	}
	if err := os.MkdirAll(c.DelistdHome(), 0o700); err != nil {
		return fmt.Errorf("can't write to the data directory: %w", err)
	}
	unlock, err := lock(filepath.Join(c.DataDir, "expunge.lock"))
	if err != nil {
		return err
	}
	defer unlock()
	s, err := store.Open(c.Database(), c.Secret)
	if err != nil {
		return fmt.Errorf("can't open the database %s: %w", c.Database(), err)
	}
	defer func() { _ = s.Close() }()
	list, err := brokers.Load(c.BrokerList)
	if err != nil {
		return err
	}
	w := worker.New(c, s, list, log)
	switch v, err := w.Delistd.Version(ctx); {
	case err != nil:
		return fmt.Errorf("delistd doesn't run at %s: %w", c.Delistd, err)
	case !strings.Contains(v, strings.TrimPrefix(brokers.Version(), "v")):
		log.Warn("Expunge was tested with another version of Delistd", "installed", v, "tested", brokers.Version())
	}
	site, err := (&web.Server{Config: c, Store: s, Brokers: list, Log: log, Version: version, Wake: w.Wake, TestMail: w.StartMailTest}).Handler()
	if err != nil {
		return err
	}
	if err := s.OpenSetup(ctx); err != nil {
		return err
	}
	ln, err := net.Listen("tcp", c.Listen)
	if err != nil {
		return err
	}

	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	srv := &http.Server{
		Handler:           site,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    32 << 10,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	go func() {
		if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			stop(err)
		}
	}()
	log.Info("Expunge is running", "version", version, "address", ln.Addr().String(), "url", c.BaseURL.String(), "dry_run", c.DryRun)
	switch exists, _, err := s.Admin(ctx); {
	case err != nil:
		return err
	case !exists:
		log.Warn("there is no admin password yet. Open the dashboard within 30 minutes and choose one", "dashboard", c.URL("admin"))
	}

	closed := make(chan struct{})
	context.AfterFunc(ctx, func() {
		defer close(closed)
		quick, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(quick)
	})
	w.Run(ctx) // finishes an email that is on its way out
	<-closed
	if err := context.Cause(ctx); !errors.Is(err, context.Canceled) {
		return err
	}
	log.Info("Expunge has stopped")
	return nil
}

// lock keeps a second program away from the same data, which would send twice
// as fast as allowed for the mail account.
func lock(path string) (unlock func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("can't write to the data directory: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, errors.New("Expunge is already running with this data directory")
	}
	return func() { _ = f.Close() }, nil
}

func healthcheck(ctx context.Context, c *config.Config) error {
	host, port, err := net.SplitHostPort(c.Listen)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(host, port)+"/healthz", nil)
	if err != nil {
		return err
	}
	// not the default client, which would use a proxy from the environment
	res, err := (&http.Transport{DisableKeepAlives: true}).RoundTrip(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("the website answers with %s", res.Status)
	}
	return nil
}
