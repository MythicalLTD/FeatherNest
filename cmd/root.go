// Package cmd holds the feathernest command line.
package cmd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/apex/log"
	"github.com/apex/log/handlers/cli"
	"github.com/apex/log/handlers/json"
	"github.com/spf13/cobra"

	"github.com/mythicalltd/feathernest/internal/api"
	"github.com/mythicalltd/feathernest/internal/config"
	"github.com/mythicalltd/feathernest/internal/manager"
	"github.com/mythicalltd/feathernest/internal/system"
)

var (
	configPath string
	debug      bool
	jsonLogs   bool
)

var rootCmd = &cobra.Command{
	Use:           "feathernest",
	Short:         "Dedicated, isolated database instances for FeatherPanel servers",
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE:          serve,
}

func init() {
	rootCmd.PersistentFlags().StringVar(&configPath, "config", config.DefaultLocation, "path to config.yml")
	rootCmd.PersistentFlags().BoolVar(&debug, "debug", false, "enable debug logging")
	rootCmd.PersistentFlags().BoolVar(&jsonLogs, "json-logs", false, "log as JSON lines")
	rootCmd.AddCommand(versionCmd, configureCmd)
}

// Execute runs the CLI.
func Execute() {
	if err := rootCmd.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

var versionCmd = &cobra.Command{
	Use:   "version",
	Short: "Print the version",
	Run: func(*cobra.Command, []string) {
		fmt.Println("feathernest", system.Version)
	},
}

func setupLogging(cfg *config.Configuration) {
	if jsonLogs {
		log.SetHandler(json.New(os.Stdout))
	} else {
		log.SetHandler(cli.New(os.Stdout))
	}
	if debug || cfg.Debug {
		log.SetLevel(log.DebugLevel)
	} else {
		log.SetLevel(log.InfoLevel)
	}
}

func serve(*cobra.Command, []string) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	if debug {
		cfg.Debug = true
	}
	setupLogging(cfg)
	log.WithField("version", system.Version).WithField("config", configPath).Info("starting FeatherNest")

	m, err := manager.New(cfg)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	bootCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	err = m.Boot(bootCtx)
	cancel()
	if err != nil {
		return err
	}
	log.WithField("instances", m.Store().Count()).Info("instances reconciled")
	go m.RunSampler(ctx)

	srv := &http.Server{
		Addr:              cfg.API.Host + ":" + strconv.Itoa(cfg.API.Port),
		Handler:           api.New(m),
		ReadHeaderTimeout: 15 * time.Second,
		// Writes stay open for long dumps and followed logs.
		IdleTimeout: 120 * time.Second,
	}
	if cfg.API.SSL.Enabled {
		srv.TLSConfig = config.TLSConfig()
	}
	errCh := make(chan error, 1)
	go func() {
		log.WithField("addr", srv.Addr).WithField("tls", cfg.API.SSL.Enabled).Info("API listening")
		var err error
		if cfg.API.SSL.Enabled {
			err = srv.ListenAndServeTLS(cfg.API.SSL.CertFile, cfg.API.SSL.KeyFile)
		} else {
			err = srv.ListenAndServe()
		}
		if !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()
	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	sctx, scancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer scancel()
	return srv.Shutdown(sctx)
}
