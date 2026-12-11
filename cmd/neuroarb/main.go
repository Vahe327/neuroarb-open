package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/http/pprof"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"runtime/debug"
	"strconv"
	"syscall"

	"github.com/joho/godotenv"

	"neuroarb/internal/app"
	"neuroarb/internal/config"
	"neuroarb/internal/txgate"
	"neuroarb/pkg/logger"
)

var (
	version   = "dev"
	commit    = "none"
	buildDate = "unknown"
)

func main() {
	// Redirect stderr to a dedicated crash log file that lumberjack won't rotate.
	// Go runtime writes fatal errors (concurrent map panics, etc.) to fd 2 (stderr).
	// After log rotation the shell redirect would point to a deleted file, so crash
	// traces are written to a stable file.
	if crashFile, err := os.OpenFile("logs/neuroarb_crash.log",
		os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644); err == nil {
		syscall.Dup2(int(crashFile.Fd()), int(os.Stderr.Fd()))
		// Don't close crashFile — fd must stay open for the process lifetime.
	}

	// CPU limit: max 3 cores to prevent 100% CPU usage
	maxProcs := 3
	if numCPU := runtime.NumCPU(); numCPU < maxProcs {
		maxProcs = numCPU
	}
	runtime.GOMAXPROCS(maxProcs)

	// CPU limit: apply cpulimit to self (50% per core = 150% total for 3 cores)
	applyCPULimit(maxProcs)

	// Memory optimization: GOMEMLIMIT is the primary memory control.
	// GOGC=100 (default) reduces GC CPU overhead vs previous GOGC=50.
	// The 4GB soft limit ensures Go runs GC more aggressively as memory approaches the limit,
	// preventing OOM without the constant CPU tax of a low GOGC value.
	// Previous GOGC=50 doubled GC frequency = ~20-30% CPU wasted on GC alone.
	debug.SetGCPercent(100)                      // Default: GC at 100% heap growth
	debug.SetMemoryLimit(4 * 1024 * 1024 * 1024) // 4GB soft limit — Go auto-increases GC near this

	// Start pprof on dedicated ServeMux (not DefaultServeMux)
	// to prevent exposing debug endpoints through other HTTP servers
	go func() {
		pprofMux := http.NewServeMux()
		pprofMux.HandleFunc("/debug/pprof/", pprof.Index)
		pprofMux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
		pprofMux.HandleFunc("/debug/pprof/profile", pprof.Profile)
		pprofMux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
		pprofMux.HandleFunc("/debug/pprof/trace", pprof.Trace)
		// Access: go tool pprof http://localhost:6060/debug/pprof/heap
		if err := http.ListenAndServe("127.0.0.1:6060", pprofMux); err != nil {
			fmt.Fprintf(os.Stderr, "pprof server error: %v\n", err)
		}
	}()

	// Log memory stats
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	_ = m // will be used after logger init

	// Load .env file, log non-file-not-found errors
	if err := godotenv.Load(); err != nil {
		if !errors.Is(err, os.ErrNotExist) && !os.IsNotExist(err) {
			// Log parse errors or permission errors, but don't fail startup
			fmt.Fprintf(os.Stderr, "WARN: .env file error (non-fatal): %v\n", err)
		}
		// File not found is expected and silently ignored
	}

	// Parse command line flags
	configPath := flag.String("config", "configs/config.yaml", "Path to configuration file")
	showVersion := flag.Bool("version", false, "Show version information")
	validateOnly := flag.Bool("validate", false, "Validate configuration and exit")
	flag.Parse()

	// Show version if requested
	if *showVersion {
		fmt.Printf("NeuroArb %s\n", version)
		fmt.Printf("Commit: %s\n", commit)
		fmt.Printf("Built: %s\n", buildDate)
		os.Exit(0)
	}

	// Load configuration
	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to load configuration: %v\n", err)
		os.Exit(1)
	}

	// Initialize logger with rotation
	if err := logger.Init(logger.Config{
		Level:       cfg.App.LogLevel,
		Environment: cfg.App.Environment,
		LogFile:     "logs/neuroarb.log",
		MaxSizeMB:   50,
		MaxBackups:  3,
		MaxAgeDays:  7,
		Compress:    true,
	}); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to initialize logger: %v\n", err)
		os.Exit(1)
	}

	logger.Info("Starting NeuroArb",
		logger.String("version", version),
		logger.String("commit", commit),
		logger.String("environment", cfg.App.Environment),
	)

	// Validate only mode
	if *validateOnly {
		logger.Info("Configuration validated successfully")
		os.Exit(0)
	}

	// Create application
	application, err := app.NewApp(cfg)
	if err != nil {
		logger.Fatal("Failed to create application",
			logger.Err(err),
		)
	}

	// Setup signal handling
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)

	// Handle signals in background
	go func() {
		for {
			select {
			case sig := <-sigCh:
				switch sig {
				case syscall.SIGINT, syscall.SIGTERM:
					logger.Info("Received shutdown signal",
						logger.String("signal", sig.String()),
					)
					cancel()
					return

				case syscall.SIGHUP:
					// SIGHUP was discarding new config (`_ = newCfg`).
					// Hot-reload is not safely implementable for all components (blockchain clients,
					// scanner subscriptions, etc.), so we reload the global config only.
					// Components that support runtime reconfiguration can use config.Get().
					logger.Info("Received SIGHUP, reloading global configuration")
					if err := config.Reload(); err != nil {
						logger.Error("Failed to reload configuration",
							logger.Err(err),
						)
						continue
					}
					if reloaded := config.Get(); reloaded != nil {
						txgate.Restrict(reloaded.Trading.Mode)
					}
					logger.Info("Global configuration reloaded successfully (some changes require restart)")
				}

			case <-ctx.Done():
				return
			}
		}
	}()

	// Start application
	if err := application.Start(); err != nil {
		logger.Fatal("Failed to start application",
			logger.Err(err),
		)
	}

	// Wait for shutdown signal
	<-ctx.Done()

	// Graceful shutdown
	logger.Info("Initiating graceful shutdown...")

	if err := application.Stop(); err != nil {
		logger.Error("Error during shutdown",
			logger.Err(err),
		)
	}

	logger.Info("NeuroArb shutdown complete")
}

// applyCPULimit spawns cpulimit on the current process to limit CPU usage.
// limit = 50% per core × maxProcs (e.g., 3 cores → 150% total).
// If cpulimit is not installed, logs a warning and continues without limiting.
func applyCPULimit(maxProcs int) {
	cpulimitPath, err := exec.LookPath("cpulimit")
	if err != nil {
		fmt.Fprintf(os.Stderr, "WARN: cpulimit not found, CPU usage will not be throttled. Install: sudo apt install cpulimit\n")
		return
	}

	pid := os.Getpid()
	limit := strconv.Itoa(maxProcs * 50) // 50% per core

	cmd := exec.Command(cpulimitPath, "-p", strconv.Itoa(pid), "-l", limit)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Pdeathsig: syscall.SIGTERM, // kill cpulimit when parent exits
	}

	if err := cmd.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "WARN: failed to start cpulimit: %v\n", err)
		return
	}

	// Reap cpulimit process in background and log non-zero exit
	go func() {
		if err := cmd.Wait(); err != nil {
			fmt.Fprintf(os.Stderr, "WARN: cpulimit exited with error: %v\n", err)
		}
	}()

	fmt.Fprintf(os.Stderr, "CPU limit applied: %s%% total (%d%% per core × %d cores), cpulimit PID=%d\n",
		limit, 50, maxProcs, cmd.Process.Pid)
}
