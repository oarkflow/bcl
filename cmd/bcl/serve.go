package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/oarkflow/bcl"
)

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	addr := fs.String("addr", "127.0.0.1:8080", "HTTP listen address")
	maxBody := fs.Int64("max-body-bytes", bcl.DefaultDecisionRequestLimit, "maximum JSON request body size")
	caps := addCapabilityFlags(fs, true, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("serve requires one BCL decision file")
	}
	caps.capture(fs)
	path := fs.Arg(0)
	program, err := compileDecisionWithCaps(path, caps)
	if err != nil {
		return err
	}
	if *maxBody <= 0 {
		return errors.New("max-body-bytes must be positive")
	}
	service := bcl.NewDecisionService(program, decisionCompileOptionsWithCaps(path, caps))
	server := &http.Server{
		Addr:              *addr,
		Handler:           service.HandlerWithOptions(bcl.DecisionHTTPOptions{MaxRequestBytes: *maxBody}),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	errCh := make(chan error, 1)
	go func() {
		errCh <- server.ListenAndServe()
	}()
	fmt.Fprintf(os.Stderr, "BCL decision service listening on %s\n", *addr)
	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			return err
		}
		if err := <-errCh; err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}
