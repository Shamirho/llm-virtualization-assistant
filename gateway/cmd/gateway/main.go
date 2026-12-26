/*package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"vm-assistant/gateway/internal/api"
	"vm-assistant/gateway/internal/config"
	"vm-assistant/gateway/internal/provider"
	"vm-assistant/gateway/internal/provider/esxi"
	"vm-assistant/gateway/internal/provider/proxmox"
)

func main() {
	bootLogger := config.NewLogger("info", os.Stdout)

	cfg, err := config.Load()
	if err != nil {
		bootLogger.Error("failed to load configuration", "error", err)
		os.Exit(1)
	}

	logger := config.NewLogger(cfg.Server.LogLevel, os.Stdout)
	logger.Info("configuration loaded",
		"bind", cfg.Server.BindAddr,
		"operations_count", len(cfg.Operations.Operations),
		"max_vcpu", cfg.LabPolicy.MaxVCPU,
		"max_ram_mb", cfg.LabPolicy.MaxRAMMB,
	)

	registry := provider.NewRegistry()
	// در قدم ۴، Providerهای Proxmox و ESXi اینجا ثبت می‌شوند.
	if cfg.Proxmox.URL != "" {
		pveProv, err := proxmox.New(cfg.Proxmox)
		if err != nil {
			logger.Error("failed to init proxmox provider", "error", err)
			os.Exit(1)
		}
		if err := registry.Register(pveProv); err != nil {
			logger.Error("failed to register proxmox provider", "error", err)
			os.Exit(1)
		}
	}

	var esxiProv *esxi.Provider
	if cfg.ESXi.URL != "" {
		var err error
		esxiProv, err = esxi.New(cfg.ESXi)
		if err != nil {
			logger.Error("failed to init esxi provider", "error", err)
			os.Exit(1)
		}
		if err := registry.Register(esxiProv); err != nil {
			logger.Error("failed to register esxi provider", "error", err)
			os.Exit(1)
		}
	}
	logger.Info("providers registered", "providers", registry.List())

	apiServer := api.NewServer(cfg, registry, logger)
	httpServer := &http.Server{
		Addr:              cfg.Server.BindAddr,
		Handler:           apiServer.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      cfg.Server.CloneTimeout + 30*time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		logger.Info("gateway http server starting", "addr", cfg.Server.BindAddr)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		logger.Error("http server failed", "error", err)
		os.Exit(1)
	case <-ctx.Done():
		logger.Info("shutdown signal received, draining active requests")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		logger.Error("graceful shutdown failed", "error", err)
		os.Exit(1)
	}
	if esxiProv != nil {
		esxiProv.Close(shutdownCtx)
	}
	logger.Info("gateway exited cleanly")
}
*/

package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"vm-assistant/gateway/internal/api"
	"vm-assistant/gateway/internal/config"
	"vm-assistant/gateway/internal/provider"
	"vm-assistant/gateway/internal/provider/esxi"
	"vm-assistant/gateway/internal/provider/proxmox"
)

func main() {
	bootLogger := config.NewLogger("info", os.Stdout)

	cfg, err := config.Load()
	if err != nil {
		bootLogger.Error("failed to load configuration", "error", err)
		os.Exit(1)
	}

	logger := config.NewLogger(cfg.Server.LogLevel, os.Stdout)
	logger.Info("configuration loaded",
		"bind", cfg.Server.BindAddr,
		"operations_count", len(cfg.Operations.Operations),
		"max_vcpu", cfg.LabPolicy.MaxVCPU,
		"max_ram_mb", cfg.LabPolicy.MaxRAMMB,
	)

	registry := provider.NewRegistry()

	if cfg.Proxmox.URL != "" {
		pveProv, err := proxmox.New(cfg.Proxmox)
		if err != nil {
			logger.Error("failed to init proxmox provider", "error", err)
			os.Exit(1)
		}
		if err := registry.Register(pveProv); err != nil {
			logger.Error("failed to register proxmox provider", "error", err)
			os.Exit(1)
		}
	} else {
		logger.Warn("proxmox provider skipped: PVE_URL/PVE_HOST is empty")
	}

	var esxiProv *esxi.Provider
	if cfg.ESXi.URL != "" {
		esxiProv, err = esxi.New(cfg.ESXi)
		if err != nil {
			logger.Error("failed to init esxi provider", "error", err)
			os.Exit(1)
		}
		if err := registry.Register(esxiProv); err != nil {
			logger.Error("failed to register esxi provider", "error", err)
			os.Exit(1)
		}
	} else {
		logger.Warn("esxi provider skipped: ESXI_URL/GOVC_URL is empty")
	}

	logger.Info("providers registered", "providers", registry.List())

	apiServer := api.NewServer(cfg, registry, logger)
	httpServer := &http.Server{
		Addr:              cfg.Server.BindAddr,
		Handler:           apiServer.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      cfg.Server.CloneTimeout + 30*time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		logger.Info("gateway http server starting", "addr", cfg.Server.BindAddr)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		logger.Error("http server failed", "error", err)
		os.Exit(1)
	case <-ctx.Done():
		logger.Info("shutdown signal received, draining active requests")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		logger.Error("graceful shutdown failed", "error", err)
		os.Exit(1)
	}
	if esxiProv != nil {
		esxiProv.Close(shutdownCtx)
	}
	logger.Info("gateway exited cleanly")
}
