package main

import (
	"flag"
	"fmt"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"goProxy/internal/cache"
	"goProxy/internal/config"
	"goProxy/internal/handler"
	"goProxy/internal/ticker"
	"goProxy/internal/tray"
)

var Version = "dev"

const (
	LatestReleaseAPI = "https://api.github.com/repos/Feverqwe/goProxy/releases/latest"
	ReleasesURL      = "https://github.com/Feverqwe/goProxy/releases"
)

type proxyTray interface {
	Start()
	Exit()
	GetQuitChan() <-chan struct{}
	GetReloadChan() <-chan struct{}
	GetReloadRulesChan() <-chan struct{}
	GetOpenConfigChan() <-chan struct{}
	GetCheckUpdateChan() <-chan struct{}
	GetReportChan() <-chan tray.ReportPeriod
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "report" {
		if err := runReportCommand(os.Args[2:], os.Stdout, os.Stderr, time.Now()); err != nil {
			fmt.Fprintf(os.Stderr, "GoProxy report: %v\n", err)
			os.Exit(1)
		}
		return
	}

	defaultConfigPath := config.GetConfigPath()
	configPath := flag.String("config", defaultConfigPath, "Path to configuration file")
	versionFlag := flag.Bool("version", false, "Display version information")
	flag.Parse()

	if *versionFlag {
		version := fmt.Sprintf("GoProxy v%s", Version)
		fmt.Println(version)
		return
	}

	if err := runProxy(*configPath); err != nil {
		fmt.Fprintf(os.Stderr, "GoProxy: %v\n", err)
		os.Exit(1)
	}
}

func runProxy(configPath string) error {
	return runProxyWithTray(configPath, func() proxyTray { return tray.NewTrayManager() })
}

func runProxyWithTray(configPath string, newTray func() proxyTray) error {
	cacheManager := cache.NewCacheManager()

	configMutex := &sync.Mutex{}
	currentConfig, err := config.LoadConfig(configPath, cacheManager, nil, true, nil, false)
	if err != nil {
		return err
	}

	logger := currentConfig.GetLogger()
	defer logger.Close()
	proxyHandler := handler.NewProxyHandler(currentConfig, cacheManager, logger)

	var currentHTTPServer *runningHTTPServer
	var currentSOCKS5Server *runningSOCKS5Server

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGHUP, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigChan)

	trayManager := newTray()
	var reportMutex sync.Mutex
	var reportWG sync.WaitGroup

	bindServer := func(addr string) (*runningHTTPServer, error) {
		if addr == "" {
			return nil, nil
		}
		return bindHTTPProxyServer(addr, proxyHandler)
	}
	startServer := func(server *runningHTTPServer, addr string) {
		if server == nil {
			return
		}
		logger.Info("Starting proxy server on %s", addr)
		serveErr := server.serve()
		go func() {
			if err := <-serveErr; err != nil {
				logger.Error("Server error: %v", err)
			}
		}()
	}

	bindSocksServer := func(addr string) (*runningSOCKS5Server, error) {
		if addr == "" {
			return nil, nil
		}
		sh := handler.NewSocksHandler(proxyHandler)
		server, err := bindSOCKS5ProxyServer(addr, sh)
		if err != nil {
			sh.Close()
			return nil, err
		}
		return server, nil
	}
	startSocksServer := func(server *runningSOCKS5Server, addr string) {
		if server == nil {
			return
		}
		logger.Info("Starting SOCKS5 server on %s", addr)
		serveErr := server.serve()
		go func() {
			if err := <-serveErr; err != nil {
				logger.Debug("SOCKS5 server closed: %v", err)
			}
		}()
	}

	tickerManager := ticker.NewTickerManager()

	reloadConfiguration := func(trigger string, forceReload bool) {
		configMutex.Lock()
		defer configMutex.Unlock()

		logger.Info("%s: reloading configuration...", trigger)

		newConfig, err := currentConfig.ReloadConfig(proxyHandler.GetHTTPClient, forceReload)
		if err != nil {
			logger.Error("Error reloading configuration: %v", err)
			return
		}

		prevAutoReloadHours := currentConfig.AutoReloadHours
		prevListenHttpAddr := currentConfig.ListenHttpAddr
		prevListenSocksAddr := currentConfig.ListenSocksAddr

		// Prepare every replacement before closing an old listener or publishing
		// the new routing configuration. A later bind failure must undo all work.
		newHTTPServer := currentHTTPServer
		newSOCKS5Server := currentSOCKS5Server
		if newConfig.ListenHttpAddr != prevListenHttpAddr {
			newHTTPServer, err = bindServer(newConfig.ListenHttpAddr)
			if err != nil {
				logger.Error("Reload rejected: HTTP listener: %v", err)
				return
			}
		}

		if newConfig.ListenSocksAddr != prevListenSocksAddr {
			newSOCKS5Server, err = bindSocksServer(newConfig.ListenSocksAddr)
			if err != nil {
				if newHTTPServer != currentHTTPServer {
					if err := newHTTPServer.Close(); err != nil {
						logger.Error("Error discarding replacement HTTP server: %v", err)
					}
				}
				logger.Error("Reload rejected: SOCKS5 listener: %v", err)
				return
			}
		}

		logger.Reconfigure(newConfig)
		proxyHandler.UpdateConfig(newConfig, cacheManager)
		currentConfig = newConfig
		if newHTTPServer != currentHTTPServer {
			if currentHTTPServer != nil {
				logger.Info("Stopping old HTTP server...")
				if err := currentHTTPServer.Close(); err != nil {
					logger.Error("Error closing old HTTP server: %v", err)
				}
			}
			currentHTTPServer = newHTTPServer
			startServer(currentHTTPServer, newConfig.ListenHttpAddr)
		}
		if newSOCKS5Server != currentSOCKS5Server {
			if currentSOCKS5Server != nil {
				logger.Info("Stopping old SOCKS5 server...")
				if err := currentSOCKS5Server.Close(); err != nil {
					logger.Error("Error closing old SOCKS5 server: %v", err)
				}
			}
			currentSOCKS5Server = newSOCKS5Server
			startSocksServer(currentSOCKS5Server, newConfig.ListenSocksAddr)
		}
		if newConfig.AutoReloadHours != prevAutoReloadHours {
			tickerManager.StartTicker(newConfig.AutoReloadHours)
		}
	}

	currentHTTPServer, err = bindServer(currentConfig.ListenHttpAddr)
	if err != nil {
		return err
	}
	currentSOCKS5Server, err = bindSocksServer(currentConfig.ListenSocksAddr)
	if err != nil {
		if currentHTTPServer != nil {
			_ = currentHTTPServer.Close()
		}
		return err
	}

	startServer(currentHTTPServer, currentConfig.ListenHttpAddr)
	startSocksServer(currentSOCKS5Server, currentConfig.ListenSocksAddr)
	tickerManager.StartTicker(currentConfig.AutoReloadHours)

	eventLoopDone := make(chan struct{})
	go func() {
		defer close(eventLoopDone)
		for {
			select {
			case <-trayManager.GetQuitChan():
				return
			case sig := <-sigChan:
				switch sig {
				case syscall.SIGHUP:
					reloadConfiguration("Received SIGHUP signal", false)
				case os.Interrupt, syscall.SIGTERM:
					logger.Info("Received interrupt signal, shutting down...")
					trayManager.Exit()
					return
				}
			case <-trayManager.GetReloadChan():
				reloadConfiguration("Manual reload from tray", false)
			case <-trayManager.GetReloadRulesChan():
				reloadConfiguration("Force reload rules from tray", true)
			case <-trayManager.GetOpenConfigChan():
				config.OpenConfigDirectory(configPath, logger)
			case <-trayManager.GetCheckUpdateChan():
				tray.CheckForUpdates(Version, LatestReleaseAPI, ReleasesURL, logger)
			case period := <-trayManager.GetReportChan():
				reportConfig := currentConfig
				reportWG.Add(1)
				go func() {
					defer reportWG.Done()
					reportMutex.Lock()
					defer reportMutex.Unlock()
					generateAndOpenTrayReport(reportConfig, period, time.Now(), logger)
				}()
			case <-tickerManager.GetReloadChan():
				reloadConfiguration("Periodic update", false)
			}
		}
	}()

	trayManager.Start()
	<-eventLoopDone

	tickerManager.StopOldTicker()
	configMutex.Lock()
	logger.Info("Shutting down...")
	if currentHTTPServer != nil {
		_ = currentHTTPServer.Close()
	}
	if currentSOCKS5Server != nil {
		_ = currentSOCKS5Server.Close()
	}
	configMutex.Unlock()
	reportWG.Wait()
	logger.Info("Proxy server stopped")

	return nil
}
