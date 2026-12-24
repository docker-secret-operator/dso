package cli

import (
	"context"
	"errors"
	"fmt"
	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/internal/audit/integrity"
	"github.com/docker-secret-operator/dso/internal/auditgate"
	"io"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/docker-secret-operator/dso/internal/agent"
	"github.com/docker-secret-operator/dso/internal/notify"
	"github.com/docker-secret-operator/dso/internal/providers"
	dsoProxy "github.com/docker-secret-operator/dso/internal/proxy"
	"github.com/docker-secret-operator/dso/internal/server"
	"github.com/docker-secret-operator/dso/internal/watcher"
	"github.com/docker-secret-operator/dso/pkg/config"
	"github.com/docker-secret-operator/dso/pkg/observability"
	"github.com/docker/docker/client"
	"github.com/spf13/cobra"
	"go.uber.org/zap"
)

// performPreflightChecks validates system health before marking agent as ready (Fix #5)
// testTriggerDirs is set only by tests. When non-nil the agent builds its
// trigger engine on these state and lock directories instead of the production
// /var/lib/dso defaults, which an unprivileged process (CI, a developer
// machine) cannot create. NewAgentCmd stays the only caller of
// agent.NewTriggerEngine (TestAllAgentStartupPathsGoThroughTheEnforcement).
var testTriggerDirs func() (stateDir, lockDir string)

// testDurableAuditPath redirects the durable audit ledger in tests. It is an unexported variable only test
// code can set: it is deliberately not reachable from configuration, flags or the environment, so a
// production build always uses agent.DurableAuditPath().
var testDurableAuditPath func() string

func performPreflightChecks(ctx context.Context, logger *zap.Logger,
	storeManager *providers.SecretStoreManager, cache *agent.SecretCache) error {

	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	logger.Info("Running preflight checks...")

	// Check 1: Verify cache is operational
	if cache == nil {
		logger.Error("Secret cache not initialized")
		return fmt.Errorf("secret cache not initialized")
	}
	logger.Info("✓ Cache is operational")

	// Check 2: Verify store manager is operational
	if storeManager == nil {
		logger.Error("Secret store manager not initialized")
		return fmt.Errorf("secret store manager not initialized")
	}
	logger.Info("✓ Store manager is operational")

	// Check 3: Verify context is not already cancelled
	select {
	case <-checkCtx.Done():
		logger.Error("Preflight check timeout or context cancelled")
		return checkCtx.Err()
	default:
	}

	logger.Info("✓ All preflight checks passed")
	return nil
}

// newTriggerEngine builds the agent's trigger engine with the production
// /var/lib/dso state and lock directories. Tests replace it so running the
// agent command never needs (or writes to) those host directories.
var newTriggerEngine = agent.NewTriggerEngine

func NewAgentCmd() *cobra.Command {
	var socketPath string
	var driverSocket string
	var apiAddr string
	var metricsAddr string

	cmd := &cobra.Command{
		Use:   "agent",
		Short: "Run the DSO background reconciliation engine",
		Long:  `The agent command starts the DSO reconciliation loop, Unix socket server, and Docker Secret Driver interface.`,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkRemovedDriverFlag(cmd.Flags().Changed("driver-socket"), driverSocket, cmd.ErrOrStderr()); err != nil {
				return err
			}
			parent := cmd.Context()
			if parent == nil {
				parent = context.Background()
			}
			// Register signal handlers before any blocking work so SIGTERM during
			// startup is never silently dropped.
			ctx, stop := signal.NotifyContext(parent, syscall.SIGINT, syscall.SIGTERM)
			defer stop()

			// onFail holds teardown steps for everything started so far. A
			// startup failure runs them in reverse and returns the error to the
			// CLI entrypoint (which exits non-zero) instead of terminating the
			// process from here, so servers and goroutines are not leaked.
			var onFail []func()
			fail := func(what string, err error) error {
				for i := len(onFail) - 1; i >= 0; i-- {
					onFail[i]()
				}
				return fmt.Errorf("%s: %w", what, err)
			}

			logger, _ := observability.NewLogger("info", "console", false)
			defer func() {
				_ = logger.Sync()
			}()

			cfgPath := ResolveConfig()
			if err := config.CheckDaemonTrust(cfgPath); err != nil {
				return fail("agent refused the configuration file "+cfgPath, err)
			}
			cfg, err := config.LoadConfigWithOwnerID(cfgPath)
			if err != nil {
				return fail("agent failed to load configuration "+cfgPath+" (check that the path exists and is allowed)", err)
			}

			if advisory := config.PermissionAdvisory(cfgPath); advisory != "" {
				logger.Warn(advisory)
			}

			// Durable audit ownership is taken FIRST, before the runtime directory, trigger engine, applied-version
			// ledger, IPC socket, Docker driver socket or anything else with an external side effect: a process
			// that cannot own the ledger (audit.ErrAuditLocked), cannot verify it, or finds an unsafe path must
			// exit without having touched anything a running owner depends on. Durable audit is required
			// (agent.audit.durable=required, the only supported mode); there is no best-effort fallback.
			auditPath := agent.DurableAuditPath()
			if testDurableAuditPath != nil {
				auditPath = testDurableAuditPath()
			}
			auditGate, closeAudit, aerr := startAgentAudit(logger, auditPath)
			if aerr != nil {
				return fail("durable audit ownership is required (agent.audit.durable=required)", aerr)
			}
			onFail = append(onFail, closeAudit)
			// H2-E: bounded, non-sensitive audit-health metrics (dso_audit_*), read at scrape time.
			observability.SetAuditHealthFunc(func() observability.AuditHealthSnapshot {
				st := audit.CurrentDurableStatus()
				return observability.AuditHealthSnapshot{
					Healthy: st.Healthy, RecoveryRequired: st.RecoveryRequired, CriticalEligible: st.CriticalEligible,
					LostEvents: st.LostEvents, UnknownEvents: st.UnknownEvents, RejectedEvents: st.RejectedEvents,
					DroppedEvents: st.DroppedEvents, TelemetryDropped: st.TelemetryDropped,
				}
			})
			onFail = append(onFail, func() { observability.SetAuditHealthFunc(nil) })
			var reconciliation atomic.Pointer[agent.TriggerEngine]
			observability.SetRuntimeSamplesFunc(auditRuntimeSamples(auditPath, reconciliation.Load))
			onFail = append(onFail, func() { observability.SetRuntimeSamplesFunc(nil) })

			// Establish the runtime-directory security invariant (root:dso 0750,
			// never a symlink) BEFORE anything is created in it: the trigger
			// engine, IPC socket, driver socket and event store all come after
			// this point. A root agent that cannot establish it does not start.
			if err := establishAgentRuntimeDir(logger, currentEUID()); err != nil {
				return fail("agent runtime directory is not safe", err)
			}

			// Initialize Cache & Store
			cache := agent.NewSecretCache(5 * time.Minute)
			defer cache.Close()
			storeManager := providers.NewSecretStoreManager(logger)
			defer storeManager.Shutdown()

			// Initialize Reloader (Watcher)
			reloader, err := watcher.NewReloaderController(logger)
			if err != nil {
				return fail("failed to initialize reloader controller", err)
			}

			// Initialize Docker Client (for crash recovery and container management)
			dockerCli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
			if err != nil {
				return fail("failed to initialize Docker client", err)
			}
			onFail = append(onFail, func() { _ = dockerCli.Close() })

			// Initialize DSO Proxy Manager — owns host port bindings for zero-downtime
			// rotation on port-bound containers (MySQL, etc.). Scans existing containers
			// with the dso.host_ports label and binds their ports immediately so traffic
			// is never interrupted during secret rotation.
			proxyManager := dsoProxy.NewManager(logger)
			proxyManager.SetOwnerID(cfg.Agent.OwnerID)
			if len(cfg.Proxy.AllowedHostPorts) > 0 {
				// SEC-7 full fix: cross-check container-declared host ports
				// against an operator-supplied allow-list before ScanAndRegister
				// (and any later EnsurePort call) binds anything.
				if err := proxyManager.SetAllowedHostPorts(cfg.Proxy.AllowedHostPorts); err != nil {
					return fail("invalid proxy.allowed_host_ports configuration", err)
				}
			}
			reloader.ProxyManager = proxyManager
			onFail = append(onFail, func() { _ = proxyManager.Stop(10 * time.Second) })

			// Initialize Trigger Engine (owns the rotation journal).
			var trigger *agent.TriggerEngine
			if testTriggerDirs != nil {
				stateDir, lockDir := testTriggerDirs()
				trigger, err = agent.NewTriggerEngineWithDirs(cache, storeManager, reloader, logger, cfg, dockerCli, stateDir, lockDir)
			} else {
				trigger, err = agent.NewTriggerEngine(cache, storeManager, reloader, logger, cfg, dockerCli)
			}
			if err != nil {
				return fail("failed to initialize trigger engine", err)
			}
			// No rotation may be dispatched, by any path, until startup recovery
			// has settled (released by trigger.StartAll).
			reconciliation.Store(trigger)
			trigger.BeginStartup()

			// Rebuild the proxy routing table from running containers. The scan is
			// journal-gated (a candidate of an unsettled rotation is HELD, not
			// routed) and runs before recovery, whose RoutingVerifier reads this
			// same in-process table; held candidates are re-evaluated once
			// recovery settled them (see agent/proxy_reconstruction.go).
			scanCtx, scanCancel := context.WithTimeout(ctx, 30*time.Second)
			trigger.AttachProxy(scanCtx, proxyManager)
			scanCancel()

			// Initialize rotation-event notifications (optional; disabled
			// unless explicitly configured). Invalid destination config is
			// fatal at startup -- matching proxy.allowed_host_ports above --
			// rather than silently skipping a destination the operator
			// believes is active.
			var notifyDispatcher *notify.Dispatcher
			if cfg.Notifications.Enabled && len(cfg.Notifications.Webhooks) > 0 {
				var notifiers []*notify.WebhookNotifier
				for _, w := range cfg.Notifications.Webhooks {
					timeout := time.Duration(0)
					if w.Timeout != "" {
						d, perr := time.ParseDuration(w.Timeout)
						if perr != nil {
							return fail("invalid notifications webhook timeout "+w.Timeout, perr)
						}
						timeout = d
					}
					var events []notify.EventType
					for _, e := range w.Events {
						events = append(events, notify.EventType(e))
					}
					n, nerr := notify.NewWebhookNotifier(notify.WebhookOptions{
						URL:               w.URL,
						Timeout:           timeout,
						MaxRetries:        w.MaxRetries,
						Events:            events,
						AllowInsecureHTTP: w.AllowInsecureHTTP,
					}, logger)
					if nerr != nil {
						return fail("invalid notifications webhook configuration", nerr)
					}
					notifiers = append(notifiers, n)
					logger.Info("Notification destination configured", zap.String("destination", n.SafeName()))
				}
				notifyDispatcher = notify.NewDispatcher(notifiers, logger)
				trigger.Dispatcher = notifyDispatcher
				onFail = append(onFail, func() { notifyDispatcher.Stop(10 * time.Second) })
			}

			// 1. Start Unix Socket Server (Internal IPC)
			agentServer, socketShutdown, err := agent.StartSocketServer(ctx, socketPath, cache, storeManager, logger, cfg, auditGate.Mode)
			if err != nil {
				return fail("failed to start agent socket server", err)
			}
			trigger.Server = agentServer
			onFail = append(onFail, socketShutdown)
			agentServer.Trigger = trigger
			agentServer.Docker = dockerCli
			if len(cfg.Central.Instances) > 0 {
				if terr := agent.ConfigTrust(cfgPath); terr != nil {
					agentServer.CentralRefusal = "the configuration file is not trusted"
					logger.Error("Central stores disabled: untrusted configuration file", zap.Error(terr))
				}
			}
			reloader.Server = agentServer

			// 3. Start REST API Server (Health Checks & Monitoring). SEC-C1: this
			// returns an error (and refuses to start) if bound to a non-loopback
			// address without DSO_AUTH_TOKEN.
			// The API is mandatory (WebUI, `docker dso logs --api` and health probes
			// depend on it): a bind failure aborts startup, and a later
			// unexpected termination stops the agent (see restFailed below).
			restShutdown, restFailed, err := server.StartRESTServerSupervised(ctx, apiAddr, cache, trigger, cfg, logger, reloader)
			if err != nil {
				return fail("failed to start REST API server", err)
			}
			onFail = append(onFail, restShutdown)

			// 3b. Start Prometheus metrics server (OPS-H1). Previously registered
			// metrics were never exposed because StartMetricsServer had no caller.
			// It now serves in the background and drains on ctx/SIGTERM.
			metricsShutdown := observability.StartMetricsServer(ctx, metricsAddr, logger)
			onFail = append(onFail, metricsShutdown)

			// 4. Start Docker Event Loop for the Reloader — MUST run before StartAll so
			// that populateInitialTargets completes before any polling goroutine fires
			// its first TriggerReload. StartEventLoop now blocks on initial population.
			reloader.StartEventLoop(ctx)

			// 5. Start Reconciliation Loop (targets are now populated)
			onFail = append(onFail, trigger.Stop)
			if err := trigger.StartAll(); err != nil {
				return fail("failed to start trigger engine", err)
			}

			// PREFLIGHT CHECKS: Verify system is healthy before marking ready (Fix #5)
			if err := performPreflightChecks(ctx, logger, storeManager, cache); err != nil {
				logger.Error("Preflight checks failed, proceeding but system may not be fully operational",
					zap.Error(err))
			}

			logger.Info("DSO Agent is now running",
				zap.String("version", Version),
				zap.String("ipc_socket", socketPath),
				zap.String("api_addr", apiAddr))

			var runErr error
			select {
			case <-ctx.Done():
			case rerr := <-restFailed:
				runErr = fmt.Errorf("REST API server terminated unexpectedly: %w", rerr)
				logger.Error("Stopping agent because the REST API is no longer serving", zap.Error(rerr))
			}
			beginAgentShutdown(stop)
			logger.Info("Shutting down DSO Agent gracefully...")

			// GRACEFUL SHUTDOWN SEQUENCE (Fix #4)
			// Step 1: Stop accepting new work
			logger.Info("Stopping trigger engine...")
			trigger.Stop()

			// Step 1b: Drain pending rotation notifications (bounded).
			// Placed after trigger.Stop so most rotation outcomes have been
			// emitted; a detached rotation goroutine that fires later is
			// still safe (Dispatch never panics -- see notify.Dispatcher)
			// but its event may be abandoned, consistent with the
			// at-least-once delivery contract.
			if notifyDispatcher != nil {
				logger.Info("Draining rotation notifications...")
				notifyDispatcher.Stop(10 * time.Second)
			}

			// Step 2: Drain the network servers. Each shutdown function blocks
			// until its accept loop and in-flight connections have finished (or its
			// internal timeout fires), so no server goroutine survives shutdown
			// (CQ-C2, CQ-C3).
			logger.Info("Draining network servers...")
			restShutdown()
			socketShutdown()
			metricsShutdown()

			// Stop the watcher's package-level background goroutines (CQ-H2).
			watcher.StopEventProcessing()

			// Step 3: Close resources
			logger.Info("Closing resources...")
			cache.Close()
			storeManager.Shutdown()
			if err := proxyManager.Stop(10 * time.Second); err != nil {
				logger.Warn("Proxy drain timeout during shutdown", zap.Error(err))
			}
			if dockerCli != nil {
				_ = dockerCli.Close()
			}

			// Step 4: Cleanup sockets
			logger.Info("Cleaning up sockets...")
			if err := agent.RemoveOwnedSocket(socketPath); err != nil {
				logger.Warn("Failed to remove IPC socket on shutdown",
					zap.String("path", socketPath),
					zap.Error(err))
			}

			// Step 5: release durable audit ownership last, so shutdown events are still recorded.
			closeAudit()

			logger.Info("DSO Agent shutdown completed")
			if runErr != nil {
				return runErr
			}
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "DSO Agent stopped.")
			return nil
		},
	}

	cmd.Flags().StringVar(&socketPath, "socket", "/run/dso/dso.sock", "Path to DSO internal IPC socket")
	cmd.Flags().StringVar(&driverSocket, "driver-socket", "", "Unsupported: the Docker secret driver was removed")
	_ = cmd.Flags().MarkHidden("driver-socket")
	cmd.Flags().StringVar(&apiAddr, "api-addr", "127.0.0.1:8471", "Address to bind the REST API server")
	cmd.Flags().StringVar(&metricsAddr, "metrics-addr", "127.0.0.1:9090", "Address to bind the Prometheus metrics server")

	return cmd
}

// startDurableAudit takes exclusive ownership of the durable audit ledger and installs it as the audit
// sink. Durable audit is an integrity requirement (agent.audit.durable=required, the only supported
// mode): another process owning the ledger (audit.ErrAuditLocked), a ledger that does not verify, or an
// unsafe path is returned as an error and the caller must refuse to start. There is no silent fallback to
// non-durable auditing. On success it returns the teardown that detaches and closes the sink.
func startDurableAudit(logger *zap.Logger, path string) (func(), error) {
	_, teardown, err := startAuditFoundation(logger, auditgate.Config{LedgerPath: path})
	return teardown, err
}

// startAgentAudit is the agent's one entry into durable audit. From here on this process admits no Critical
// operation without an eligible writer, whether or not establishing one succeeds. The returned controller is
// nil only alongside a non-nil error; the caller wires its live Mode into the IPC server (H2-D.5 restricted
// mode) once that server exists.
func startAgentAudit(logger *zap.Logger, path string) (*auditgate.Controller, func(), error) {
	audit.RequireDurable()
	return startAuditFoundation(logger, auditgate.Config{LedgerPath: path})
}

// beginAgentShutdown first stops admission and authorization, then cancels the agent context, so that every
// producer bound to it winds down, also when shutdown has another cause.
func beginAgentShutdown(stop func()) {
	audit.SealAdmission()
	stop()
}

// startAuditFoundation is the one construction path of the agent's audit stack: configuration, ownership, state
// verification, durable active lifecycle, workers, exactly one ready recorder, operational mode. It runs before
// any interface is registered. cfg carries the dependency-injection seams used by tests.
func startAuditFoundation(logger *zap.Logger, cfg auditgate.Config) (*auditgate.Controller, func(), error) {
	gate, teardown, err := openAuditFoundation(logger, cfg)
	if err != nil {
		return nil, nil, err
	}
	// The one place the agent and every offline protected command get their writer. An activated ledger is
	// restricted from the moment it is opened; only this lifts it, after checking the external evidence.
	return gate, attachIntegrity(logger, gate.Sink(), cfg.LedgerPath, teardown), nil
}

// integrityRetryMin is the first delay before a failed attach is tried again.
var integrityRetryMin = time.Second

// attachIntegrity starts the integrity runtime for an activated ledger and returns a teardown that stops it
// before the writer closes. A failure leaves the writer restricted while it is retried in the background;
// there is no fallback.
func attachIntegrity(logger *zap.Logger, sink *audit.DurableSink, path string, teardown func()) func() {
	if sink == nil || !sink.IntegrityActivated() {
		return teardown
	}
	var last integrity.Status
	report := func(status integrity.Status, serr error) {
		if status == last {
			return
		}
		last = status
		if status == integrity.Healthy {
			logger.Info("Audit integrity: external evidence is current")
			return
		}
		logger.Warn("Audit integrity is not healthy", zap.String("status", string(status)), zap.Error(serr))
	}
	ctx, cancel := context.WithCancel(context.Background())
	rt, err := integrity.Attach(ctx, sink, path, report)
	done := make(chan struct{})
	if err != nil {
		logger.Error("Audit integrity enforcement is activated but could not be established; protected operations are refused until a retry succeeds", zap.Error(err))
		go func() {
			defer close(done)
			for delay := integrityRetryMin; ; delay = min(2*delay, 30*time.Second) {
				select {
				case <-ctx.Done():
					return
				case <-time.After(delay):
				}
				if rt, err = integrity.Attach(ctx, sink, path, report); err == nil {
					logger.Info("Audit integrity enforcement established after retry")
					return
				}
				logger.Debug("Audit integrity is still not established", zap.Error(err))
			}
		}()
	} else {
		close(done)
	}
	return func() {
		cancel()
		<-done // rt is written by the retry goroutine
		if rt != nil {
			closeCtx, closeCancel := context.WithTimeout(context.Background(), auditShutdownTimeout)
			defer closeCancel()
			rt.Close(closeCtx)
		}
		teardown()
	}
}

// openAuditFoundation is startAuditFoundation without the integrity runtime. Only the integrity
// administration commands use it directly, so that two publishers never run on one ledger.
func openAuditFoundation(logger *zap.Logger, cfg auditgate.Config) (*auditgate.Controller, func(), error) {
	path := cfg.LedgerPath
	gate, err := auditgate.New(cfg)
	if err != nil {
		return nil, nil, err
	}
	if err := gate.Start(); err != nil {
		return nil, nil, err
	}
	mode := gate.Mode()
	reason := gate.Status().Reason
	// H2-D.5: ModeRestricted now starts too, but only for the two reasons where the ledger itself was safely
	// opened and owned (ReasonRecorderFailed: sink opened, recorder construction failed; ReasonWriterNotEligible:
	// sink and recorder both started, the writer just isn't Critical-eligible yet). Every other ModeRestricted
	// reason (ReasonOwnershipConflict, ReasonNotInitialized, ReasonLedgerInvalid/Missing/Replaced/Truncated,
	// ReasonUnsafePath, ReasonMarkerInvalid, ReasonUnrecoverable, ReasonOpenFailed) means Open() itself never
	// produced a sink -- there is nothing safe to report status from, and in particular ReasonOwnershipConflict
	// means a different process already owns this ledger, which must always refuse, restricted mode included.
	//
	// It registers the SAME IPC socket and peer-credential trust boundary as ModeReadyFoundation (no new,
	// unauthenticated surface) -- the caller wires AgentServer.ModeFunc to gate.Mode so agentConn.authorize
	// denies every capability auditgate.Permits(ModeRestricted, _) refuses (GetSecret, TriggerReconciliation),
	// leaving only status and recovery inspection reachable.
	restrictedIsSafeToServe := mode == auditgate.ModeRestricted && (reason == auditgate.ReasonRecorderFailed || reason == auditgate.ReasonWriterNotEligible)
	if mode != auditgate.ModeReadyFoundation && mode != auditgate.ModeRecoveryRequired && !restrictedIsSafeToServe {
		if err = gate.StartError(); err == nil {
			err = fmt.Errorf("audit foundation unavailable: %s", reason)
		}
		logger.Error("Durable audit foundation not established", zap.String("mode", mode.String()), zap.String("reason", string(reason)))
		ctx, cancel := context.WithTimeout(context.Background(), auditShutdownTimeout)
		defer cancel()
		if cerr := gate.Close(ctx); cerr != nil {
			logger.Error("Audit shutdown after the refused start is incomplete", zap.Error(cerr))
		}
	}
	if err != nil {
		if errors.Is(err, audit.ErrAuditLocked) {
			logger.Error("Another process owns the durable audit ledger; refusing to start", zap.String("path", path), zap.Error(err))
		} else {
			logger.Error("Durable audit ledger unavailable; refusing to start", zap.String("path", path), zap.Error(err))
		}
		return nil, nil, err
	}
	if mode == auditgate.ModeRecoveryRequired || mode == auditgate.ModeRestricted {
		logger.Warn("Durable audit is not fully healthy: the agent starts in a restricted capacity (status and recovery inspection only) until this resolves",
			zap.Stringer("mode", mode), zap.String("reason", string(gate.Status().Reason)))
	}
	audit.SetDurable(gate.Sink())
	return gate, func() {
		ctx, cancel := context.WithTimeout(context.Background(), auditShutdownTimeout)
		defer cancel()
		// The sink stays installed: a late report is refused, counted and logged instead of silently vanishing.
		if err := gate.Close(ctx); err != nil {
			logger.Error("Audit shutdown is incomplete; the next start will require recovery", zap.Error(err))
		}
	}, nil
}

// auditShutdownTimeout bounds how long agent shutdown waits for audit producers and persistence.
var auditShutdownTimeout = 15 * time.Second

// legacyDriverSocket is the path that service units generated by earlier releases pass to the agent.
const legacyDriverSocket = "/run/docker/plugins/dso.sock"

// checkRemovedDriverFlag answers a configuration that still names the removed Docker secret driver. The
// value written by generated service units is accepted with a warning, so that an upgrade does not stop the
// agent; any other value was chosen by an operator who expects a driver, and is refused. No socket is ever
// created.
func checkRemovedDriverFlag(set bool, value string, warn io.Writer) error {
	switch {
	case !set:
		return nil
	case value == legacyDriverSocket:
		_, _ = fmt.Fprintf(warn, "WARNING: --driver-socket is no longer supported and has no effect: the Docker secret driver was removed. Delete the flag from the service configuration (see docs/driver-removal.md).\n")
		return nil
	default:
		return fmt.Errorf("--driver-socket is unsupported: the Docker secret driver was removed and no socket will be served; use file injection or Compose references instead (docs/driver-removal.md)")
	}
}
