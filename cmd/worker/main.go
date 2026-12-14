package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/mathmach/gpu-grid-worker/pkg/application/worker"
	"github.com/mathmach/gpu-grid-worker/pkg/domain/nodecore"
	"github.com/mathmach/gpu-grid-worker/pkg/infrastructure/cas"
	"github.com/mathmach/gpu-grid-worker/pkg/infrastructure/hardware"
	"github.com/mathmach/gpu-grid-worker/pkg/infrastructure/observability"
	"github.com/mathmach/gpu-grid-worker/pkg/infrastructure/workerconfig"
	"github.com/mathmach/gpu-grid-worker/pkg/presentation/workergui"
	"github.com/mathmach/gpu-grid-worker/pkg/presentation/workerhttp"
)

func main() {
	attachParentConsoleIfNeeded(os.Args[1:])
	logger := observability.NewJSONLogger(os.Stderr)
	bootCfg, healthcheck, err := loadBootConfig(os.Args[1:])
	if err != nil {
		logger.Error("worker_invalid_cli_flags", "error", err.Error())
		os.Exit(2)
	}
	if healthcheck {
		os.Exit(runHealthcheckMode(bootCfg.ControlAddr))
	}
	if bootCfg.ListDevices {
		os.Exit(runListDevicesMode(bootCfg, hardware.NewVulkanInspector(), cas.NewRuntimeFS(), logger))
	}

	eng := buildWorkerEngine(bootCfg, hardware.NewVulkanInspector(), cas.NewRuntimeFS(), logger)
	ln, releaseLock := acquireSingletonControlListener(bootCfg, logger)
	defer releaseLock()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	focusCh := make(chan struct{}, 2)
	srv := &http.Server{Handler: workerhttp.NewHandler(eng, focusCh, logger), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 1 << 20}
	shutdownDone := make(chan struct{})
	go shutdownOnCancel(ctx, eng, srv, logger, shutdownDone)
	logger.Info("worker_daemon_started", "os", runtime.GOOS, "arch", runtime.GOARCH, "machine_id", eng.MachineID(), "ipc_url", "http://"+bootCfg.ControlAddr+"/api/ping")
	go runInitialScanAndAutoStart(ctx, eng, bootCfg.AutoStart, logger)

	if !bootCfg.Headless && !bootCfg.NoBrowser && bootCfg.HasDesktopDisplay {
		go serveControlHTTP(srv, ln, stop, logger)
		workergui.RunDesktopGUI(ctx, eng, focusCh)
	} else if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("worker_ipc_server_failed", "error", err.Error())
		stop()
		<-shutdownDone
		os.Exit(1)
	}
	stop()
	<-shutdownDone
}

func loadBootConfig(args []string) (workerconfig.WorkerConfig, bool, error) {
	filtered, healthcheck := make([]string, 0, len(args)), false
	for _, arg := range args {
		switch clean := strings.TrimSpace(arg); clean {
		case "--healthcheck", "-healthcheck", "--healthcheck=true", "-healthcheck=true":
			healthcheck = true
		case "--healthcheck=false", "-healthcheck=false":
			healthcheck = false
		default:
			if strings.HasPrefix(clean, "--healthcheck=") || strings.HasPrefix(clean, "-healthcheck=") {
				return workerconfig.WorkerConfig{}, false, fmt.Errorf("invalid --healthcheck value %q", arg)
			}
			filtered = append(filtered, arg)
		}
	}
	cfg, err := workerconfig.LoadWorkerConfig(filtered)
	return cfg, healthcheck, err
}

func runHealthcheckMode(controlAddr string) int {
	target := strings.TrimSpace(controlAddr)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+target+"/api/ping", nil)
	if target == "" || err != nil {
		return 1
	}
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return 0
	}
	return 1
}

func runListDevicesMode(bootCfg workerconfig.WorkerConfig, hw worker.HardwareInspector, runtimeFS RuntimeHostFS, logger *slog.Logger) int {
	releaseLock, lockErr := acquireDataDirLock(bootCfg.DataDir)
	if lockErr != nil {
		logger.Error("worker_datadir_lock_failed", "data_dir", bootCfg.DataDir, "error", lockErr.Error())
		return 1
	}
	defer releaseLock()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	runtimeDir := runtimeFS.FindExistingRuntime(bootCfg.DataDir, nodecore.LlamaServerBinaryName(runtime.GOOS))
	if runtimeDir == "" {
		eng := buildWorkerEngine(bootCfg, hw, runtimeFS, logger)
		eng.RefreshNetworkBootstrap(ctx)
		var rErr error
		if runtimeDir, rErr = eng.EnsureRuntime(ctx, eng.Snapshot().GatewayURL); rErr != nil {
			logger.Error("worker_runtime_prepare_failed", "error", rErr.Error())
			return 1
		}
	}
	devices, err := hw.ProbeGPUs(ctx, runtimeDir)
	if err != nil {
		logger.Error("worker_hardware_probe_failed", "error", err.Error())
		return 1
	}
	for _, dev := range devices {
		fmt.Printf("%s: %s (%d MiB, %d MiB free)\n", dev.DeviceID, dev.Name, dev.VramTotalMiB, dev.VramFreeMiB)
	}
	return 0
}

func acquireSingletonControlListener(cfg workerconfig.WorkerConfig, logger *slog.Logger) (net.Listener, func()) {
	if running, pid := workerhttp.CheckAlreadyRunning(cfg.ControlAddr); running {
		logger.Error("worker_already_running", "pid", pid, "control_addr", cfg.ControlAddr)
		os.Exit(1)
	}
	releaseLock, lockErr := acquireDataDirLock(cfg.DataDir)
	if lockErr != nil {
		workerhttp.CheckAlreadyRunning(cfg.ControlAddr)
		logger.Error("worker_datadir_lock_failed", "data_dir", cfg.DataDir, "error", lockErr.Error())
		os.Exit(1)
	}
	ln, err := net.Listen("tcp", cfg.ControlAddr)
	if err != nil {
		releaseLock()
		workerhttp.CheckAlreadyRunning(cfg.ControlAddr)
		logger.Error("worker_singleton_listen_failed", "control_addr", cfg.ControlAddr, "error", err.Error())
		os.Exit(1)
	}
	return ln, releaseLock
}

func shutdownOnCancel(ctx context.Context, eng *worker.Engine, srv *http.Server, logger *slog.Logger, done chan<- struct{}) {
	defer close(done)
	<-ctx.Done()
	eng.Stop("Shutting down Worker process...")
	if err := srv.Close(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Warn("worker_ipc_close_failed", "error", err.Error())
	}
}

func runInitialScanAndAutoStart(ctx context.Context, eng *worker.Engine, autoStart bool, logger *slog.Logger) {
	eng.RefreshNetworkBootstrap(ctx)
	snap := eng.Snapshot()
	if ctx.Err() != nil || (!autoStart && !snap.HasWorkerToken && eng.ResolveExistingRuntimeDir() == "") {
		return
	}
	if err := eng.ScanGPUs(ctx, snap.GatewayURL); err != nil {
		if ctx.Err() == nil {
			logger.Warn("worker_initial_gpu_scan_failed", "error", err.Error())
		}
		return
	}
	if ctx.Err() != nil || !autoStart {
		return
	}
	if post := eng.Snapshot(); !post.Running && strings.TrimSpace(post.WorkerToken) != "" {
		if err := eng.Start(worker.StartParams{}); err != nil {
			logger.Warn("worker_autostart_failed", "error", err.Error())
		}
	}
}

func serveControlHTTP(srv *http.Server, ln net.Listener, stop context.CancelFunc, logger *slog.Logger) {
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("worker_ipc_server_failed", "error", err.Error())
		stop()
	}
}
