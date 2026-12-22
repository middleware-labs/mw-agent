package configupdater

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
	"k8s.io/client-go/kubernetes"
)

// Otel config components
const (
	Receivers              = "receivers"
	AWSECSContainerMetrics = "awsecscontainermetrics"
	Service                = "service"
	Pipelines              = "pipelines"
	Metrics                = "metrics"
)

var (
	ErrInvalidTarget = fmt.Errorf("invalid target")
)

// InfraPlatform defines the agent's infrastructure platform
type InfraPlatform uint16

var (
	// InfraPlatformInstance is for bare metal or VM platform
	InfraPlatformInstance InfraPlatform = 0
	// InfraPlatformKubernetes is for Kubernetes platform
	InfraPlatformKubernetes InfraPlatform = 1
	// InfraPlatformECSEC2 is for AWS ECS EC2 platform
	InfraPlatformECSEC2 InfraPlatform = 2
	// InfraPlatformECSFargate is for AWS ECS Fargate platform
	InfraPlatformECSFargate InfraPlatform = 3
	// InfraPlatformCycleIO is for Cycle.io platform
	InfraPlatformCycleIO InfraPlatform = 4
	// InfraPlatformEC2 is for AWS EC2 platform
	InfraPlatformEC2 InfraPlatform = 5
)

func (p InfraPlatform) String() string {
	switch p {
	case InfraPlatformInstance:
		return "instance"
	case InfraPlatformKubernetes:
		return "kubernetes"
	case InfraPlatformECSEC2:
		return "ecsec2"
	case InfraPlatformECSFargate:
		return "ecsfargate"
	case InfraPlatformCycleIO:
		return "cycleio"
	case InfraPlatformEC2:
		return "ec2"
	}
	return "unknown"
}

type configType struct {
	Docker           map[string]interface{} `json:"docker"`
	NoDocker         map[string]interface{} `json:"nodocker"`
	Deployment       map[string]interface{} `json:"deployment"`
	DaemonSet        map[string]interface{} `json:"daemonset"`
	EventsDeployment map[string]interface{} `json:"events_deployment"`
}

var (
	apiPathForYAML         = "api/v1/agent/ingestion-rules"
	apiPathForRestart      = "api/v1/agent/restart-status"
	apiPathForConfigGroups = "api/v1/agent/public/setting/config-groups" // Apply config class to cluster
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

type apiResponseForYAML struct {
	Status  bool       `json:"status"`
	Config  configType `json:"config"`
	Message string     `json:"message"`
}

type rollout struct {
	Deployment bool `json:"deployment"`
	Daemonset  bool `json:"daemonset"`
	// EventsDeployment is only sent by the backend when the updater
	// queries with hpa_mode=true, where event collection runs in a
	// dedicated deployment separate from the cluster agent.
	EventsDeployment bool `json:"events_deployment"`
}

type apiResponseForRestart struct {
	Status  bool    `json:"status"`
	Restart bool    `json:"restart"`
	Rollout rollout `json:"rollout"`
	Message string  `json:"message"`
}

type Client struct {
	APIURLForConfigCheck string
	APIKey               string
	Target               string
	InfraPlatform        InfraPlatform
}

type AgentFeatures struct {
	MetricCollection    bool
	LogCollection       bool
	SyntheticMonitoring bool
}

// String() implements stringer interface for BaseConfig
func (c BaseConfig) String() string {
	var s string
	s += "api-key: ***, "
	s += fmt.Sprintf("target: %s, ", c.Target)
	s += fmt.Sprintf("enable-synthetic-monitoring: %t, ", c.EnableSyntheticMonitoring)
	s += fmt.Sprintf("config-check-interval: %s, ", c.ConfigCheckInterval)
	s += fmt.Sprintf("api-url-for-config-check: %s, ", c.APIURLForConfigCheck)
	s += fmt.Sprintf("daemonset-name: %s, ", c.DaemonsetName)
	s += fmt.Sprintf("daemonset-configmap-name: %s, ", c.DaemonsetConfigMapName)
	s += fmt.Sprintf("deployment-name: %s, ", c.DeploymentName)
	s += fmt.Sprintf("deployment-configmap-name: %s, ", c.DeploymentConfigMapName)
	s += fmt.Sprintf("hpa-mode: %t, ", c.HPAMode)
	if c.HPAMode {
		s += fmt.Sprintf("event-collector-name: %s, ", c.EventCollectorName)
		s += fmt.Sprintf("event-collector-configmap-name: %s, ", c.EventCollectorConfigMapName)
	}
	return s
}

type BaseConfig struct {
	APIKey                       string
	Target                       string
	EnableSyntheticMonitoring    bool
	ConfigCheckInterval          string
	APIURLForConfigCheck         string
	AgentNamespaceName           string
	DaemonsetName                string
	DaemonsetConfigMapName       string
	DeploymentName               string
	DeploymentConfigMapName      string
	ClusterName                  string
	EnableDataDogReceiver        bool
	EnableCloudNetworkMonitoring bool
	EnableContinuousProfiling    bool
	// HPAMode indicates that the agent components are split between the
	// cluster agent and a dedicated event collector deployment.
	HPAMode bool
	// EventCollectorName and EventCollectorConfigMapName are only used
	// when HPAMode is enabled.
	EventCollectorName          string
	EventCollectorConfigMapName string
}

// KubeConfig stores configuration for all the host agent
type KubeAgent struct {
	BaseConfig
	clientset           kubernetes.Interface
	configCheckDuration time.Duration
	logger              *zap.Logger
	version             string
	applyConfigOnce     sync.Once
}

func GetAPIURLForConfigCheck(target string) (string, error) {

	// There should at least be two "." in the URL
	parts := strings.Split(target, ".")
	if len(parts) < 3 {
		return "", ErrInvalidTarget
	}

	return strings.TrimSuffix(target, "/"), nil
}

// GetAPIURLForSyntheticMonitoring constructs the WebSocket URL for synthetic monitoring
func GetAPIURLForSyntheticMonitoring(target string) (string, error) {
	// Parse the URL
	parsedURL, err := url.Parse(target)
	if err != nil {
		return "", err
	}

	// Check if the host part of the URL contains more than one '.'
	hostParts := strings.Split(parsedURL.Hostname(), ".")
	if len(hostParts) < 3 {
		return "", ErrInvalidTarget
	}

	// Ensure no trailing slash in the path
	trimmedURL := strings.TrimSuffix(parsedURL.Host, "/")

	// Build the WebSocket URL
	webSocketURL := "wss://" + trimmedURL + "/plsrws/v2"
	return webSocketURL, nil
}
