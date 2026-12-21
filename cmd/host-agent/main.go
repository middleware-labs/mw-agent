package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/middleware-labs/mw-agent/pkg/agent"
	"github.com/middleware-labs/mw-injector/pkg/otelinject"
	"github.com/middleware-labs/synthetics-agent/pkg/worker"
	profilingreceiver "go.opentelemetry.io/ebpf-profiler/collector"
	obireceiver "go.opentelemetry.io/obi/collector"
	"gopkg.in/natefinch/lumberjack.v2"

	"github.com/kardianos/service"
	cli "github.com/urfave/cli/v2"
	"github.com/urfave/cli/v2/altsrc"

	"go.uber.org/zap"
	"go.uber.org/zap/exp/zapslog"
	"go.uber.org/zap/zapcore"
)

// The obi (eBPF) receiver is added here, not in pkg/agent, so agents that don't use it
// (opsai, synthetics) don't import OBI and don't need its generated eBPF files. It is in
// main.go because the builds compile only this file (go build cmd/<agent>/main.go).
// Only the Linux factories add agent.ExtraReceivers; on other platforms OBI is a stub.
// The receiver runs only when the backend config includes it
// (agent-features.cloud-network-monitoring, agent-features.ebpf-apm).
// The profiling (eBPF profiler) receiver follows the same rule
// (agent-features.continuous-profiling); off Linux amd64/arm64 it fails at start.
func init() {
	agent.ExtraReceivers = append(agent.ExtraReceivers, obireceiver.NewFactory(), profilingreceiver.NewFactory())
}

// zapToSlog bridges a zap logger to an slog.Logger so packages that accept
// *slog.Logger (like pkg/discovery in mw-injector) can share mw-agent's
// logging configuration. Passing nil returns nil, which downstream code
// treats as "no logging."
func zapToSlog(z *zap.Logger) *slog.Logger {
	if z == nil {
		return nil
	}
	return slog.New(zapslog.NewHandler(z.Core()))
}

var agentVersion = "0.0.1"

type program struct {
	logger    *zap.Logger
	hostAgent *agent.HostAgent
	programWG *sync.WaitGroup
	// stop the telemetry collection if errCh receives an error
	// resume when errCh receives nil
	errCh  chan error
	stopCh chan struct{}
	args   []string
	// senders tracks the goroutines that send on errCh, so Stop closes errCh
	// only after they have returned.
	senders sync.WaitGroup
}

// Service interface for kardianos/service package to run
// on Linux, Windows, MacOS & BSD
func (p *program) Start(s service.Service) error {
	// Start should not block. Do the actual work async.

	p.logger.Info("starting service", zap.Stringer("name", s))

	p.programWG.Add(1)
	go p.run()
	p.programWG.Add(1)
	p.senders.Add(1)
	go func() {
		p.hostAgent.ReportServices(p.errCh, p.stopCh)
		p.senders.Done()
		p.programWG.Done()
	}()

	// Start any goroutines that can control collection
	if p.hostAgent.FetchAccountOtelConfig {
		// Listen to the config changes provided by Middleware API
		p.programWG.Add(1)
		p.senders.Add(1)
		go func() {
			p.hostAgent.ListenForConfigChanges(p.errCh, p.stopCh)
			p.senders.Done()
			p.programWG.Done()
		}()
	} else {
		p.errCh <- nil
	}

	return nil
}

// collectorStopTimeout bounds how long Stop waits for the collector to shut
// down, below the TimeoutStopSec=10 of mw-agent.service, after which systemd
// kills the agent.
var collectorStopTimeout = 8 * time.Second

func (p *program) Stop(s service.Service) error {
	// Stop should not block. Return with a few seconds.
	p.logger.Info("stopping service", zap.Stringer("name", s))

	// stop collection: the senders return once stopCh is closed (an in-flight
	// config check or push is canceled), and only then is errCh closed, which
	// ends run. Closing errCh first would panic a sender still reporting.
	close(p.stopCh)
	p.senders.Wait()
	close(p.errCh)

	// run shuts the collector down, so that the receivers remove their
	// probes and the exporters send the queued telemetry
	stopped := make(chan struct{})
	go func() {
		p.programWG.Wait()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(collectorStopTimeout):
		p.logger.Warn("telemetry collection did not stop in time", zap.Duration("timeout", collectorStopTimeout))
	}
	return nil
}

// collectorController is the part of agent.HostAgent that controlCollector
// drives. It is an interface only so tests can pass a fake.
type collectorController interface {
	StartCollector() error
	StopCollector(err error)
}

func (p *program) run() {
	defer p.programWG.Done()
	p.controlCollector(p.hostAgent)
}

// controlCollector starts and stops collection based on what arrives on errCh,
// until errCh is closed, and then stops collection.
func (p *program) controlCollector(collector collectorController) {
	defer collector.StopCollector(agent.ErrServiceStopped)

	for err := range p.errCh {
		// if invalid config is received from the backend, then keep collector
		// in its current state. If it is stopped, keep it stopped until we receive
		// a valid config. If it is already running, don't restart it.
		if errors.Is(err, agent.ErrInvalidConfig) {
			p.logger.Error("invalid config. keeping collector in its current state",
				zap.Error(err))
			continue
		}

		if errors.Is(err, agent.ErrReportApiFailure) {
			p.logger.Error("discovery reporting failed; telemetry collection continuing", zap.Error(err))
			continue
		}

		if errors.Is(err, agent.ErrConfigFetchFailure) {
			p.logger.Error("failed to fetch or build otel config; keeping collector in its current state",
				zap.Error(err))
			continue
		}

		// The backend answers restart-status with 200 even for a bad token, so
		// a failed check is transient: keep collecting and retry on the next tick.
		if errors.Is(err, agent.ErrRestartStatusCheckFailure) {
			p.logger.Warn("restart status check failed; keeping collector in its current state",
				zap.Error(err))
			continue
		}

		if err != nil {
			// stop collection only if it's running
			collector.StopCollector(err)

			// if err is not agent.ErrRestartAgent, then keep collector stopped.
			// if err is agent.ErrRestartAgent, then resume collection.
			if !errors.Is(err, agent.ErrRestartAgent) {
				continue
			}
			p.logger.Info("restarting collector", zap.Error(err))
		}
		// start collection only if it's not running
		if err := collector.StartCollector(); err != nil {
			p.logger.Error("failed to start collector",
				zap.Error(err))
		}
	}
}

func getFlags(execPath string, cfg *agent.HostConfig) []cli.Flag {
	return []cli.Flag{
		altsrc.NewStringFlag(&cli.StringFlag{
			Name:        "api-key",
			EnvVars:     []string{"MW_API_KEY"},
			Usage:       "Middleware API key for your account.",
			Destination: &cfg.APIKey,
		}),
		altsrc.NewStringFlag(&cli.StringFlag{
			Name:        "target",
			EnvVars:     []string{"MW_TARGET"},
			Usage:       "Middleware target for your account.",
			Destination: &cfg.Target,
		}),
		altsrc.NewStringFlag(&cli.StringFlag{
			Name:    "config-check-interval",
			EnvVars: []string{"MW_CONFIG_CHECK_INTERVAL"},
			Usage: "Duration string to periodically check for configuration updates. " +
				"Setting the value to 0 disables this feature.",
			Destination: &cfg.ConfigCheckInterval,
			DefaultText: "60s",
			Value:       "60s",
		}),
		altsrc.NewBoolFlag(&cli.BoolFlag{
			Name:        "fetch-account-otel-config",
			EnvVars:     []string{"MW_FETCH_ACCOUNT_OTEL_CONFIG"},
			Usage:       "Get the otel-config from Middleware backend.",
			Destination: &cfg.FetchAccountOtelConfig,
			DefaultText: "true",
			Value:       true,
		}),
		altsrc.NewStringFlag(&cli.StringFlag{
			Name:        "docker-endpoint",
			EnvVars:     []string{"MW_DOCKER_ENDPOINT"},
			Usage:       "Set the endpoint for Docker socket if different from default.",
			Destination: &cfg.DockerEndpoint,
			DefaultText: "unix:///var/run/docker.sock",
			Value:       "unix:///var/run/docker.sock",
		}),
		altsrc.NewStringFlag(&cli.StringFlag{
			Name:        "api-url-for-config-check",
			EnvVars:     []string{"MW_API_URL_FOR_CONFIG_CHECK"},
			Destination: &cfg.APIURLForConfigCheck,
			DefaultText: "",
			Value:       "",
			Hidden:      true,
		}),
		altsrc.NewStringFlag(&cli.StringFlag{
			Name:        "synthetic-monitoring.api-url",
			EnvVars:     []string{"MW_SYNTHETIC_MONITORING_API_URL", "MW_API_URL_FOR_SYNTHETIC_MONITORING"},
			Destination: &cfg.SyntheticMonitoring.ApiURL,
			DefaultText: "wss://app.middleware.io/plsrws/v2",
			Value:       "wss://app.middleware.io/plsrws/v2",
			Hidden:      true,
		}),
		altsrc.NewStringFlag(&cli.StringFlag{
			Name:        "host-tags",
			Usage:       "Tags for this host.",
			EnvVars:     []string{"MW_HOST_TAGS"},
			Destination: &cfg.HostTags,
		}),
		altsrc.NewStringFlag(&cli.StringFlag{
			Name:        "logfile",
			Usage:       "Log file to store Middleware agent logs.",
			EnvVars:     []string{"MW_LOGFILE"},
			Destination: &cfg.Logfile,
			DefaultText: "",
			Value:       "",
		}),
		altsrc.NewIntFlag(&cli.IntFlag{
			Name:        "logfile-size",
			Usage:       "Log file size to store Middleware agent logs. This flag only applifes if logfile flag is specified.",
			EnvVars:     []string{"MW_LOGFILE_SIZE"},
			Destination: &cfg.LogfileSize,
			DefaultText: "1",
			Value:       1, // default value is 1MB
		}),
		altsrc.NewStringFlag(&cli.StringFlag{
			Name:        "logging-level",
			Usage:       "Logging level for Middleware agent logs. Valid values: debug, info, warn, error, fatal, panic. Default: info.",
			EnvVars:     []string{"MW_LOGGING_LEVEL"},
			Destination: &cfg.LoggingLevel,
			DefaultText: "info",
			Value:       "info",
		}),
		/* infra monitoring flag is deprecated. See log-collection flag */
		altsrc.NewBoolFlag(&cli.BoolFlag{
			Name:        "agent-features.infra-monitoring",
			Usage:       "Flag to enable or disable metric collection",
			EnvVars:     []string{"MW_AGENT_FEATURES_INFRA_MONITORING"},
			Destination: &cfg.AgentFeatures.MetricCollection,
			DefaultText: "true",
			Value:       true, // infra monitoring is enabled by default
		}),
		altsrc.NewBoolFlag(&cli.BoolFlag{
			Name:        "agent-features.metric-collection",
			Usage:       "Flag to enable or disable infrastructure monitoring.",
			EnvVars:     []string{"MW_AGENT_FEATURES_METRIC_COLLECTION"},
			Destination: &cfg.AgentFeatures.MetricCollection,
			Aliases:     []string{"infra-monitoring"},
			DefaultText: "true",
			Value:       true, // infra monitoring is enabled by default
		}),
		altsrc.NewBoolFlag(&cli.BoolFlag{
			Name:        "agent-features.log-collection",
			Usage:       "Flag to enable or disable log collection.",
			EnvVars:     []string{"MW_AGENT_FEATURES_LOG_COLLECTION"},
			Destination: &cfg.AgentFeatures.LogCollection,
			DefaultText: "true",
			Value:       true, // log collection is enabled by default
		}),
		altsrc.NewBoolFlag(&cli.BoolFlag{
			Name:        "agent-features.synthetic-monitoring",
			Usage:       "Flag to enable or disable synthetic monitoring.",
			EnvVars:     []string{"MW_AGENT_FEATURES_SYNTHETIC_MONITORING"},
			Destination: &cfg.AgentFeatures.SyntheticMonitoring,
			DefaultText: "false",
			Value:       false, // synthetic monitoring is disabled by default
		}),
		altsrc.NewBoolFlag(&cli.BoolFlag{
			Name:        "agent-self-profiling",
			Usage:       "For Profiling MW Agent itself.",
			EnvVars:     []string{"MW_AGENT_SELF_PROFILING"},
			Destination: &cfg.SelfProfiling,
			DefaultText: "false",
			Value:       false,
		}),
		altsrc.NewStringFlag(&cli.StringFlag{
			Name:        "profiling-server-url",
			Usage:       "Server Address for redirecting profiling data.",
			EnvVars:     []string{"MW_PROFILING_SERVER_URL"},
			Destination: &cfg.ProfilngServerURL,
			Value:       "https://profiling.middleware.io",
			DefaultText: "https://profiling.middleware.io",
		}),

		altsrc.NewStringFlag(&cli.StringFlag{
			Name:        "grpc-port",
			Usage:       "gRPC receiver will listen to this port.",
			EnvVars:     []string{"MW_AGENT_GRPC_PORT"},
			Destination: &cfg.GRPCPort,
			DefaultText: "9319",
			Value:       "9319",
		}),

		altsrc.NewStringFlag(&cli.StringFlag{
			Name:        "http-port",
			Usage:       "HTPT receiver will listen to this port.",
			EnvVars:     []string{"MW_AGENT_HTTP_PORT"},
			Destination: &cfg.HTTPPort,
			DefaultText: "9320",
			Value:       "9320",
		}),

		altsrc.NewStringFlag(&cli.StringFlag{
			Name:        "fluent-port",
			Usage:       "Fluent receiver will listen to this port.",
			EnvVars:     []string{"MW_AGENT_FLUENT_PORT"},
			Destination: &cfg.FluentPort,
			DefaultText: "8006",
			Value:       "8006",
		}),

		altsrc.NewUintFlag(&cli.UintFlag{
			Name:        "agent-internal-metrics-port",
			Usage:       "Port where mw-agent will expose its Prometheus metrics.",
			EnvVars:     []string{"MW_AGENT_INTERNAL_METRICS_PORT"},
			Destination: &cfg.InternalMetricsPort,
			DefaultText: "8888",
			Value:       8888,
		}),

		altsrc.NewBoolFlag(&cli.BoolFlag{
			Name:        "enable-datadog-receiver",
			Usage:       "Enable datadog receiver in agent",
			EnvVars:     []string{"MW_ENABLE_DATADOG_RECEIVER"},
			Destination: &cfg.EnableDataDogReceiver,
			DefaultText: "false",
			Value:       false,
		}),
		altsrc.NewBoolFlag(&cli.BoolFlag{
			Name:        "agent-features.cloud-network-monitoring",
			Usage:       "Enable cloud network monitoring (CNM) with the eBPF obi receiver. Linux only.",
			EnvVars:     []string{"MW_AGENT_FEATURES_CLOUD_NETWORK_MONITORING"},
			Destination: &cfg.EnableCloudNetworkMonitoring,
			DefaultText: "false",
			Value:       false,
		}),
		altsrc.NewBoolFlag(&cli.BoolFlag{
			Name:        "agent-features.ebpf-apm",
			Usage:       "Enable eBPF APM (traces) with the obi receiver. Linux only.",
			EnvVars:     []string{"MW_AGENT_FEATURES_EBPF_APM"},
			Destination: &cfg.EnableEbpfApm,
			DefaultText: "false",
			Value:       false,
		}),
		altsrc.NewBoolFlag(&cli.BoolFlag{
			Name:        "agent-features.continuous-profiling",
			Usage:       "Enable continuous profiling with the eBPF profiler receiver (OTLP profiles). Linux only; needs root.",
			EnvVars:     []string{"MW_AGENT_FEATURES_CONTINUOUS_PROFILING"},
			Destination: &cfg.EnableContinuousProfiling,
			DefaultText: "false",
			Value:       false,
		}),

		altsrc.NewStringFlag(&cli.StringFlag{
			Name:        "service-report-interval",
			EnvVars:     []string{"MW_SERVICE_REPORT_INTERVAL"},
			Usage:       "Interval to report service discovery status.",
			Destination: &cfg.ServiceReportInterval,
			DefaultText: "5m",
			Value:       "5m",
		}),

		altsrc.NewBoolFlag(&cli.BoolFlag{
			Name:        "agent-features.service-reporting",
			Usage:       "Enable or disable service discovery reporting.",
			EnvVars:     []string{"MW_AGENT_FEATURES_REPORT_SERVICES"},
			Destination: &cfg.AgentFeatures.ServiceReporting,
			DefaultText: "true",
			Value:       true,
		}),

		altsrc.NewBoolFlag(&cli.BoolFlag{
			Name:        "remote-agent-enabled",
			Usage:       "Run in OpAMP supervised mode: the OpAMP supervisor owns the OTel config and restarts; on a backend config change the agent hands the ingestion rules to the OpAMP server instead of writing otel-config itself.",
			EnvVars:     []string{"MW_REMOTE_AGENT_ENABLED"},
			Destination: &cfg.RemoteAgentEnabled,
			DefaultText: "false",
			Value:       false,
		}),

		altsrc.NewStringFlag(&cli.StringFlag{
			Name:        "agent-id",
			EnvVars:     []string{"MW_AGENT_ID"},
			Usage:       "OpAMP instance id of this agent (set by the supervisor).",
			Destination: &cfg.AgentID,
		}),

		altsrc.NewStringFlag(&cli.StringFlag{
			Name:        "opamp-server-url",
			EnvVars:     []string{"MW_OPAMP_SERVER_URL"},
			Usage:       "OpAMP server websocket URL (supervised mode). Used to derive the REST endpoint for config pushes.",
			Destination: &cfg.OpAMPServerURL,
		}),

		altsrc.NewStringFlag(&cli.StringFlag{
			Name:        "opamp-api-url",
			EnvVars:     []string{"MW_OPAMP_API_URL"},
			Usage:       "OpAMP server REST base URL (supervised mode). Defaults to the host of --opamp-server-url.",
			Destination: &cfg.OpAMPAPIURL,
		}),

		&cli.StringFlag{
			Name:    "config-file",
			EnvVars: []string{"MW_CONFIG_FILE"},
			Usage:   "Location of the configuration file for this agent.",
			DefaultText: func() string {
				switch runtime.GOOS {
				case "linux":
					return filepath.Join("/etc", "mw-agent", "agent-config.yaml")
				case "darwin":
					return filepath.Join("/etc", "mw-agent", "agent-config.yaml")
				case "windows":
					return filepath.Join(filepath.Dir(execPath), "agent-config.yaml")
				}

				return ""
			}(),
		},
		&cli.StringFlag{
			Name:        "otel-config-file",
			EnvVars:     []string{"MW_OTEL_CONFIG_FILE"},
			Destination: &cfg.OtelConfigFile,
			Usage:       "Location of the OTEL pipelines configuration file for this agent.",
			Value: func() string {
				switch runtime.GOOS {
				case "linux":
					return filepath.Join("/etc", "mw-agent", "otel-config.yaml")
				case "darwin":
					return filepath.Join("/etc", "mw-agent", "otel-config.yaml")
				case "windows":
					return filepath.Join(filepath.Dir(execPath), "otel-config.yaml")
				}

				return ""
			}(),
			DefaultText: func() string {
				switch runtime.GOOS {
				case "linux":
					return filepath.Join("/etc", "mw-agent", "otel-config.yaml")
				case "darwin":
					return filepath.Join("/etc", "mw-agent", "otel-config.yaml")
				case "windows":
					return filepath.Join(filepath.Dir(execPath), "otel-config.yaml")
				}

				return ""
			}(),
		},
	}
}

func detectInfraPlatform(logger *zap.Logger) agent.InfraPlatform {
	if platformOverride := os.Getenv(agent.InfraPlatformEnvVar); strings.TrimSpace(platformOverride) != "" {
		if infraPlatform, ok := agent.ParseInfraPlatform(platformOverride); ok {
			return infraPlatform
		}
		logger.Warn("ignoring unknown infra platform, detecting it instead",
			zap.String("env", agent.InfraPlatformEnvVar),
			zap.String("value", platformOverride))
	}

	awsEnv := os.Getenv("AWS_EXECUTION_ENV")
	if awsEnv == "AWS_ECS_EC2" {
		return agent.InfraPlatformECSEC2
	} else if awsEnv == "AWS_ECS_FARGATE" {
		return agent.InfraPlatformECSFargate
	}

	cycleIOEnv := os.Getenv("CYCLE_INSTANCE_ID")
	if cycleIOEnv != "" {
		return agent.InfraPlatformCycleIO
	}

	// Check if running on EC2 (but not ECS)
	if agent.IsEC2Instance() {
		return agent.InfraPlatformEC2
	}

	return agent.InfraPlatformInstance
}

// resolveLanguage maps a language string to its typed otelinject.Language constant,
// returning an error for unsupported values. Single source of truth for language validation.
func resolveLanguage(lang string) (otelinject.Language, error) {
	languages := map[string]otelinject.Language{
		"java":   otelinject.LanguageJava,
		"python": otelinject.LanguagePython,
		"node":   otelinject.LanguageNode,
		"nodejs": otelinject.LanguageNode,
		"go":     otelinject.LanguageGo,
		"golang": otelinject.LanguageGo,
		"rust":   otelinject.LanguageRust,
		"php":    otelinject.LanguagePHP,
		"ruby":   otelinject.LanguageRuby,
	}
	l, ok := languages[lang]
	if !ok {
		return "", fmt.Errorf("unsupported language %q: must be one of java, python, node/nodejs, go/golang, rust, php, ruby", lang)
	}
	return l, nil
}

// newSystemdInjector returns the OtelInjector for the given language string.
// Delegates language validation to resolveLanguage — adding a new language
// requires updating resolveLanguage and this constructor map. The optional
// slog logger is passed to the discovery pipeline for structured timing
// logs; pass nil for the silent path.
func newSystemdInjector(lang string, logger *slog.Logger) (otelinject.OtelInjector, error) {
	canonical, err := resolveLanguage(lang)
	if err != nil {
		return nil, err
	}
	constructors := map[otelinject.Language]func() (otelinject.OtelInjector, error){
		otelinject.LanguageJava: func() (otelinject.OtelInjector, error) {
			return otelinject.NewJavaSystemdInjectorWithLogger(logger)
		},
		otelinject.LanguagePython: func() (otelinject.OtelInjector, error) {
			return otelinject.NewPythonSystemdInjectorWithLogger(logger)
		},
		otelinject.LanguageNode: func() (otelinject.OtelInjector, error) {
			return otelinject.NewNodeSystemdInjectorWithLogger(logger)
		},
	}
	ctor, ok := constructors[canonical]
	if !ok {
		return nil, fmt.Errorf("language %q does not support systemd instrumentation; use --type obi instead (only java, python, node support systemd)", lang)
	}
	return ctor()
}

// instrumentSystemd handles --type systemd instrumentation.
// systemdLanguages is the set of languages that support systemd drop-in instrumentation.
var systemdLanguages = map[otelinject.Language]bool{
	otelinject.LanguageJava:   true,
	otelinject.LanguagePython: true,
	otelinject.LanguageNode:   true,
}

func instrumentSystemd(lang, unitName string, logger *zap.Logger) error {
	language, err := resolveLanguage(lang)
	if err != nil {
		return err
	}
	if !systemdLanguages[language] {
		return fmt.Errorf("language %q does not support systemd instrumentation; use --type obi instead (only java, python, node support systemd)", lang)
	}

	if unitName != "" {
		fmt.Printf("Instrumenting systemd unit %s (language: %s)\n", unitName, lang)
		if err := otelinject.InstrumentUnit(unitName, language); err != nil {
			return fmt.Errorf("failed to instrument %s: %w", unitName, err)
		}
		fmt.Printf("Successfully instrumented %s\n", unitName)
		return nil
	}

	inj, err := newSystemdInjector(lang, zapToSlog(logger))
	if err != nil {
		return err
	}
	if err := inj.Instrument(); err != nil {
		return fmt.Errorf("failed to instrument %s services: %w", lang, err)
	}
	fmt.Printf("Successfully instrumented all %s services\n", lang)
	return nil
}

// instrumentOBI handles --type obi instrumentation.
func instrumentOBI(lang, serviceName string, logger *zap.Logger) error {
	language, err := resolveLanguage(lang)
	if err != nil {
		return err
	}

	if serviceName != "" {
		fmt.Printf("Instrumenting %s via OBI (language: %s)\n", serviceName, lang)
		if err := otelinject.InstrumentOBI(serviceName, language, zapToSlog(logger)); err != nil {
			return fmt.Errorf("failed to instrument %s via OBI: %w", serviceName, err)
		}
		fmt.Printf("Successfully instrumented %s via OBI\n", serviceName)
		return nil
	}

	fmt.Printf("Instrumenting all %s services via OBI\n", lang)
	if err := otelinject.InstrumentOBIBulk(language, zapToSlog(logger)); err != nil {
		return fmt.Errorf("failed to instrument %s services via OBI: %w", lang, err)
	}
	fmt.Printf("Successfully instrumented all %s services via OBI\n", lang)
	return nil
}

// uninstrumentSystemd handles --type systemd uninstrumentation.
func uninstrumentSystemd(lang, unitName string, logger *zap.Logger) error {
	if unitName != "" && lang != "" {
		return fmt.Errorf("provide either a unit name or --language, not both")
	}

	if unitName != "" {
		if err := otelinject.UninstrumentUnit(unitName); err != nil {
			return fmt.Errorf("failed to uninstrument %s: %w", unitName, err)
		}
		fmt.Printf("Successfully uninstrumented %s\n", unitName)
		return nil
	}

	if lang == "" {
		return fmt.Errorf("provide a unit name or --language")
	}

	language, err := resolveLanguage(lang)
	if err != nil {
		return err
	}
	if !systemdLanguages[language] {
		return fmt.Errorf("language %q does not support systemd instrumentation; use --type obi instead (only java, python, node support systemd)", lang)
	}

	inj, err := newSystemdInjector(lang, zapToSlog(logger))
	if err != nil {
		return err
	}
	if err := inj.Uninstrument(); err != nil {
		return fmt.Errorf("failed to uninstrument %s services: %w", lang, err)
	}
	fmt.Printf("Successfully uninstrumented all %s services\n", lang)
	return nil
}

// uninstrumentOBI handles --type obi uninstrumentation.
// identifier can be a service name or fingerprint.
func uninstrumentOBI(identifier string, logger *zap.Logger) error {
	if identifier == "" {
		return fmt.Errorf("service name or fingerprint is required for OBI uninstrumentation")
	}

	fmt.Printf("Uninstrumenting %s from OBI\n", identifier)
	if err := otelinject.UninstrumentOBI(identifier, zapToSlog(logger)); err != nil {
		return fmt.Errorf("failed to uninstrument %s from OBI: %w", identifier, err)
	}
	fmt.Printf("Successfully uninstrumented %s from OBI\n", identifier)
	return nil
}

func listServices(language string, showAll, quiet bool, logger *zap.Logger) error {
	if language != "" {
		canonical, err := resolveLanguage(language)
		if err != nil {
			return err
		}
		language = string(canonical)
	}
	entries, err := otelinject.DiscoverServices(otelinject.DiscoverServicesOpts{
		Language: language,
		Logger:   zapToSlog(logger),
	})
	if err != nil {
		return fmt.Errorf("failed to discover services: %w", err)
	}

	if quiet {
		for _, e := range entries {
			fmt.Println(e.Fingerprint)
		}
		return nil
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)

	if showAll {
		fmt.Fprintln(w, "SERVICE ID\tSERVICE NAME\tLANGUAGE\tTYPE\tPORTS\tPID\tOWNER\tSTATUS\tINSTRUMENTED")
		for _, e := range entries {
			via := formatInstrumented(e)
			for _, inst := range e.Instances {
				ports := formatPorts(inst.Ports)
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\n",
					e.Fingerprint, e.ServiceName, e.Language, e.ServiceType,
					ports, inst.PID, inst.Owner, inst.Status, via,
				)
			}
		}
	} else {
		fmt.Fprintln(w, "SERVICE ID\tSERVICE NAME\tLANGUAGE\tTYPE\tPORTS\tINSTANCES\tINSTRUMENTED")
		for _, e := range entries {
			ports := formatPorts(e.Ports)
			via := formatInstrumented(e)
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%d\t%s\n",
				e.Fingerprint, e.ServiceName, e.Language, e.ServiceType,
				ports, len(e.Instances), via,
			)
		}
	}
	return w.Flush()
}

func formatPorts(ports []int) string {
	if len(ports) == 0 {
		return "-"
	}
	s := make([]string, len(ports))
	for i, p := range ports {
		s[i] = strconv.Itoa(p)
	}
	return strings.Join(s, ",")
}

func formatInstrumented(e otelinject.ServiceEntry) string {
	if !e.Instrumented {
		return "-"
	}
	if e.InstrumentedVia != "" {
		return e.InstrumentedVia
	}
	return "yes"
}

func listIntegrations(showAll, quiet bool, logger *zap.Logger) error {
	entries, err := otelinject.DiscoverIntegrations(otelinject.DiscoverIntegrationsOpts{
		Logger: zapToSlog(logger),
	})
	if err != nil {
		return fmt.Errorf("failed to discover integrations: %w", err)
	}

	if len(entries) == 0 {
		fmt.Println("No integrations detected.")
		return nil
	}

	if quiet {
		for _, e := range entries {
			fmt.Println(e.IntegrationType)
		}
		return nil
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)

	if showAll {
		fmt.Fprintln(w, "INTEGRATION\tSERVICE NAME\tTYPE\tPORTS\tPID\tOWNER\tSTATUS")
		for _, e := range entries {
			for _, inst := range e.Instances {
				ports := formatPorts(inst.Ports)
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\t%s\t%s\n",
					e.IntegrationType, e.ServiceName, e.ServiceType,
					ports, inst.PID, inst.Owner, inst.Status,
				)
			}
		}
	} else {
		fmt.Fprintln(w, "INTEGRATION\tSERVICE NAME\tTYPE\tPORTS\tINSTANCES")
		for _, e := range entries {
			ports := formatPorts(e.Ports)
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\n",
				e.IntegrationType, e.ServiceName, e.ServiceType,
				ports, len(e.Instances),
			)
		}
	}
	return w.Flush()
}

func main() {
	zapEncoderCfg := zapcore.EncoderConfig{
		MessageKey: "message",

		LevelKey:    "level",
		EncodeLevel: zapcore.CapitalLevelEncoder,

		TimeKey:    "time",
		EncodeTime: zapcore.ISO8601TimeEncoder,

		CallerKey:    "caller",
		EncodeCaller: zapcore.ShortCallerEncoder,

		StacktraceKey: "stacktrace",
		LineEnding:    zapcore.DefaultLineEnding,
	}

	zapCore := zapcore.NewCore(
		zapcore.NewJSONEncoder(zapEncoderCfg),
		zapcore.AddSync(os.Stderr),
		zap.InfoLevel,
	)
	logger := zap.New(zapCore, zap.AddCaller())

	execPath, err := os.Executable()
	if err != nil {
		logger.Error("error getting executable path", zap.Error(err))
		return
	}

	var cfg agent.HostConfig
	flags := getFlags(execPath, &cfg)

	app := &cli.App{
		Name:  "mw-agent",
		Usage: "Middleware host agent",
		Commands: []*cli.Command{
			{
				Name:   "start",
				Usage:  "Start Middleware host agent",
				Flags:  flags,
				Before: altsrc.InitInputSourceWithContext(flags, altsrc.NewYamlSourceFromFlagFunc("config-file")),
				Action: func(c *cli.Context) error {
					loggingLevel, err := zap.ParseAtomicLevel(cfg.LoggingLevel)
					if err != nil {
						logger.Error("error getting executable path", zap.Error(err))
						return err
					}

					var w zapcore.WriteSyncer
					if cfg.Logfile != "" {
						logger.Info("redirecting logs to logfile", zap.String("logfile", cfg.Logfile))
						// logfile specified. Update logger to write logs to the
						// give logfile
						w = zapcore.AddSync(&lumberjack.Logger{
							Filename:   cfg.Logfile,
							MaxSize:    cfg.LogfileSize, // megabytes
							MaxBackups: 1,
							MaxAge:     7, // days
						})

					} else {
						w = zapcore.AddSync(os.Stderr)

					}

					zapCore = zapcore.NewCore(
						zapcore.NewJSONEncoder(zapEncoderCfg),
						w,
						loggingLevel.Level(),
					)

					logger := zap.New(zapCore, zap.AddCaller())

					defer func() {
						_ = logger.Sync()
					}()

					if cfg.SelfProfiling {
						profiler := agent.NewProfiler(logger, cfg.ProfilngServerURL)
						// start profiling
						go profiler.StartProfiling("mw-host-agent", cfg.Target, cfg.HostTags)
					}

					infraPlatform := detectInfraPlatform(logger)

					var hostname string

					// Get hostname based on infrastructure platform
					hostname = agent.GetHostnameForPlatform(infraPlatform)

					logger.Info("starting host agent",
						zap.String("agent location", execPath),
						zap.String("hostname", hostname),
						zap.String("OS", runtime.GOOS),
						zap.String("arch", runtime.GOARCH))

					logger.Info("host agent config", zap.Stringer("config", cfg),
						zap.String("version", agentVersion),
						zap.Stringer("infra-platform", infraPlatform))

					if err := prepareRuntimeEnv(&cfg, logger); err != nil {
						return err
					}
					// create hostAgent

					hostAgent, err := agent.NewHostAgent(
						cfg, zapCore,
						agent.WithHostAgentVersion(agentVersion),
						agent.WithHostAgentInfraPlatform(infraPlatform),
					)

					if err != nil {
						return err
					}

					ctx, cancel := context.WithCancel(c.Context)
					defer cancel()

					if cfg.AgentFeatures.SyntheticMonitoring {
						config := worker.Config{
							Mode:                worker.ModeAgent,
							Token:               cfg.APIKey,
							Hostname:            hostname,
							PulsarHost:          cfg.SyntheticMonitoring.ApiURL,
							Location:            hostname,
							UnsubscribeEndpoint: cfg.SyntheticMonitoring.UnsubscribeEndpoint,
							CaptureEndpoint:     cfg.Target + "/v1/metrics",
						}

						logger.Info("starting synthetic worker: ", zap.String("hostname", hostname))
						syntheticWorker, err := worker.New(&config)
						if err != nil {
							logger.Error("Failed to create worker")
						}

						go func(ctx context.Context) {
							for {
								select {
								case <-ctx.Done():
									fmt.Println("Turning off the synthetic monitoring...")
									return
								default:
									syntheticWorker.Run()
								}
							}
						}(ctx)

					}

					svcConfig := &service.Config{
						Name:        "mw-agent",
						DisplayName: "Middleware Host Agent",
						Description: "Middleware Host Agent for collecting observability signals.",
					}

					programWG := &sync.WaitGroup{}
					// errCh is used to control whether the agent should collect telemetry data or not.
					// if any of the module returns error, the agent should not collect telemetry data.
					// For example, if the agent is not able to connect to the target,
					// it should not collect telemetry data until it can connect to the target again.
					errCh := make(chan error)

					// stopCh is used to stop the go routine that can send errors to errCh
					stopCh := make(chan struct{})

					prg := &program{
						logger:    logger,
						hostAgent: hostAgent,
						programWG: programWG,
						errCh:     errCh,
						stopCh:    stopCh,
						args:      os.Args,
					}

					s, err := service.New(prg, svcConfig)
					if err != nil {
						logger.Fatal("could not create OS service", zap.Error(err))
					}

					// Run the service
					err = s.Run()
					if err != nil {
						logger.Error("error after running the service", zap.Error(err))
					}
					return nil
				},
			},
			{
				Name:  "format",
				Usage: "Render the final OTel collector config from a raw ingestion-rules API response (JSON in, YAML out). Used by the OpAMP supervisor; `start` does the same transformation internally.",
				Flags: append(flags,
					&cli.StringFlag{
						Name:  "input",
						Usage: "Path of the ingestion-rules JSON response, or - for stdin",
						Value: "-",
					},
					&cli.StringFlag{
						Name:  "output",
						Usage: "Path to write the rendered OTel YAML to, or - for stdout",
						Value: "-",
					},
					&cli.StringFlag{
						Name:  "config-type",
						Usage: "Which config to render: auto (detect docker socket), docker or nodocker",
						Value: "auto",
					},
					&cli.StringFlag{
						Name:  "edits",
						Usage: "Path of an editor-edits JSON document (OpAMP mw.edits) to apply on top of the rendered rules; needs --edits-status",
					},
					&cli.StringFlag{
						Name:  "base-output",
						Usage: "Path to also write the config rendered from the rules alone (without edits) to",
					},
					&cli.StringFlag{
						Name:  "edits-status",
						Usage: "Path to write the edits result JSON to (only with --edits)",
					},
				),
				Before: altsrc.InitInputSourceWithContext(flags, altsrc.NewYamlSourceFromFlagFunc("config-file")),
				Action: func(c *cli.Context) error {
					editsPath, statusPath := c.String("edits"), c.String("edits-status")
					if editsPath != "" && statusPath == "" {
						return errors.New("--edits needs --edits-status")
					}

					// Logs go to stderr so stdout can carry the YAML.
					loggingLevel, err := zap.ParseAtomicLevel(cfg.LoggingLevel)
					if err != nil {
						return err
					}
					zapCore = zapcore.NewCore(zapcore.NewJSONEncoder(zapEncoderCfg), zapcore.AddSync(os.Stderr), loggingLevel.Level())
					logger := zap.New(zapCore, zap.AddCaller())
					defer func() { _ = logger.Sync() }()

					if err := prepareRuntimeEnv(&cfg, logger); err != nil {
						return err
					}
					infraPlatform := detectInfraPlatform(logger)
					hostAgent, err := agent.NewHostAgent(cfg, zapCore,
						agent.WithHostAgentVersion(agentVersion),
						agent.WithHostAgentInfraPlatform(infraPlatform))
					if err != nil {
						return err
					}

					var input []byte
					if in := c.String("input"); in == "-" {
						input, err = io.ReadAll(os.Stdin)
					} else {
						input, err = os.ReadFile(in)
					}
					if err != nil {
						return fmt.Errorf("read ingestion-rules input: %w", err)
					}

					configType := c.String("config-type")
					switch configType {
					case "auto":
						configType = hostAgent.DetectConfigType()
					case "docker", "nodocker":
					default:
						return fmt.Errorf("invalid --config-type %q (want auto, docker or nodocker)", configType)
					}

					// A nil edits document renders the base only.
					var edits []byte
					if editsPath != "" {
						edits, err = os.ReadFile(editsPath)
						if err != nil {
							return fmt.Errorf("read edits: %w", err)
						}
					}

					render, err := hostAgent.RenderOtelConfig(input, configType, edits)
					if err != nil {
						return err
					}
					if baseOut := c.String("base-output"); baseOut != "" {
						if err := os.WriteFile(baseOut, render.Base, 0600); err != nil {
							return fmt.Errorf("write base config: %w", err)
						}
					}
					if out := c.String("output"); out == "-" {
						_, err = os.Stdout.Write(render.Final)
					} else {
						err = os.WriteFile(out, render.Final, 0600)
					}
					if err != nil {
						return fmt.Errorf("write rendered config: %w", err)
					}
					if render.Status != nil {
						status, err := json.Marshal(render.Status)
						if err != nil {
							return fmt.Errorf("marshal edits status: %w", err)
						}
						if err := os.WriteFile(statusPath, status, 0600); err != nil {
							return fmt.Errorf("write edits status: %w", err)
						}
					}
					logger.Info("rendered otel config", zap.String("config_type", configType), zap.Int("bytes", len(render.Final)))
					return nil
				},
			},
			{
				Name:  "validate",
				Usage: "Check OTel collector config files without starting anything (unknown components or keys, invalid settings, pipeline references). Used by the OpAMP supervisor for its startup fallback config.",
				Flags: append(flags,
					&cli.StringSliceFlag{
						Name:     "config",
						Usage:    "Path of a collector config file; repeat to merge several in order",
						Required: true,
					},
				),
				Before: altsrc.InitInputSourceWithContext(flags, altsrc.NewYamlSourceFromFlagFunc("config-file")),
				Action: func(c *cli.Context) error {
					loggingLevel, err := zap.ParseAtomicLevel(cfg.LoggingLevel)
					if err != nil {
						return err
					}
					zapCore = zapcore.NewCore(zapcore.NewJSONEncoder(zapEncoderCfg), zapcore.AddSync(os.Stderr), loggingLevel.Level())
					logger := zap.New(zapCore, zap.AddCaller())
					defer func() { _ = logger.Sync() }()

					// Same ${env:MW_*} values as `start`.
					if err := prepareRuntimeEnv(&cfg, logger); err != nil {
						return err
					}
					hostAgent, err := agent.NewHostAgent(cfg, zapCore,
						agent.WithHostAgentVersion(agentVersion),
						agent.WithHostAgentInfraPlatform(detectInfraPlatform(logger)))
					if err != nil {
						return err
					}

					paths := c.StringSlice("config")
					if err := hostAgent.ValidateConfigFiles(c.Context, paths); err != nil {
						// Exit 1 with the reason on stderr, where the supervisor reads it.
						return cli.Exit(fmt.Sprintf("invalid config %v: %v", paths, err), 1)
					}
					logger.Info("config is valid", zap.Strings("config", paths))
					return nil
				},
			},
			{
				Name:  "version",
				Usage: "Returns the current agent version",
				Action: func(c *cli.Context) error {
					fmt.Println("Middleware Agent Version", agentVersion)
					return nil
				},
			},
			{
				Name:  "ps",
				Usage: "List discovered services",
				Flags: []cli.Flag{
					&cli.BoolFlag{
						Name:    "all",
						Aliases: []string{"a"},
						Usage:   "Show individual instances instead of grouping by fingerprint",
					},
					&cli.StringFlag{
						Name:    "language",
						Aliases: []string{"l"},
						Usage:   "Filter by language (java, python, node)",
					},
					&cli.BoolFlag{
						Name:    "quiet",
						Aliases: []string{"q"},
						Usage:   "Only display service IDs",
					},
				},
				Action: func(c *cli.Context) error {
					return listServices(c.String("language"), c.Bool("all"), c.Bool("quiet"), logger)
				},
			},
			{
				Name:  "services",
				Usage: "Manage discovered services",
				Subcommands: []*cli.Command{
					{
						Name:  "list",
						Usage: "List discovered services",
						Flags: []cli.Flag{
							&cli.StringFlag{
								Name:    "language",
								Aliases: []string{"l"},
								Usage:   "Filter by language (java, python, node). Lists all languages if omitted.",
							},
							&cli.BoolFlag{
								Name:    "all",
								Aliases: []string{"a"},
								Usage:   "Show individual instances instead of grouping by fingerprint.",
							},
							&cli.BoolFlag{
								Name:    "quiet",
								Aliases: []string{"q"},
								Usage:   "Only display service IDs.",
							},
						},
						Action: func(c *cli.Context) error {
							return listServices(c.String("language"), c.Bool("all"), c.Bool("quiet"), logger)
						},
					},
				},
			},
			{
				Name:  "integrations",
				Usage: "Manage detected integrations",
				Subcommands: []*cli.Command{
					{
						Name:  "list",
						Usage: "List detected integrations (databases, message queues, web servers, etc.)",
						Flags: []cli.Flag{
							&cli.BoolFlag{
								Name:    "all",
								Aliases: []string{"a"},
								Usage:   "Show individual instances.",
							},
							&cli.BoolFlag{
								Name:    "quiet",
								Aliases: []string{"q"},
								Usage:   "Only display integration types.",
							},
						},
						Action: func(c *cli.Context) error {
							return listIntegrations(c.Bool("all"), c.Bool("quiet"), logger)
						},
					},
				},
			},
			{
				Name:  "instrument",
				Usage: "Instrument services",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:     "type",
						Usage:    "Deployment type (systemd, obi)",
						Required: true,
					},
					&cli.StringFlag{
						Name:     "language",
						Usage:    "Language of the service (java, python, node, go)",
						Required: true,
					},
				},
				Action: func(c *cli.Context) error {
					deployType := c.String("type")
					lang := c.String("language")
					serviceName := c.Args().First()

					switch deployType {
					case "systemd":
						return instrumentSystemd(lang, serviceName, logger)
					case "obi":
						return instrumentOBI(lang, serviceName, logger)
					default:
						return fmt.Errorf("unsupported type %q: must be systemd or obi", deployType)
					}
				},
			},
			{
				Name:  "uninstrument",
				Usage: "Uninstrument services",
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:     "type",
						Usage:    "Deployment type (systemd, obi)",
						Required: true,
					},
					&cli.StringFlag{
						Name:  "language",
						Usage: "Language of the service (java, python, node, go). Required for bulk operations.",
					},
				},
				Action: func(c *cli.Context) error {
					deployType := c.String("type")
					serviceName := c.Args().First()
					lang := c.String("language")

					switch deployType {
					case "systemd":
						return uninstrumentSystemd(lang, serviceName, logger)
					case "obi":
						return uninstrumentOBI(serviceName, logger)
					default:
						return fmt.Errorf("unsupported type %q: must be systemd or obi", deployType)
					}
				},
			},
		},
	}

	if err := app.Run(os.Args); err != nil {
		logger.Fatal("could not run application", zap.Error(err))
	}
}

// prepareRuntimeEnv derives the API URLs from the target and exports the MW_*
// environment variables that the ${env:...} placeholders in the OTel config
// resolve against. It is shared by `start` and `format` so both validate and
// run the exact same config.
func prepareRuntimeEnv(cfg *agent.HostConfig, logger *zap.Logger) error {
	var err error
	if cfg.APIURLForConfigCheck == "" {
		cfg.APIURLForConfigCheck, err = agent.GetAPIURLForConfigCheck(cfg.Target)
		// could not derive api url for config check from target
		if err != nil {
			logger.Info("could not derive api url for config check from target",
				zap.String("target", cfg.Target))
			return err
		}

		logger.Info("derived api url for config check",
			zap.String("api-url-for-config-check", cfg.APIURLForConfigCheck))
	}

	if cfg.SyntheticMonitoring.ApiURL == "" {
		cfg.SyntheticMonitoring.ApiURL, err = agent.GetAPIURLForSyntheticMonitoring(cfg.Target)
		// could not derive api url for synthetic monitoring from target
		if err != nil {
			logger.Info("could not derive api url for synthetic monitoring from target",
				zap.String("target", cfg.Target))
			return err
		}

		logger.Info("derived api url for synthetic monitoring",
			zap.String("api-url-for-synthetic-monitoring", cfg.SyntheticMonitoring.ApiURL))
	}

	u, err := url.Parse(cfg.Target)
	if err != nil {
		return err
	}

	target := u.String()
	if u.Port() == "" {
		target += ":443"
	}

	// Set environment variables so that envprovider can fill those in the otel config files
	os.Setenv("MW_TARGET", target)
	os.Setenv("MW_API_KEY", cfg.APIKey)
	os.Setenv("MW_AGENT_GRPC_PORT", cfg.GRPCPort)
	os.Setenv("MW_AGENT_HTTP_PORT", cfg.HTTPPort)
	os.Setenv("MW_AGENT_FLUENT_PORT", cfg.FluentPort)
	os.Setenv("MW_AGENT_INTERNAL_METRICS_PORT", strconv.Itoa(int(cfg.InternalMetricsPort)))
	os.Setenv("MW_AGENT_VERSION", agentVersion)

	if cfg.EnableDataDogReceiver {
		os.Setenv("MW_ENABLE_DATADOG_RECEIVER", "true")
	}

	if cfg.EnableCloudNetworkMonitoring {
		os.Setenv("MW_AGENT_FEATURES_CLOUD_NETWORK_MONITORING", "true")
	}

	if cfg.EnableEbpfApm {
		os.Setenv("MW_AGENT_FEATURES_EBPF_APM", "true")
	}

	if cfg.EnableContinuousProfiling {
		os.Setenv("MW_AGENT_FEATURES_CONTINUOUS_PROFILING", "true")
	}

	// TODO: check if on Windows, socket scheme is different than "unix"
	os.Setenv("MW_DOCKER_ENDPOINT", cfg.DockerEndpoint)

	// Setting MW_HOST_TAGS so that envprovider can fill those in the otel config files
	os.Setenv("MW_HOST_TAGS", cfg.HostTags)
	// Checking if host agent has valid tags
	if err := agent.HasValidTags(cfg.HostTags); err != nil {
		logger.Info("host agent has invalid tags", zap.Error(err))
		return err
	}
	return nil
}
