package configupdater

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"go.uber.org/zap"
	yaml "gopkg.in/yaml.v2"
	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
)

const Timestamp string = "timestamp"

type ComponentType int

const (
	Deployment ComponentType = iota
	DaemonSet
	// EventsDeployment is the dedicated event collector deployment that
	// only exists when the agent is installed in HPA mode.
	EventsDeployment
)

func (d ComponentType) String() string {
	switch d {
	case Deployment:
		return "deployment"
	case DaemonSet:
		return "daemonset"
	case EventsDeployment:
		return "events_deployment"
	}
	return "unknown"
}

// KubeAgentOptions takes in various options for KubeAgentUpdater
type KubeAgentOptions func(h *KubeAgent)

// NewKubeAgent returns new agent monitor for Kubernetes with given options.
func NewKubeAgent(cfg BaseConfig, agentVersion string, clientset kubernetes.Interface, logger *zap.Logger) (*KubeAgent, error) {
	var agent KubeAgent
	agent.BaseConfig = cfg
	agent.version = agentVersion
	if logger == nil {
		agent.logger, _ = zap.NewProduction()
	} else {
		agent.logger = logger
	}

	duration, err := time.ParseDuration(cfg.ConfigCheckInterval)
	if err != nil {
		return nil, err
	}
	agent.configCheckDuration = duration

	agent.clientset = clientset

	return &agent, nil
}

// ListenForConfigChanges listens for configuration changes for the
// agent on the Middleware backend and restarts the agent if configuration
// has changed.
func (c *KubeAgent) ListenForConfigChanges(ctx context.Context, errCh chan<- error,
	stopCh <-chan struct{}) error {

	errCh <- c.callRestartStatusAPI(ctx, true)
	ticker := time.NewTicker(c.configCheckDuration)

	for {
		c.logger.Info("checking for config change every",
			zap.String("restartInterval", c.configCheckDuration.String()))
		select {
		case <-stopCh:
			ticker.Stop()
			return nil
		case <-ticker.C:
			err := c.callRestartStatusAPI(ctx, false)

			// Apply config class to cluster only once when the agent starts
			c.applyConfigOnce.Do(func() {
				if applyErr := c.applyConfigClassToCluster(); applyErr != nil {
					c.logger.Error("failed to apply config class", zap.Error(applyErr))
				}
			})
			errCh <- err
		}
	}
}

// callRestartStatusAPI checks if there is an update in the otel-config at Middleware Backend
// For a particular account
func (c *KubeAgent) callRestartStatusAPI(ctx context.Context, first bool) error {

	u, err := url.Parse(c.APIURLForConfigCheck)
	if err != nil {
		return err
	}

	baseURL := u.JoinPath(apiPathForRestart)
	params := url.Values{}
	params.Add("platform", "k8s")
	params.Add("host_id", c.ClusterName)
	params.Add("cluster", c.ClusterName)
	params.Add("agent_version", c.version)
	if c.HPAMode {
		params.Add("hpa_mode", "true")
	}

	// Add Query Parameters to the URL
	baseURL.RawQuery = params.Encode() // Escape Query Parameters
	url := baseURL.String()
	req, err := newAgentAPIRequest(http.MethodGet, url, c.APIKey, nil)
	if err != nil {
		return err
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("failed to call restart api for url %s: %w",
			url, err)
	}

	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("restart api returned non-200 status: %d", resp.StatusCode)
	}

	var apiResponse apiResponseForRestart
	if err := json.NewDecoder(resp.Body).Decode(&apiResponse); err != nil {
		return fmt.Errorf("failed to unmarshal restart api response: %w", err)
	}

	// Each component is refreshed even if an earlier one fails: the backend clears the
	// rollout flags once it has returned them, so a skipped component would wait for the
	// next config change.
	var errs []error
	if apiResponse.Rollout.Daemonset || first {
		errs = append(errs, c.redeploy(ctx, DaemonSet))
	}
	if apiResponse.Rollout.Deployment || first {
		errs = append(errs, c.redeploy(ctx, Deployment))
	}
	// The event collector deployment only exists in HPA mode, where event
	// collection is split out of the cluster agent.
	if c.HPAMode && (apiResponse.Rollout.EventsDeployment || first) {
		errs = append(errs, c.redeploy(ctx, EventsDeployment))
	}
	return errors.Join(errs...)
}

// redeploy writes the latest config of a component to its configmap and restarts it.
func (c *KubeAgent) redeploy(ctx context.Context, componentType ComponentType) error {
	c.logger.Info("redeploying mw-agent component", zap.Stringer("component", componentType))
	if err := c.UpdateConfigMap(ctx, componentType); err != nil {
		return fmt.Errorf("error updating %s config: %w", componentType, err)
	}
	if err := c.restartKubeAgent(ctx, componentType); err != nil {
		return fmt.Errorf("error restarting %s: %w", componentType, err)
	}
	return nil
}

// restartKubeAgent rollout restarts agent's data scraping components
func (c *KubeAgent) restartKubeAgent(ctx context.Context, componentType ComponentType) error {
	return c.rolloutRestart(ctx, componentType)
}

// rolloutRestart reloads the k8s components
// based on component type
func (c *KubeAgent) rolloutRestart(ctx context.Context, componentType ComponentType) error {
	// Get and Update are retried on a conflict: a helm upgrade or a controller can change
	// the object between the two calls, and a failed restart is not asked for again.
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		return c.restartOnce(ctx, componentType)
	})
}

func (c *KubeAgent) restartOnce(ctx context.Context, componentType ComponentType) error {
	timestamp := fmt.Sprintf("%d", metav1.Now().Unix())

	switch componentType {
	case DaemonSet:
		daemonSet, err := c.clientset.AppsV1().DaemonSets(c.AgentNamespaceName).Get(ctx, c.DaemonsetName, metav1.GetOptions{})
		if err != nil {
			return err
		}
		setTemplateLabel(&daemonSet.Spec.Template.ObjectMeta, timestamp)
		_, err = c.clientset.AppsV1().DaemonSets(c.AgentNamespaceName).Update(ctx, daemonSet, metav1.UpdateOptions{})
		return err

	case Deployment, EventsDeployment:
		name := c.DeploymentName
		if componentType == EventsDeployment {
			name = c.EventCollectorName
		}
		deployment, err := c.clientset.AppsV1().Deployments(c.AgentNamespaceName).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		setTemplateLabel(&deployment.Spec.Template.ObjectMeta, timestamp)
		_, err = c.clientset.AppsV1().Deployments(c.AgentNamespaceName).Update(ctx, deployment, metav1.UpdateOptions{})
		return err
	}
	return nil
}

// setTemplateLabel changes the pod template so the controller rolls the pods.
func setTemplateLabel(meta *metav1.ObjectMeta, timestamp string) {
	if meta.Labels == nil {
		meta.Labels = map[string]string{}
	}
	meta.Labels[Timestamp] = timestamp
}

// updateConfigMap gets the latest configmap from Middleware backend and updates the k8s configmap
// based on component type
func (c *KubeAgent) UpdateConfigMap(ctx context.Context, componentType ComponentType) error {
	fmt.Println(c)
	u, err := url.Parse(c.APIURLForConfigCheck)
	if err != nil {
		return err
	}

	baseURL := u.JoinPath(apiPathForYAML)
	params := url.Values{}
	params.Add("platform", "k8s")
	params.Add("component_type", componentType.String())
	params.Add("host_id", c.ClusterName)
	params.Add("cluster", c.ClusterName)
	params.Add("agent_version", c.version)

	if c.BaseConfig.EnableDataDogReceiver {
		params.Add("enable_datadog_receiver", "true")
	}

	if c.BaseConfig.EnableCloudNetworkMonitoring {
		params.Add("enable_cloud_network_monitoring", "true")
	}
	if c.BaseConfig.EnableContinuousProfiling {
		params.Add("enable_continuous_profiling", "true")
	}
	if c.HPAMode {
		params.Add("hpa_mode", "true")
	}

	// Add Query Parameters to the URL
	baseURL.RawQuery = params.Encode() // Escape Query Parameters

	req, err := newAgentAPIRequest(http.MethodGet, baseURL.String(), c.APIKey, nil)
	if err != nil {
		return err
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.logger.Error("failed to call Restart-API", zap.String("url", baseURL.String()), zap.Error(err))
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("get configuration api returned non-200 status: %d", resp.StatusCode)
	}

	// Read response body
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("failed to read response body: %w", err)
	}

	// Unmarshal JSON response into ApiResponse struct
	var apiResponse apiResponseForYAML
	if err := json.Unmarshal(body, &apiResponse); err != nil {
		return fmt.Errorf("failed to unmarshal api response: %w", err)
	}

	// Verify API Response
	if !apiResponse.Status {
		return fmt.Errorf("failure status from api response for ingestion rules: %t",
			apiResponse.Status)
	}

	var apiYAMLConfig map[string]interface{}
	if len(apiResponse.Config.DaemonSet) == 0 && len(apiResponse.Config.Deployment) == 0 &&
		len(apiResponse.Config.EventsDeployment) == 0 {
		return fmt.Errorf("failed to get valid response: no daemonset, deployment or events_deployment config")
	}

	switch componentType {
	case DaemonSet:
		apiYAMLConfig = apiResponse.Config.DaemonSet
	case EventsDeployment:
		apiYAMLConfig = apiResponse.Config.EventsDeployment
	default:
		apiYAMLConfig = apiResponse.Config.Deployment
	}

	if len(apiYAMLConfig) == 0 {
		return fmt.Errorf("empty config returned for component type %s", componentType)
	}

	yamlData, err := yaml.Marshal(apiYAMLConfig)
	if err != nil {
		return fmt.Errorf("failed to marshal api data: %w", err)
	}

	name := c.DeploymentConfigMapName
	switch componentType {
	case DaemonSet:
		name = c.DaemonsetConfigMapName
	case EventsDeployment:
		name = c.EventCollectorConfigMapName
	}
	return c.writeConfigMap(ctx, name, string(yamlData))
}

// writeConfigMap sets the otel-config key of a configmap, creating the configmap if missing.
func (c *KubeAgent) writeConfigMap(ctx context.Context, name, otelConfig string) error {
	configMaps := c.clientset.CoreV1().ConfigMaps(c.AgentNamespaceName)
	configMap, err := configMaps.Get(ctx, name, metav1.GetOptions{})
	if k8serrors.IsNotFound(err) {
		_, err = configMaps.Create(ctx, &v1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Data:       map[string]string{"otel-config": otelConfig},
		}, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("failed to create configmap %s: %w", name, err)
		}
		c.logger.Info("configmap created", zap.String("configmap", name))
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to get configmap %s: %w", name, err)
	}

	// a configmap created with no data has a nil Data map
	if configMap.Data == nil {
		configMap.Data = map[string]string{}
	}
	configMap.Data["otel-config"] = otelConfig
	if _, err := configMaps.Update(ctx, configMap, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("failed to update configmap %s: %w", name, err)
	}
	c.logger.Info("configmap updated", zap.String("configmap", name))
	return nil
}

// applyConfigClassToCluster applies config class to the Kubernetes cluster
func (c *KubeAgent) applyConfigClassToCluster() error {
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
		"hostIds": {c.ClusterName},
	}
	jsonData, err := json.Marshal(reqBody)
	if err != nil {
		return fmt.Errorf("failed to marshal request body: %w", err)
	}

	client := &http.Client{Timeout: 10 * time.Second}
	req, err := newAgentAPIRequest(http.MethodPut, baseURL.String(), c.APIKey, jsonData)
	if err != nil {
		return err
	}

	resp, err := client.Do(req)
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

	c.logger.Info("successfully applied config class to cluster",
		zap.String("group_name", "default"),
		zap.String("cluster_id", c.ClusterName))

	return nil
}
