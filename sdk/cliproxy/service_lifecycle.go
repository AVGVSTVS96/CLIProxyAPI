package cliproxy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/api"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/handoff"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/redisqueue"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	agentusage "github.com/router-for-me/CLIProxyAPI/v8/internal/usage"
	sdkaccess "github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

// Run starts the service and blocks until the context is cancelled or the server stops.
// It initializes all components including authentication, file watching, HTTP server,
// and starts processing requests. The method blocks until the context is cancelled.
//
// Parameters:
//   - ctx: The context for controlling the service lifecycle
//
// Returns:
//   - error: An error if the service fails to start or run
func (s *Service) Run(ctx context.Context) error {
	if s == nil {
		return fmt.Errorf("cliproxy: service is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, runCancel := context.WithCancel(ctx)
	s.cfgMu.Lock()
	s.antigravityContext = ctx
	s.cfgMu.Unlock()
	s.homeMu.Lock()
	s.runCancel = runCancel
	s.homeMu.Unlock()
	defer func() {
		runCancel()
		s.homeMu.Lock()
		if s.runCancel != nil {
			s.runCancel = nil
		}
		s.homeMu.Unlock()
	}()

	s.startModelCatalogUpdaters(ctx)
	if !registry.WaitForModelCatalogs(ctx, 10*time.Second) {
		log.Warn("model catalogs still loading after 10s; serving with the embedded ones until they arrive")
	}

	usage.StartDefault(ctx)
	cfg := s.currentConfig()
	homeEnabled := cfg != nil && cfg.Home.Enabled
	if homeEnabled {
		s.cfgMu.Lock()
		forceHomeRuntimeConfig(s.cfg)
		cfg = s.cfg
		s.cfgMu.Unlock()
		s.applyKVStoreConfig(cfg)
		redisqueue.SetUsageStatisticsEnabled(true)
	}

	defer func() {
		drain := shutdownDrain
		if s.handedOver {
			drain = handoffDrain
		}
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), drain)
		defer shutdownCancel()
		if errShutdown := s.Shutdown(shutdownCtx); errShutdown != nil {
			log.Errorf("service shutdown returned error: %v", errShutdown)
		}
	}()

	if !homeEnabled {
		if errEnsureAuthDir := s.ensureAuthDir(); errEnsureAuthDir != nil {
			return errEnsureAuthDir
		}
		s.applyKVStoreConfig(cfg)
	}

	s.applyRetryConfig(cfg)
	s.configureCooldownStateStore(cfg)

	s.registerPluginAuthParser()
	if s.coreManager != nil && !homeEnabled {
		s.coreManager.SetStandby(handoff.Inherited())
		if errLoad := s.coreManager.Load(ctx); errLoad != nil {
			log.Warnf("failed to load auth store: %v", errLoad)
		}
		s.registerConfigAPIKeyAuths(coreauth.WithSkipPersist(ctx), cfg)
		if cfg != nil && cfg.SaveCooldownStatus {
			if errRestoreCooldown := s.coreManager.RestoreCooldownStates(ctx); errRestoreCooldown != nil {
				log.Warnf("failed to restore cooldown state: %v", errRestoreCooldown)
			}
		}
		s.registerAvailableExecutors(ctx, executorRegistrationOptions{
			includeBaseline: true,
			auths:           s.coreManager.List(),
		})
		// Publish the loaded auths' models before serving, so a restart never answers
		// live requests with "unknown provider" while the watcher catches up.
		s.registerModelsForAuthBatch(ctx, s.coreManager.List())
		s.coreManager.RefreshSchedulerAll()
		if !handoff.Inherited() {
			s.restoreSessionBindings()
		}
		interval := 15 * time.Minute
		s.coreManager.StartAutoRefresh(ctx, interval)
		log.Infof("core auth auto-refresh started (interval=%s)", interval)
		coreauth.StartPoolSampler(ctx, s.coreManager, func() string {
			s.cfgMu.RLock()
			defer s.cfgMu.RUnlock()
			return "claude-cli/" + helps.DefaultClaudeVersion(s.cfg) + " (external, cli)"
		})
	}
	if cfg != nil {
		agentusage.SetReceipts(cfg.Usage.Receipts)
	}
	if cfg != nil && cfg.Usage.StateDir != "" {
		if local, errUsage := agentusage.Open(cfg.Usage); errUsage != nil {
			log.Errorf("usage: %v", errUsage)
		} else {
			s.serverOptions = append(s.serverOptions, api.WithUsageStore(local))
			done := make(chan struct{})
			usageCtx, cancelUsage := context.WithCancel(ctx)
			s.usageStop = func() { cancelUsage(); <-done; local.Close() }
			go func() {
				defer close(done)
				if errRun := local.Run(usageCtx); errRun != nil {
					log.Errorf("usage collection stopped: %v", errRun)
				}
			}()
		}
	}

	if !homeEnabled {
		s.startCopilotCatalogRefresh(ctx)
		tokenResult, err := s.tokenProvider.Load(ctx, cfg)
		if err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
		if tokenResult == nil {
			tokenResult = &TokenClientResult{}
		}

		apiKeyResult, err := s.apiKeyProvider.Load(ctx, cfg)
		if err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
		if apiKeyResult == nil {
			apiKeyResult = &APIKeyClientResult{}
		}
	}

	// legacy clients removed; no caches to refresh

	s.ensureWebsocketGateway()
	if homeEnabled {
		s.registerAvailableExecutors(ctx, executorRegistrationOptions{
			includeBaseline: true,
		})
		// Home mode does not expose in-process Redis RESP usage output; usage is forwarded to home instead.
		redisqueue.SetEnabled(true)
	}

	// handlers no longer depend on legacy clients; pass nil slice initially
	s.server = api.NewServer(cfg, s.coreManager, s.accessManager, s.configPath, s.serverOptions...)
	if !handoff.Inherited() {
		s.server.RestoreCacheWarm()
	}
	s.syncPluginRuntimeConfig(ctx)
	if homeEnabled {
		s.configRuntimeMu.Lock()
		s.syncPluginModelRuntime(ctx)
		s.configRuntimeMu.Unlock()
	}

	if s.authManager == nil {
		s.authManager = newDefaultAuthManager()
	}

	if homeEnabled {
		s.startHomeSubscriber(ctx)
	}

	if s.server != nil && s.wsGateway != nil {
		s.server.AttachWebsocketRoute(s.wsGateway.Path(), s.wsGateway.Handler())
		s.server.SetWebsocketAuthChangeHandler(func(oldEnabled, newEnabled bool) {
			if oldEnabled == newEnabled {
				return
			}
			if !oldEnabled && newEnabled {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if errStop := s.wsGateway.Stop(ctx); errStop != nil {
					log.Warnf("failed to reset websocket connections after ws-auth change %t -> %t: %v", oldEnabled, newEnabled, errStop)
					return
				}
				log.Debugf("ws-auth enabled; existing websocket sessions terminated to enforce authentication")
				return
			}
			log.Debugf("ws-auth disabled; existing websocket sessions remain connected")
		})
	}

	if s.hooks.OnBeforeStart != nil {
		s.hooks.OnBeforeStart(s.currentConfig())
	}

	s.serverErr = make(chan error, 1)
	go func() {
		if errStart := s.server.Start(); errStart != nil {
			s.serverErr <- errStart
		} else {
			s.serverErr <- nil
		}
	}()

	time.Sleep(100 * time.Millisecond)
	if currentCfg := s.currentConfig(); currentCfg != nil {
		fmt.Printf("API server started successfully on: %s:%d\n", currentCfg.Host, currentCfg.Port)
	}

	s.configRuntimeMu.Lock()
	currentCfg := s.currentConfig()
	s.applyPprofConfig(currentCfg)
	s.applyDiscoveryConfig(currentCfg)
	s.configRuntimeMu.Unlock()

	if s.hooks.OnAfterStart != nil {
		s.hooks.OnAfterStart(s)
	}

	if !homeEnabled {
		var watcherWrapper *WatcherWrapper
		reloadCallback := func(newCfg *config.Config) { s.applyWatcherConfigUpdate(newCfg) }

		authDir := ""
		if currentCfg := s.currentConfig(); currentCfg != nil {
			authDir = currentCfg.AuthDir
		}
		watcherWrapper, errCreate := s.watcherFactory(s.configPath, authDir, reloadCallback)
		if errCreate != nil {
			return fmt.Errorf("cliproxy: failed to create watcher: %w", errCreate)
		}
		s.setWatcher(watcherWrapper)
		s.ensureAuthUpdateQueue(ctx)
		if s.authUpdates != nil {
			watcherWrapper.SetAuthUpdateQueue(s.authUpdates)
		}
		watcherWrapper.SetConfig(s.currentConfig())
		s.registerPluginAuthParser()

		watcherCtx, watcherCancel := context.WithCancel(context.Background())
		s.cfgMu.Lock()
		s.watcherCancel = watcherCancel
		s.cfgMu.Unlock()
		if errStart := watcherWrapper.Start(watcherCtx); errStart != nil {
			return fmt.Errorf("cliproxy: failed to start watcher: %w", errStart)
		}
		log.Info("file watcher started for config and auth directory changes")
		s.configRuntimeMu.Lock()
		s.syncPluginModelRuntime(ctx)
		s.configRuntimeMu.Unlock()
	}

	s.registerModelRefreshCallback()
	if !homeEnabled {
		go s.runAntigravityModelRefresh(ctx)
	}

	if handoff.Inherited() {
		if errTakeover := handoff.Complete(s.restoreRunState); errTakeover != nil {
			return fmt.Errorf("take over from the old process: %w", errTakeover)
		}
		log.Info("handoff: took over the listening socket from the old process")
	}

	s.stopCheckpoints = s.checkpointRunState(ctx)

	reloads := handoff.Requests()
	for {
		select {
		case <-ctx.Done():
			log.Debug("service context cancelled, shutting down...")
			return ctx.Err()
		case errServer := <-s.serverErr:
			return errServer
		case <-reloads:
			if errHandOff := s.handOff(); errHandOff != nil {
				log.Errorf("handoff: %v; this process keeps serving", errHandOff)
				continue
			}
			return nil
		}
	}
}

// handOff starts the binary on disk, lets it take the listening socket once it is fully
// up, then returns so this process finishes its in-flight requests and exits.
func (s *Service) handOff() error {
	if s.server == nil {
		return errors.New("no server to hand over")
	}
	file, errFile := s.server.ListenerFile()
	if errFile != nil {
		return errFile
	}
	// The new process reads the credentials as this one leaves them and owns them from then on.
	s.coreManager.SetStandby(true)
	successor, errBegin := handoff.Begin(file)
	_ = file.Close()
	if errBegin != nil {
		s.coreManager.SetStandby(false)
		return errBegin
	}
	log.Info("handoff: started the new process")
	if errReady := successor.Ready(2 * time.Minute); errReady != nil {
		successor.Abort()
		s.coreManager.SetStandby(false)
		return errReady
	}
	s.server.StopAccepting()
	s.saveRunState()
	s.handedOver = true
	if errCommit := successor.Commit(); errCommit != nil {
		log.Errorf("handoff: new process failed while taking over (%v); systemd restarts the service", errCommit)
	} else {
		log.Info("handoff: new process serves; finishing in-flight requests")
	}
	return nil
}

// shutdownDrain bounds how long a stop waits for in-flight requests, such as long model
// streams, to finish; the service unit's TimeoutStopSec must exceed it.
const shutdownDrain = 3 * time.Minute

// handoffDrain bounds the drain after a reload: nobody waits on it then, and an answer cut
// short is paid for again.
const handoffDrain = 15 * time.Minute

// Shutdown stops background workers and immediately closes the HTTP server.
// It ensures all resources are properly cleaned up and connections are closed.
// The shutdown is idempotent and can be called multiple times safely.
//
// Parameters:
//   - ctx: The context for controlling the shutdown timeout
//
// Returns:
//   - error: An error if shutdown fails
func (s *Service) Shutdown(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var refreshErr error
	if s.coreManager != nil {
		s.shutdownRefreshWaiters.Add(1)
		errStopRefresh := s.coreManager.StopAutoRefreshContext(ctx)
		if errStopRefresh != nil {
			log.Errorf("failed to stop auth auto-refresh: %v", errStopRefresh)
			refreshErr = errStopRefresh
			if s.shutdownRefreshWaiters.Add(-1) > 0 || !s.shutdownCleanupStarted.CompareAndSwap(false, true) {
				return refreshErr
			}
		} else {
			s.shutdownRefreshWaiters.Add(-1)
		}
	}

	var shutdownErr error
	s.shutdownOnce.Do(func() {
		s.shutdownCleanupStarted.Store(true)

		s.homeMu.Lock()
		runCancel := s.runCancel
		s.homeMu.Unlock()
		if runCancel != nil {
			runCancel()
		}
		s.cfgMu.RLock()
		catalogs := s.copilotCatalogs
		s.cfgMu.RUnlock()
		if catalogs != nil {
			catalogs.cancel()
			select {
			case <-catalogs.done:
			case <-ctx.Done():
				shutdownErr = ctx.Err()
			}
		}

		s.homeLifecycleMu.Lock()
		if supervisor := s.homeSupervisor; supervisor != nil {
			s.homeConfigCommitMu.Lock()
			supervisor.cancel()
			s.homeConfigCommitMu.Unlock()
			<-supervisor.done
		}
		s.homeMu.Lock()
		homeCancel := s.homeCancel
		homeClient := s.homeClient
		homeRegistry := s.homeRegistry
		homeDispatchBundle := s.homeDispatchBundle
		homeForwarder := s.homeLogForwarder
		homeForwarderClient := s.homeLogForwarderClient
		s.homeGeneration++
		s.homeCancel = nil
		s.homeClient = nil
		s.homeRegistry = nil
		s.homeDispatchBundle = nil
		s.homeDrainBound = 0
		s.homeLogForwarder = nil
		s.homeLogForwarderClient = nil
		s.homeMu.Unlock()
		if s.coreManager != nil {
			s.coreManager.ClearHomeDispatchBundle(homeDispatchBundle)
		}
		home.ClearCurrentIf(homeClient)
		if homeCancel != nil {
			homeCancel()
		}
		if homeRegistry != nil {
			if errClose := homeRegistry.Close(); errClose != nil {
				log.WithError(errClose).Warn("failed to close Home execution registry during shutdown")
			}
		}
		if homeClient != nil {
			homeClient.Close()
		}
		if homeForwarder != nil {
			if homeForwarderClient == homeClient {
				homeForwarder.Deactivate(homeClient)
			}
			homeForwarder.Stop()
		}
		s.homeLifecycleMu.Unlock()

		// legacy refresh loop removed; only stopping core auth manager below

		s.cfgMu.RLock()
		watcherCancel := s.watcherCancel
		s.cfgMu.RUnlock()
		if watcherCancel != nil {
			watcherCancel()
		}
		if watcher := s.currentWatcher(); watcher != nil {
			if err := watcher.Stop(); err != nil {
				log.Errorf("failed to stop file watcher: %v", err)
				shutdownErr = errors.Join(shutdownErr, err)
			}
		}
		if s.wsGateway != nil {
			if err := s.wsGateway.Stop(ctx); err != nil {
				log.Errorf("failed to stop websocket gateway: %v", err)
				if shutdownErr == nil {
					shutdownErr = err
				}
			}
		}
		if s.authQueueStop != nil {
			s.authQueueStop()
			s.authQueueStop = nil
		}

		if errShutdownPprof := s.shutdownPprof(ctx); errShutdownPprof != nil {
			log.Errorf("failed to stop pprof server: %v", errShutdownPprof)
			if shutdownErr == nil {
				shutdownErr = errShutdownPprof
			}
		}

		if errShutdownDiscovery := s.shutdownDiscovery(); errShutdownDiscovery != nil {
			log.Errorf("failed to stop discovery advertiser: %v", errShutdownDiscovery)
			if shutdownErr == nil {
				shutdownErr = errShutdownDiscovery
			}
		}

		// no legacy clients to persist

		if s.server != nil {
			if errStop := s.server.Stop(ctx); errStop != nil {
				log.Errorf("error stopping API server: %v", errStop)
				if shutdownErr == nil {
					shutdownErr = errStop
				}
			}
		}
		if !s.handedOver {
			s.saveRunState()
		}

		if s.pluginHost != nil {
			sdktranslator.SetPluginHooks(nil)
			sdkAuth.RegisterPluginAuthParser(nil)
			if watcher := s.currentWatcher(); watcher != nil {
				watcher.SetPluginAuthParser(nil)
			}
			s.pluginHost.ApplyConfig(ctx, &config.Config{})
			s.pluginHost.RegisterModels(ctx, registry.GetGlobalRegistry())
			s.registerAvailableExecutors(ctx, executorRegistrationOptions{
				includePlugins: true,
			})
			s.pluginHost.RegisterFrontendAuthProviders()
			s.pluginHost.ShutdownAllContext(ctx)
			if s.accessManager != nil {
				s.accessManager.SetProviders(sdkaccess.RegisteredProviders())
			}
		}

		if errShutdownKV := s.shutdownKVStore(); errShutdownKV != nil {
			log.Errorf("failed to stop local kv store: %v", errShutdownKV)
			if shutdownErr == nil {
				shutdownErr = errShutdownKV
			}
		}

		s.shutdownAntigravitySnapshotTracking()
		helps.RetireProxyPoolPublisher(s.proxyPoolPublisher)
		usage.StopDefault()
		if s.usageStop != nil {
			s.usageStop()
		}
	})
	return errors.Join(refreshErr, shutdownErr)
}

func (s *Service) ensureAuthDir() error {
	cfg := s.currentConfig()
	authDir := ""
	if cfg != nil {
		authDir = cfg.AuthDir
	}
	info, err := os.Stat(authDir)
	if err != nil {
		if os.IsNotExist(err) {
			if mkErr := os.MkdirAll(authDir, 0o755); mkErr != nil {
				return fmt.Errorf("cliproxy: failed to create auth directory %s: %w", authDir, mkErr)
			}
			log.Infof("created missing auth directory: %s", authDir)
			return nil
		}
		return fmt.Errorf("cliproxy: error checking auth directory %s: %w", authDir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("cliproxy: auth path exists but is not a directory: %s", authDir)
	}
	return nil
}

// startModelCatalogUpdaters applies the same catalog policy for SDK and CLI users.
func (s *Service) startModelCatalogUpdaters(ctx context.Context) {
	s.cfgMu.RLock()
	cfg := s.cfg
	s.cfgMu.RUnlock()
	proxyURL := ""
	if cfg != nil {
		registry.StartModelCatalogUpdatersWithProxyProvider(ctx, cfg.Models, cfg.Home.Enabled, s.currentProxyURL)
		proxyURL = cfg.ProxyURL
	}
	executor.StartXAIVersionUpdater(ctx, proxyURL)
	sdkAuth.StartAntigravityVersionUpdaterWithProxyProvider(ctx, s.currentProxyURL)
}

func (s *Service) currentProxyURL() string {
	cfg := s.currentConfig()
	if cfg == nil {
		return ""
	}
	return cfg.ProxyURL
}

// restoreRunState picks up what the last run handed over: session bindings and the
// sessions it was keeping warm.
func (s *Service) restoreRunState() {
	s.coreManager.SetStandby(false)
	s.restoreSessionBindings()
	s.server.RestoreCacheWarm()
}

// saveRunState hands session bindings and the sessions being kept warm to the next run.
func (s *Service) saveRunState() {
	if s.stopCheckpoints != nil {
		s.stopCheckpoints()
	}
	s.saveSessionBindings()
	s.server.SaveCacheWarm()
}

// runStateCheckpointEvery bounds what a killed or crashed run loses: a session bound in its
// last half minute lands on a fresh account, and every other keeps its prompt cache.
const runStateCheckpointEvery = 30 * time.Second

// cacheWarmCheckpointEvery is slower: the sessions kept warm carry whole conversations,
// megabytes in all, and a session needs warming only after most of an hour idle. One that
// sent in a killed run's last minutes still has its cache, and its older checkpointed
// request still keeps most of its conversation warm.
const cacheWarmCheckpointEvery = 10 * time.Minute

// checkpointRunState writes session bindings and the sessions kept warm while the run lasts,
// since a run that is killed, crashes or loses its machine never reaches saveRunState.
func (s *Service) checkpointRunState(ctx context.Context) func() {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		bindings := time.NewTicker(runStateCheckpointEvery)
		defer bindings.Stop()
		warm := time.NewTicker(cacheWarmCheckpointEvery)
		defer warm.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-bindings.C:
				if s.coreManager != nil {
					if _, err := s.coreManager.SaveSessionBindings(); err != nil {
						log.Warnf("session-affinity: could not checkpoint bindings: %v", err)
					}
				}
			case <-warm.C:
				if err := s.server.CheckpointCacheWarm(); err != nil {
					log.Warnf("cache warm: could not checkpoint sessions: %v", err)
				}
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

func (s *Service) restoreSessionBindings() {
	restored, errRestore := s.coreManager.RestoreSessionBindings()
	if errRestore != nil {
		log.Warnf("session-affinity: could not restore the last run's bindings: %v", errRestore)
		return
	}
	if restored > 0 {
		log.Infof("session-affinity: restored %d session bindings from the last run", restored)
	}
}

func (s *Service) saveSessionBindings() {
	if s.coreManager == nil {
		return
	}
	saved, errSave := s.coreManager.SaveSessionBindings()
	if errSave != nil {
		log.Errorf("session-affinity: could not save bindings for the next run: %v", errSave)
		return
	}
	if saved > 0 {
		log.Infof("session-affinity: saved %d session bindings for the next run", saved)
	}
}
