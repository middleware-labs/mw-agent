package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/middleware-labs/mw-injector/pkg/otelinject"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/confmap"
	"go.opentelemetry.io/collector/confmap/provider/envprovider"
	"go.opentelemetry.io/collector/confmap/provider/fileprovider"
	"go.opentelemetry.io/collector/confmap/provider/yamlprovider"
	"go.opentelemetry.io/collector/featuregate"
	"go.opentelemetry.io/collector/otelcol"
	"go.uber.org/zap"
	"go.uber.org/zap/exp/zapslog"
	"go.uber.org/zap/zapcore"
	yaml "gopkg.in/yaml.v2"
)

var (
	ErrRestartAgent     = errors.New("restart agent due to config change")
	ErrInvalidConfig    = errors.New("invalid config received from backend")
	ErrReportApiFailure = errors.New("failed to report service discovery status to backend")
	// ErrConfigFetchFailure covers failures to fetch or build the otel config
	// (network, parsing, provider errors) as opposed to ErrInvalidConfig, which
	// is a config that was successfully built but fails schema validation.
	ErrConfigFetchFailure = errors.New("failed to fetch or build otel config")
	// ErrRestartStatusCheckFailure covers a restart-status call that failed
	// (network error or timeout, non-200 answer, unreadable body). The backend
	// answers 200 even for a bad token, so such a failure is always transient
	// and must not stop collection.
	ErrRestartStatusCheckFailure = errors.New("failed to check restart status")
	// ErrServiceStopped is the reason given to StopCollector when the agent's
	// service stops: a normal shutdown, not a failure.
	ErrServiceStopped = errors.New("agent service stopped")
)

// HostAgent implements Agent interface for Hosts (e.g Linux)
type HostAgent struct {
	HostConfig
	configCheckDuration time.Duration
	collectorFactories  otelcol.Factories
	collectorSettings   otelcol.CollectorSettings
	collector           *otelcol.Collector
	// collectorMu guards collector, which the collector's goroutine also clears.
	collectorMu sync.Mutex
	// stopRequested is set while StopCollector stops the collector on purpose.
	stopRequested atomic.Bool
	collectorWG   *sync.WaitGroup
	// exit ends the process when the collector fails in supervised mode.
	exit       func(code int)
	zapCore    zapcore.Core
	logger     *zap.Logger
	httpDoFunc func(req *http.Request) (resp *http.Response, err error)

	// listenCtx is canceled when ListenForConfigChanges is told to stop, so an
	// in-flight restart-status call or OpAMP config push doesn't hold up the
	// agent's shutdown (in supervised mode the supervisor stops the agent to
	// apply the very config it pushed). Nil outside that loop.
	listenCtx context.Context

	// opampPushPending is set when a supervised-mode push to the OpAMP server
	// failed; the backend already cleared its restart flag, so retry next tick.
	opampPushPending bool
	Version          string
	applyConfigOnce  sync.Once
}

// HostOptions takes in various options for HostAgent
type HostOptions func(h *HostAgent)

// WithHostAgentVersion sets the agent version
func WithHostAgentVersion(v string) HostOptions {
	return func(h *HostAgent) {
		h.Version = v
	}
}

// WithHostAgentLogger sets the logger to be used with agent logs
func WithHostAgentZapCore(zapCore zapcore.Core) HostOptions {
	return func(h *HostAgent) {
		h.zapCore = zapCore
	}
}

// WithHostAgentIsECSEC2 sets whether the agent is running on
// AWS ECS with EC2 infrastructure
func WithHostAgentInfraPlatform(p InfraPlatform) HostOptions {
	return func(h *HostAgent) {
		h.InfraPlatform = p
	}
}

// NewHostAgent returns new agent for Kubernetes with given options.
func NewHostAgent(cfg HostConfig, zapCore zapcore.Core,
	opts ...HostOptions) (*HostAgent, error) {
	var agent HostAgent
	agent.HostConfig = cfg
	agent.httpDoFunc = http.DefaultClient.Do

	for _, apply := range opts {
		apply(&agent)
	}

	var err error = nil
	// Enable feature gates
	registry := featuregate.GlobalRegistry()

	// PostgreSQL
	err = registry.Set("receiver.postgresql.connectionPool", true)
	if err != nil {
		return nil, err
	}
	err = registry.Set("postgresqlreceiver.preciselagmetrics", true)
	if err != nil {
		return nil, err
	}
	err = registry.Set("receiver.postgresql.separateSchemaAttr", true)
	if err != nil {
		return nil, err
	}
	agent.logger = zap.New(zapCore, zap.AddCaller())

	// Profiles pipelines are rejected without this gate (Alpha). It only allows them; the
	// backend config adds one when continuous profiling is enabled. Logged, not returned: a
	// collector release that drops the gate must not stop every host agent from starting.
	if err := registry.Set("service.profilesSupport", true); err != nil {
		agent.logger.Error("failed to set the service.profilesSupport feature gate", zap.Error(err))
	}

	configCheckDuration, err := time.ParseDuration(cfg.ConfigCheckInterval)
	if err != nil {
		return nil, err
	}

	agent.configCheckDuration = configCheckDuration

	collectorFactories, err := agent.getFactories()
	if err != nil {
		return nil, err
	}

	agent.collectorFactories = collectorFactories
	agent.collectorSettings = otelcol.CollectorSettings{
		DisableGracefulShutdown: true,
		LoggingOptions: func() []zap.Option {
			// if logfile is specified, then write logs to the file using zapFileCore
			if cfg.Logfile != "" {
				return []zap.Option{
					zap.WrapCore(func(core zapcore.Core) zapcore.Core {
						return zapCore
					}),
				}
			}
			return []zap.Option{}
		}(),

		BuildInfo: component.BuildInfo{
			Command:     "mw-otelcontribcol",
			Description: "Middleware OpenTelemetry Collector Contrib",
			Version:     agent.Version,
		},

		Factories: func() (otelcol.Factories, error) {
			return agent.getFactories()
		},
		ConfigProviderSettings: agent.getConfigProviderSettings(agent.OtelConfigFile),
	}
	agent.collectorWG = &sync.WaitGroup{}
	agent.exit = os.Exit

	return &agent, nil
}

var (
	ErrKeyNotFound     = fmt.Errorf("'%s' key not found", Receivers)
	ErrParseReceivers  = fmt.Errorf("failed to parse %s in otel config file", Receivers)
	ErrParseProcessors = fmt.Errorf("failed to parse %s in otel config file", Processors)
	ErrParseService    = fmt.Errorf("failed to parse %s in otel config file", Service)
	ErrParsePipelines  = fmt.Errorf("failed to parse %s in otel config file", Pipelines)
	ErrParseMetrics    = fmt.Errorf("failed to parse %s in otel config file", Metrics)
)

type configType struct {
	Docker     map[string]interface{} `json:"docker"`
	NoDocker   map[string]interface{} `json:"nodocker"`
	Deployment map[string]interface{} `json:"deployment"`
	DaemonSet  map[string]interface{} `json:"daemonset"`
}

// IntegrationType represents the type of the database.
type IntegrationType int

const (
	PostgreSQL IntegrationType = iota
	MongoDB
	MySQL
	MariaDB
	Redis
	Cassandra
	Elasticsearch
	Clickhouse
)

type integrationConfiguration struct {
	// In future this struct can be extended to further accomodate new integrations.
	Path     string `json:"path"`
	Endpoint string `json:"endpoint"`
}

type apiResponseForYAML struct {
	Status              bool                     `json:"status"`
	Config              configType               `json:"config"`
	PgdbConfig          integrationConfiguration `json:"pgdb_config"`
	MongodbConfig       integrationConfiguration `json:"mongodb_config"`
	MysqlConfig         integrationConfiguration `json:"mysql_config"`
	MariaDBConfig       integrationConfiguration `json:"mariadb_config"`
	RedisConfig         integrationConfiguration `json:"redis_config"`
	ElasticsearchConfig integrationConfiguration `json:"elasticsearch_config"`
	CassandraConfig     integrationConfiguration `json:"cassandra_config"`
	ClickhouseConfig    integrationConfiguration `json:"clickhouse_config"`
	Message             string                   `json:"message"`
}

type rollout struct {
	Deployment bool `json:"deployment"`
	Daemonset  bool `json:"daemonset"`
}

type apiResponseForRestart struct {
	Status  bool    `json:"status"`
	Restart bool    `json:"restart"`
	Rollout rollout `json:"rollout"`
	Message string  `json:"message"`
}

type TrackingMetadata struct {
	HostID        string `json:"host_id"`
	Platform      string `json:"platform"`
	AgentVersion  string `json:"agent_version"`
	InfraPlatform string `json:"infra_platform"`
	Reason        string `json:"reason"`
}
type TrackingPayload struct {
	Status   string           `json:"status"`
	Metadata TrackingMetadata `json:"metadata"`
}

var (
	apiPathForYAML         = "api/v1/agent/ingestion-rules"
	apiPathForRestart      = "api/v1/agent/restart-status"
	apiAgentTrack          = "api/v1/agent/tracking"
	apiPathForConfigGroups = "api/v1/agent/public/setting/config-groups" // Apply config class to hosts
)

// apiKeyHeader carries the account API key on the agent management APIs. It
// used to be passed as a URL path segment, which returned a confusing 404 from
// the router when the key was malformed. See AGE-533.
const apiKeyHeader = "mw-api-key"

// newAgentAPIRequest builds a request against the agent management APIs with
// the API key set as a header. body may be nil for requests without one.
func newAgentAPIRequest(method, url, apiKey string, body []byte) (*http.Request, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}

	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set(apiKeyHeader, apiKey)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	return req, nil
}

func (d IntegrationType) String() string {
	switch d {
	case PostgreSQL:
		return "postgresql"
	case MongoDB:
		return "mongodb"
	case MySQL:
		return "mysql"
	case MariaDB:
		return "mariadb"
	case Redis:
		return "redis"
	case Cassandra:
		return "cassandra"
	case Elasticsearch:
		return "elasticsearch"
	case Clickhouse:
		return "clickhouse"
	}
	return "unknown"
}

func (c *HostAgent) getConfigProviderSettings(uris ...string) otelcol.ConfigProviderSettings {
	return otelcol.ConfigProviderSettings{
		ResolverSettings: confmap.ResolverSettings{
			ProviderFactories: []confmap.ProviderFactory{
				fileprovider.NewFactory(),
				yamlprovider.NewFactory(),
				envprovider.NewFactory(),
			},
			URIs: uris,
		},
	}
}
func convertTabsToSpaces(input []byte, tabWidth int) []byte {
	// Find the tab character in the input
	tabChar := byte('\t')

	// Calculate the number of spaces needed to replace each tab
	spaces := bytes.Repeat([]byte(" "), tabWidth)

	// Replace tabs with spaces using bytes.Replace
	output := bytes.Replace(input, []byte{tabChar}, spaces, -1)

	return output
}

func (c *HostAgent) updateConfigWithRestrictions(config map[string]interface{}) (map[string]interface{}, error) {

	receiversData, ok := config[Receivers].(map[string]interface{})
	if !ok {
		return nil, ErrParseReceivers
	}

	serviceData, ok := config[Service].(map[string]interface{})
	if !ok {
		return nil, ErrParseService
	}

	pipelinesData, ok := serviceData[Pipelines].(map[string]interface{})
	if !ok {
		return nil, ErrParsePipelines
	}

	for key, _ := range pipelinesData {
		if !c.HostConfig.AgentFeatures.LogCollection && strings.HasPrefix(key, "logs") {
			delete(pipelinesData, key)
		}

		if !c.HostConfig.AgentFeatures.MetricCollection && strings.HasPrefix(key, "metrics") {
			delete(pipelinesData, key)
		}
	}

	// For agents >= 1.21 the backend renames some receivers (filelog ->
	// file_log, hostmetrics -> host_metrics, kubeletstats -> kubelet_stats),
	// so delete both names.
	if !c.HostConfig.AgentFeatures.LogCollection {
		delete(receiversData, "filelog")
		delete(receiversData, "file_log")
		delete(receiversData, "windowseventlog")
	}

	if !c.HostConfig.AgentFeatures.MetricCollection {
		delete(receiversData, "hostmetrics")
		delete(receiversData, "host_metrics")
		delete(receiversData, "windowsperfcounters")
		delete(receiversData, "docker_stats")
		delete(receiversData, "prometheus")
		delete(receiversData, "kubeletstats")
		delete(receiversData, "kubelet_stats")
		delete(receiversData, "k8s_cluster")
	}

	return config, nil
}

func (c *HostAgent) updateConfig(config map[string]interface{}, cnf integrationConfiguration) (map[string]interface{}, error) {

	if c.isIPPortFormat(cnf.Endpoint) {
		return config, nil
	}
	// Read the YAML file
	yamlData, err := os.ReadFile(cnf.Path)
	if err != nil {
		return map[string]interface{}{}, err
	}

	// Unmarshal the YAML data into a temporary map[string]interface{}
	updatedYamlData := convertTabsToSpaces(yamlData, 2)
	tempMap := make(map[string]interface{})
	err = yaml.Unmarshal(updatedYamlData, &tempMap)
	if err != nil {
		return map[string]interface{}{}, err
	}

	// Add the temporary map to the existing "receiver" key
	receiverData, ok := config["receivers"].(map[string]interface{})
	if !ok {
		return map[string]interface{}{}, ErrKeyNotFound
	}

	for key, value := range tempMap {
		mapValue, mapValueOk := value.(map[interface{}]interface{})
		if mapValueOk {
			oldValue, oldValueOk := receiverData[key]
			if oldValueOk {
				oldMapValue, oldMapValueOk := oldValue.(map[string]interface{})
				if oldMapValueOk {
					for k, v := range mapValue {
						strKey, keyOk := k.(string)
						if keyOk {
							oldMapValue[strKey] = v
						} else {
							c.logger.Info("invalid key type", zap.Any("key type", k))
						}
					}
					receiverData[key] = oldMapValue
				}
			}
		}
	}

	return config, nil
}

func (c *HostAgent) updateConfigFile(configType string) error {
	body, err := c.fetchIngestionRules(configType)
	if err != nil {
		return err
	}

	apiYAMLBytes, err := c.BuildOtelConfig(body, configType)
	if err != nil {
		return err
	}

	if err := os.WriteFile(c.OtelConfigFile, apiYAMLBytes, 0644); err != nil {
		return fmt.Errorf("failed to write new configuration data to file %s: %w", c.OtelConfigFile, err)
	}

	return nil
}

// fetchIngestionRules returns the raw ingestion-rules API response for this host.
// collectorRunningParam is the col_running query parameter: "1" while the
// collector runs, "0" otherwise.
func (c *HostAgent) collectorRunningParam() string {
	if c.runningCollector() != nil {
		return "1"
	}
	return "0"
}

func (c *HostAgent) fetchIngestionRules(configType string) ([]byte, error) {
	// _, apiURLForYAML := checkForConfigURLOverrides()

	hostname := GetHostnameForPlatform(c.InfraPlatform)

	// Call Webhook
	u, err := url.Parse(c.APIURLForConfigCheck)
	if err != nil {
		return nil, err
	}

	baseURL := u.JoinPath(apiPathForYAML)
	params := url.Values{}
	params.Add("config", configType)
	params.Add("platform", runtime.GOOS)
	params.Add("host_id", hostname)
	params.Add("host_tags", c.HostTags)
	params.Add("agent_version", c.Version)
	params.Add("infra_platform", fmt.Sprint(c.InfraPlatform))

	if c.EnableDataDogReceiver {
		params.Add("enable_datadog_receiver", "true")
	}

	if c.EnableCloudNetworkMonitoring {
		params.Add("enable_cloud_network_monitoring", "true")
	}

	if c.EnableEbpfApm {
		params.Add("enable_ebpf_apm", "true")
	}

	if c.EnableContinuousProfiling {
		params.Add("enable_continuous_profiling", "true")
	}

	params.Add("col_running", c.collectorRunningParam())

	// Add Query Parameters to the URL
	baseURL.RawQuery = params.Encode() // Escape Query Parameters

	url := baseURL.String()
	req, err := newAgentAPIRequest(http.MethodGet, url, c.APIKey, nil)
	if err != nil {
		return nil, err
	}

	resp, err := c.httpDoFunc(req)
	if err != nil {
		return nil, fmt.Errorf("failed to call get configuration api for %s: %w", url, err)
	}

	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("get configuration api returned non-200 status: %d", resp.StatusCode)
	}

	// Read response body
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	return body, nil
}

// BuildOtelConfig turns a raw ingestion-rules API response into the final OTel
// collector YAML the agent runs: it picks the docker/nodocker variant, merges the
// integration credential files referenced by the response (e.g. pgdb_config.path),
// applies the ECS, feature-restriction and host-tag overlays, and validates the
// result against this binary's component factories. The returned YAML still
// contains ${env:MW_*} placeholders; the MW_* environment must be set exactly
// as `start` sets it (see prepareRuntimeEnv). `mw-agent format` exposes this to
// the OpAMP supervisor.
func (c *HostAgent) BuildOtelConfig(body []byte, configType string) ([]byte, error) {
	apiYAMLConfig, err := c.renderRulesConfig(body, configType)
	if err != nil {
		return nil, err
	}
	return c.finishOtelConfig(apiYAMLConfig)
}

// renderRulesConfig runs the host-dependent steps that come before the editor
// edits (see RenderOtelConfig): variant, integration credential files and ECS.
func (c *HostAgent) renderRulesConfig(body []byte, configType string) (map[string]interface{}, error) {
	// Unmarshal JSON response into ApiResponse struct
	var apiResponse apiResponseForYAML
	if err := json.Unmarshal(body, &apiResponse); err != nil {
		return nil, fmt.Errorf("failed to unmarshal api response: %w", err)
	}
	var err error

	// Verify API Response
	if !apiResponse.Status {
		return nil, fmt.Errorf("failure status from api response for ingestion rules: %t", apiResponse.Status)
	}

	var apiYAMLConfig map[string]interface{}
	if len(apiResponse.Config.Docker) == 0 && len(apiResponse.Config.NoDocker) == 0 {
		return nil, fmt.Errorf("failed to get valid response, config docker len: %d, config no docker len: %d",
			len(apiResponse.Config.Docker), len(apiResponse.Config.NoDocker))
	}

	// The backend returns only the requested variant (?config=docker|nodocker).
	// Use the requested one when present, otherwise whichever one the response
	// carries, so a caller that detects the docker socket differently from the
	// fetcher (e.g. `format` run by the supervisor) never renders an empty config.
	apiYAMLConfig = apiResponse.Config.NoDocker
	if configType == "docker" {
		apiYAMLConfig = apiResponse.Config.Docker
	}
	if len(apiYAMLConfig) == 0 {
		fallback := "docker"
		apiYAMLConfig = apiResponse.Config.Docker
		if len(apiYAMLConfig) == 0 {
			fallback = "nodocker"
			apiYAMLConfig = apiResponse.Config.NoDocker
		}
		c.logger.Warn("requested config variant missing from ingestion-rules response; using the available one",
			zap.String("requested", configType), zap.String("using", fallback))
	}

	integrationConfigs := map[IntegrationType]integrationConfiguration{
		PostgreSQL:    apiResponse.PgdbConfig,
		MongoDB:       apiResponse.MongodbConfig,
		MySQL:         apiResponse.MysqlConfig,
		MariaDB:       apiResponse.MariaDBConfig,
		Redis:         apiResponse.RedisConfig,
		Elasticsearch: apiResponse.ElasticsearchConfig,
		Cassandra:     apiResponse.CassandraConfig,
		Clickhouse:    apiResponse.ClickhouseConfig,
	}

	for integrationType, integrationConfig := range integrationConfigs {
		if c.checkIntConfigValidity(integrationType, integrationConfig) {
			apiYAMLConfig, err = c.updateConfig(apiYAMLConfig, integrationConfig)
			if err != nil {
				return nil, err
			}
		}
	}

	// Add awsecscontainermetrics receiver dynamically if the agent is running inside ECS + Fargate setup
	if c.InfraPlatform == InfraPlatformECSFargate || c.InfraPlatform == InfraPlatformECSEC2 {

		apiYAMLConfig, err = c.updateConfigForECS(apiYAMLConfig)
		if err != nil {
			return nil, err
		}

	}

	return apiYAMLConfig, nil
}

// finishOtelConfig applies the feature-restriction and host-tag overlays,
// marshals and validates. A config that fails validation is reported with
// UpdateAgentTrackStatus; only the base render may do that (edited copies use
// overlayAndMarshal + validateOtelConfig directly).
func (c *HostAgent) finishOtelConfig(apiYAMLConfig map[string]interface{}) ([]byte, error) {
	apiYAMLBytes, err := c.overlayAndMarshal(apiYAMLConfig)
	if err != nil {
		return nil, err
	}
	invalid, err := c.validateOtelConfig(apiYAMLBytes)
	if err != nil {
		return nil, err
	}
	if invalid != nil {
		trackErr := c.UpdateAgentTrackStatus(invalid)
		if trackErr != nil {
			c.logger.Error("failed to update agent track status", zap.Error(trackErr))
		}
		return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, invalid)
	}
	return apiYAMLBytes, nil
}

// overlayAndMarshal applies the feature restrictions and host tags (both modify
// apiYAMLConfig in place) and marshals the result.
func (c *HostAgent) overlayAndMarshal(apiYAMLConfig map[string]interface{}) ([]byte, error) {
	var err error
	if !c.AgentFeatures.LogCollection || !c.AgentFeatures.MetricCollection {
		apiYAMLConfig, err = c.updateConfigWithRestrictions(apiYAMLConfig)
		if err != nil {
			return nil, err
		}
	}

	// Adding host tags as resource attributes
	if c.HostTags != "" {
		apiYAMLConfig, err = c.updateConfigForHostTags(apiYAMLConfig)
		if err != nil {
			return nil, err
		}
	}
	//apiYAMLConfig = c.fixTelemetryConfig(apiYAMLConfig)

	apiYAMLBytes, err := yaml.Marshal(apiYAMLConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal api data: %w", err)
	}

	return apiYAMLBytes, nil
}

// validateOtelConfig checks rendered YAML against this binary's component
// factories, without side effects. err is a config that cannot be loaded (bad
// YAML, unknown component type, invalid keys); invalid is a loaded config that
// fails Validate().
func (c *HostAgent) validateOtelConfig(apiYAMLBytes []byte) (invalid error, err error) {
	// check if the config is valid, otherwise return an error
	factories, err := c.getFactories()
	if err != nil {
		return nil, fmt.Errorf("failed to get factories: %w", err)
	}

	cfgProviderSettings := c.getConfigProviderSettings("yaml:" + string(apiYAMLBytes))

	configProvider, err := otelcol.NewConfigProvider(cfgProviderSettings)
	if err != nil {
		return nil, err
	}
	if configProvider == nil {
		return nil, fmt.Errorf("config provider is nil, check YAML format and provider settings")
	}
	cfg, err := configProvider.Get(context.Background(), factories)
	if err != nil {
		return nil, err
	}
	return cfg.Validate(), nil
}

// ValidateConfigFiles checks collector config files (merged in order, with
// ${env:...} resolved) the way `otelcol validate` does: unknown components or
// keys, each component's own Validate(), and pipeline references. Nothing is
// started and nothing is sent.
func (c *HostAgent) ValidateConfigFiles(ctx context.Context, uris []string) error {
	settings := c.collectorSettings
	settings.ConfigProviderSettings = c.getConfigProviderSettings(uris...)
	col, err := otelcol.NewCollector(settings)
	if err != nil {
		return err
	}
	return col.DryRun(ctx)
}

// GetUpdatedYAMLPath gets the correct otel configuration file
// DetectConfigType returns "docker" when the configured docker endpoint is a
// live unix socket on this host, otherwise "nodocker".
func (c *HostAgent) DetectConfigType() string {
	dockerSocketPath := strings.Split(c.DockerEndpoint, "//")
	if len(dockerSocketPath) != 2 || !isSocketFn(dockerSocketPath[1]) {
		return "nodocker"
	}
	return "docker"
}

func (c *HostAgent) getOtelConfig() (string, error) {
	configType := c.DetectConfigType()

	if err := c.updateConfigFile(configType); err != nil {
		if errors.Is(err, ErrInvalidConfig) {
			return c.OtelConfigFile, err
		}
		return c.OtelConfigFile, fmt.Errorf("%w: %v", ErrConfigFetchFailure, err)
	}

	return c.OtelConfigFile, nil
}

// isIPPortFormat checks if the given endpoint string is in the format of IPv4:PORT.
// The function also considers localhost as an IP.
// The function returns true if the endpoint matches the regex pattern, false otherwise.
func (c *HostAgent) isIPPortFormat(endpoint string) bool {
	// Regex for IPv4:PORT format, also consider localhost as an IP
	regexPattern := `(?:localhost|((?:25[0-5]|2[0-4][0-9]|[01]?[0-9][0-9]?)\.(?:25[0-5]|2[0-4][0-9]|[01]?[0-9][0-9]?)\.(?:25[0-5]|2[0-4][0-9]|[01]?[0-9][0-9]?)\.(?:25[0-5]|2[0-4][0-9]|[01]?[0-9][0-9]?))):(?:[0-9]|[1-9][0-9]{1,4}|[1-5][0-9]{4}|6[0-5][0-5][0-3][0-5])$`

	// Compile the regular expression
	regex, err := regexp.Compile(regexPattern)
	if err != nil {
		c.logger.Error("error invalid regexPattern for IP:Port format", zap.Error(err))
		return false
	}

	// Path variable is IP:PORT for these integrations -> Clickhouse, Redpanda
	if regex.MatchString(endpoint) {
		c.logger.Info("found valid endpoint", zap.String("endpoint", endpoint))
		return true
	}
	return false
}

func (c *HostAgent) checkIntConfigValidity(integrationType IntegrationType, cnf integrationConfiguration) bool {
	if cnf.Path != "" {
		// Check if the file exists
		if _, err := os.Stat(cnf.Path); os.IsNotExist(err) {
			c.logger.Warn(fmt.Sprintf("%v config file not found", integrationType), zap.String("path", cnf.Path))
			return false
		}

		return true
	} else if cnf.Endpoint != "" {
		if c.isIPPortFormat(cnf.Endpoint) {
			return true
		}
	}
	return false
}

func (c *HostAgent) callRestartStatusAPI() error {
	if c.RemoteAgentEnabled && c.opampPushPending {
		c.logger.Info("supervised mode: retrying failed push to OpAMP server")
		return c.pushIngestionRulesToOpAMPServer()
	}

	// apiURLForRestart, _ := checkForConfigURLOverrides()
	hostname := GetHostnameForPlatform(c.InfraPlatform)
	u, err := url.Parse(c.APIURLForConfigCheck)
	if err != nil {
		return err
	}

	baseURL := u.JoinPath(apiPathForRestart)
	params := url.Values{}
	params.Add("host_id", hostname)
	params.Add("platform", runtime.GOOS)
	params.Add("agent_version", c.Version)
	params.Add("infra_platform", fmt.Sprint(c.InfraPlatform))

	params.Add("col_running", c.collectorRunningParam())

	// Add Query Parameters to the URL
	baseURL.RawQuery = params.Encode() // Escape Query Parameters

	client := &http.Client{Timeout: 10 * time.Second}
	url := baseURL.String()
	req, err := newAgentAPIRequest(http.MethodGet, url, c.APIKey, nil)
	if err != nil {
		return err
	}

	resp, err := client.Do(req.WithContext(c.requestContext()))
	if err != nil {
		return fmt.Errorf("%w: failed to call restart api for url %s: %v",
			ErrRestartStatusCheckFailure, url, err)
	}

	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: restart api returned non-200 status: %d",
			ErrRestartStatusCheckFailure, resp.StatusCode)
	}

	var apiResponse apiResponseForRestart
	if err := json.NewDecoder(resp.Body).Decode(&apiResponse); err != nil {
		return fmt.Errorf("%w: failed to unmarshal restart api response: %v",
			ErrRestartStatusCheckFailure, err)
	}

	if apiResponse.Restart {
		if c.RemoteAgentEnabled {
			// The OpAMP supervisor owns the OTel config: hand the raw ingestion
			// rules to the OpAMP server, which pushes them down as RemoteConfig.
			// The supervisor renders them with `mw-agent format` (credential
			// files stay on this host) and restarts us with the result.
			c.logger.Info("supervised mode: pushing updated ingestion rules to OpAMP server")
			return c.pushIngestionRulesToOpAMPServer()
		}

		c.logger.Info("fetching updated configuration from backend")
		if _, err := c.getOtelConfig(); err != nil {
			return err
		}

		return ErrRestartAgent
	}

	return err
}

func (c *HostAgent) applyConfigClassToHosts() error {
	hostname := GetHostnameForPlatform(c.InfraPlatform)
	u, err := url.Parse(c.APIURLForConfigCheck)
	if err != nil {
		return err
	}

	// Build the URL: /agent/public/setting/config-groups/group/{groupName}
	baseURL := u.JoinPath(apiPathForConfigGroups)
	baseURL = baseURL.JoinPath("group")
	baseURL = baseURL.JoinPath("default")

	// Prepare request body
	reqBody := map[string][]string{
		"hostIds": {hostname},
	}
	jsonData, err := json.Marshal(reqBody)
	if err != nil {
		return fmt.Errorf("failed to marshal request body: %w", err)
	}

	req, err := newAgentAPIRequest(http.MethodPut, baseURL.String(), c.APIKey, jsonData)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req = req.WithContext(ctx)

	// Shared client so tests can intercept it; the context carries the timeout.
	resp, err := c.httpDoFunc(req)
	if err != nil {
		return fmt.Errorf("failed to call config groups api for url %s: %w", baseURL.String(), err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("config groups api returned non-200 status: %d", resp.StatusCode)
	}

	var apiResponse struct {
		Status  bool        `json:"status"`
		Message string      `json:"message"`
		Setting interface{} `json:"setting"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&apiResponse); err != nil {
		return fmt.Errorf("failed to unmarshal config groups api response: %w", err)
	}

	if !apiResponse.Status {
		return fmt.Errorf("config groups api returned error: %s", apiResponse.Message)
	}

	c.logger.Info("successfully applied config class to host",
		zap.String("group_name", "default"),
		zap.String("host_id", hostname))

	return nil
}

// ListenForConfigChanges listens for configuration changes for the
// agent on the Middleware backend and restarts the agent if configuration
// has changed.
func (c *HostAgent) ListenForConfigChanges(errCh chan<- error,
	stopCh <-chan struct{}) error {

	var err error
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-stopCh:
			cancel()
		case <-ctx.Done():
		}
	}()
	c.listenCtx = ctx

	if c.RemoteAgentEnabled {
		// Supervised mode: the OpAMP supervisor already provided the OTel
		// config file we were started with. Only poll for changes below.
		c.logger.Info("supervised mode: skipping initial config fetch")
		if !sendUnlessStopped(errCh, stopCh, nil) {
			return nil
		}
	} else {
		// First fetch the config
		_, err = c.getOtelConfig()
		if !sendUnlessStopped(errCh, stopCh, err) {
			return nil
		}
	}

	ticker := time.NewTicker(c.configCheckDuration)

	for {
		c.logger.Debug("checking for config change every",
			zap.String("config check duration", c.configCheckDuration.String()))
		select {
		case <-stopCh:
			ticker.Stop()
			return nil
		case <-ticker.C:
			err = c.callRestartStatusAPI()

			// Apply config class to hosts only once when the agent starts
			c.applyConfigOnce.Do(func() {
				if applyErr := c.applyConfigClassToHosts(); applyErr != nil {
					c.logger.Error("failed to apply config class", zap.Error(applyErr))
				}
			})
			if !sendUnlessStopped(errCh, stopCh, err) {
				ticker.Stop()
				return nil
			}
		}
	}
}

// sendUnlessStopped sends err on errCh unless stopCh is closed, and reports
// whether it was sent. After stopCh is closed nobody may be reading errCh any
// more, so a blocked send would never return.
func sendUnlessStopped(errCh chan<- error, stopCh <-chan struct{}, err error) bool {
	select {
	case <-stopCh:
		return false
	default:
	}
	select {
	case errCh <- err:
		return true
	case <-stopCh:
		return false
	}
}

// requestContext is the context for the config loop's HTTP calls: canceled
// when the loop is stopped.
func (c *HostAgent) requestContext() context.Context {
	if c.listenCtx != nil {
		return c.listenCtx
	}
	return context.Background()
}

func (c *HostAgent) UpdateAgentTrackStatus(reason error) error {
	c.logger.Info("Starting UpdateAgentTrackStatus")
	hostname := GetHostnameForPlatform(c.InfraPlatform)
	u, err := url.Parse(c.APIURLForConfigCheck)
	if err != nil {
		return err
	}
	baseURL := u.JoinPath(apiAgentTrack)
	payload := TrackingPayload{
		Status: "validate",
		Metadata: TrackingMetadata{
			HostID:        hostname,
			Platform:      runtime.GOOS,
			AgentVersion:  c.Version,
			InfraPlatform: fmt.Sprint(c.InfraPlatform),
			Reason:        reason.Error(),
		},
	}
	// Marshal payload to JSON
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal payload: %w", err)
	}
	req, err := newAgentAPIRequest(http.MethodPost, baseURL.String(), c.APIKey, payloadBytes)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 10 * time.Second}
	// Make the request
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("Agent Track API request failed: %w", err)
	}
	defer resp.Body.Close()
	// Check status code
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Agent Track API returned non-200 status code: %d", resp.StatusCode)
	}
	c.logger.Info("Successfully updated agent track status")
	return nil
}

// exitCodeCollectorFailed is the agent's exit code when its collector fails in
// supervised mode.
const exitCodeCollectorFailed = 1

// errCollectorStoppedItself is the reason when the collector ends without an
// error nobody asked for: Run returns nil after a component's fatal error.
var errCollectorStoppedItself = errors.New("collector stopped after a fatal component error, see the agent log")

func (c *HostAgent) runningCollector() *otelcol.Collector {
	c.collectorMu.Lock()
	defer c.collectorMu.Unlock()
	return c.collector
}

func (c *HostAgent) setRunningCollector(collector *otelcol.Collector) {
	c.collectorMu.Lock()
	defer c.collectorMu.Unlock()
	c.collector = collector
}

// StartCollector initializes a new OpenTelemetry collector with the configured
// settings and starts it. This function blocks until the collector is stopped
func (c *HostAgent) StartCollector() error {
	if c.runningCollector() != nil {
		return nil
	}

	collector, err := otelcol.NewCollector(c.collectorSettings)
	if err != nil {
		return err
	}

	c.setRunningCollector(collector)
	c.stopRequested.Store(false)

	c.collectorWG.Add(1)
	go func() {
		defer c.collectorWG.Done()
		c.handleCollectorEnd(collector.Run(context.Background()))
	}()

	return nil

}

// handleCollectorEnd handles the collector's Run returning.
func (c *HostAgent) handleCollectorEnd(runErr error) {
	if c.stopRequested.Load() {
		// Run also returns a component's shutdown error. That is not why the
		// collector stopped, and it must not use the failure line below, which
		// the supervisor reports as the reason. StopCollector clears c.collector.
		if runErr != nil {
			c.logger.Warn("collector stopped on request, with a shutdown error", zap.Error(runErr))
		} else {
			c.logger.Info("collector server run finished gracefully")
		}
		return
	}

	if runErr == nil {
		if !c.RemoteAgentEnabled {
			c.logger.Info("collector server run finished gracefully")
			return
		}
		runErr = errCollectorStoppedItself
	}

	c.logger.Error("collector server run finished with error", zap.Error(runErr))
	c.setRunningCollector(nil)

	// In supervised mode nothing in this process restarts the collector, so
	// staying up would leave an agent that collects nothing while its supervisor
	// sees it running. Exit so the supervisor can act. It reads the reason from
	// the log line above, so keep that line first.
	if c.RemoteAgentEnabled {
		_ = c.logger.Sync()
		c.exit(exitCodeCollectorFailed)
	}
}

func (c *HostAgent) StopCollector(err error) {
	serviceStopped := errors.Is(err, ErrServiceStopped)
	collector := c.runningCollector()
	if collector != nil {
		c.stopRequested.Store(true)
		if serviceStopped {
			c.logger.Info("stopping telemetry collection", zap.Error(err))
		} else {
			c.logger.Error("stopping telemetry collection", zap.Error(err))
		}
		collector.Shutdown()
		c.collectorWG.Wait()
		c.logger.Info("stopped telemetry collection at", zap.Time("time", time.Now()))
		c.setRunningCollector(nil)
		return
	}
	if !serviceStopped {
		c.logger.Error("received error while telemetry collection is not running", zap.Error(err))
	}
}

func (c *HostAgent) fixTelemetryConfig(config map[string]interface{}) map[string]interface{} {
	serviceData, ok := config["service"].(map[string]interface{})
	if !ok {
		return config
	}

	// Remove the entire telemetry section
	delete(serviceData, "telemetry")

	return config
}

func (c *HostAgent) ReportServices(
	errCh chan<- error,
	stopCh <-chan struct{},
) error {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		c.logger.Info("service discovery reporting is not supported on this platform; skipping")
		return nil
	}

	if !c.AgentFeatures.ServiceReporting {
		c.logger.Info("service discovery reporting is disabled; skipping")
		return nil
	}

	// Parse duration, fallback to 5m if invalid or empty
	reportInterval, err := time.ParseDuration(c.ServiceReportInterval)
	if err != nil || reportInterval <= 0 {
		c.logger.Warn("invalid or missing service report interval; defaulting to 5m",
			zap.String("value", c.ServiceReportInterval))
		reportInterval = 5 * time.Minute
	}

	// 1. FIRE IMMEDIATELY ON START
	c.logger.Info("starting initial service discovery report")
	if err := c.ReportAgentStatusAPI(); err != nil {
		select {
		case errCh <- err:
		case <-stopCh:
			return nil
		}
	}

	// 2. START THE TICKER FOR SUBSEQUENT REPORTS
	ticker := time.NewTicker(reportInterval)
	defer ticker.Stop()

	for {
		select {
		case <-stopCh:
			return nil
		case <-ticker.C:
			err := c.ReportAgentStatusAPI()
			if err != nil {
				select {
				case errCh <- err:
				case <-stopCh:
					return nil
				}
			}
		}
	}
}

// zapToSlog adapts a zap.Logger into a *slog.Logger so library packages that
// accept the stdlib logger (e.g. mw-injector) can emit through the agent's
// existing zap pipeline. Returns nil for a nil input (callers treat nil as
// "no logging").
func zapToSlog(z *zap.Logger) *slog.Logger {
	if z == nil {
		return nil
	}
	return slog.New(zapslog.NewHandler(z.Core()))
}

func (c *HostAgent) ReportAgentStatusAPI() error {
	defer func() {
		if r := recover(); r != nil {
			// Capture the panic and assign it to the named 'err' return variable
			err := fmt.Errorf("recovered from panic in ReportStatus: %v", r)
			zap.Error(err)
		}
	}()
	hostname := getHostname()
	apikey := c.APIKey
	err := otelinject.ReportStatusWithLogger(hostname, apikey, c.APIURLForConfigCheck, c.Version, c.InfraPlatform.String(), zapToSlog(c.logger))
	if err != nil {
		zap.Error(err)
		return fmt.Errorf("%w: %v", ErrReportApiFailure, err)
	}
	return nil
}

// opampServerHTTPBase derives the OpAMP server's REST base URL from its
// websocket endpoint, e.g. wss://acct.middleware.io/v1/opamp -> https://acct.middleware.io
func opampServerHTTPBase(opampURL string) (string, error) {
	u, err := url.Parse(opampURL)
	if err != nil {
		return "", fmt.Errorf("invalid opamp server url %q: %w", opampURL, err)
	}
	switch u.Scheme {
	case "ws":
		u.Scheme = "http"
	case "wss":
		u.Scheme = "https"
	case "http", "https":
	default:
		return "", fmt.Errorf("unsupported opamp server url scheme %q", u.Scheme)
	}
	u.Path, u.RawQuery, u.Fragment = "", "", ""
	return u.String(), nil
}

// pushIngestionRulesToOpAMPServer fetches the current ingestion rules and hands
// them, unrendered, to the OpAMP server (POST /api/v1/agents/{id}/config/push,
// authenticated with the account API key). The server stores them and pushes
// them to the supervisor as RemoteConfig. Failures are reported as
// ErrConfigFetchFailure so the running collector is left alone, and the push is
// retried on the next config check.
func (c *HostAgent) pushIngestionRulesToOpAMPServer() error {
	if err := c.doPushIngestionRules(); err != nil {
		c.opampPushPending = true
		return fmt.Errorf("%w: %v", ErrConfigFetchFailure, err)
	}
	c.opampPushPending = false
	return nil
}

func (c *HostAgent) doPushIngestionRules() error {
	if c.AgentID == "" {
		return fmt.Errorf("supervised mode requires an agent id (MW_AGENT_ID)")
	}
	if c.OpAMPServerURL == "" {
		return fmt.Errorf("supervised mode requires the opamp server url (MW_OPAMP_SERVER_URL)")
	}
	base := strings.TrimSuffix(c.OpAMPAPIURL, "/")
	if base == "" {
		var err error
		if base, err = opampServerHTTPBase(c.OpAMPServerURL); err != nil {
			return err
		}
	}

	rules, err := c.fetchIngestionRules(c.DetectConfigType())
	if err != nil {
		return err
	}

	pushURL := fmt.Sprintf("%s/api/v1/agents/%s/config/push", base, c.AgentID)
	// The server answers on the agent's next status report, usually the
	// supervisor's APPLYING (it waits up to 30s), so leave room beyond that.
	// Canceled when the agent stops: the supervisor restarts this process to
	// apply the config, and the push must not hold up that shutdown.
	ctx, cancel := context.WithTimeout(c.requestContext(), 60*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, pushURL, bytes.NewReader(rules))
	if err != nil {
		return fmt.Errorf("failed to create config push request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.APIKey)

	resp, err := c.httpDoFunc(req)
	if err != nil {
		return fmt.Errorf("failed to push config to OpAMP server: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("OpAMP server returned status %d: %s", resp.StatusCode, string(body))
	}
	c.logger.Info("ingestion rules pushed to OpAMP server",
		zap.String("url", pushURL), zap.Int("status", resp.StatusCode))
	return nil
}
