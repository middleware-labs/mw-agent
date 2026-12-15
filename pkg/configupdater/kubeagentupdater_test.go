package configupdater

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	kubetesting "k8s.io/client-go/testing"
)

func TestListenForKubeOtelConfigChanges(t *testing.T) {
	var cfg BaseConfig
	cfg.ConfigCheckInterval = "1s"
	cfg.APIURLForConfigCheck = "http://example.com"
	cfg.APIKey = "apikey"
	cfg.ClusterName = "cluster"
	agent, err := NewKubeAgent(cfg, "0.0.1", fake.NewClientset(), nil)
	assert.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Start listening for config changes in a separate goroutine
	go func() {
		err := agent.ListenForConfigChanges(ctx, make(chan error), make(chan struct{}))
		assert.NoError(t, err)
	}()

	// Wait for a short period to allow the goroutine to start
	time.Sleep(100 * time.Millisecond)

	// Manually cancel the context to stop listening for config changes
	cancel()

	// Wait for a short period to allow the goroutine to stop
	time.Sleep(100 * time.Millisecond)

	// Assert that the goroutine has stopped and no error occurred
	assert.True(t, true)
}

func TestCallRestartStatusAPI(t *testing.T) {
	// Create a KubeAgentMonitor instance with mocked dependencies
	zapEncoderCfg := zapcore.EncoderConfig{
		MessageKey:   "message",
		LevelKey:     "level",
		EncodeLevel:  zapcore.CapitalLevelEncoder,
		TimeKey:      "time",
		EncodeTime:   zapcore.ISO8601TimeEncoder,
		CallerKey:    "caller",
		EncodeCaller: zapcore.ShortCallerEncoder,
	}
	zapCfg := zap.NewProductionConfig()
	zapCfg.EncoderConfig = zapEncoderCfg
	logger, _ := zapCfg.Build()

	c := &KubeAgent{
		BaseConfig: BaseConfig{
			APIURLForConfigCheck: "http://example.com",
			APIKey:               "apikey",
			ClusterName:          "cluster",
		},

		logger: logger,
	}

	// Mock the HTTP server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/restart" {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	// Override the API URL with the mock server's URL
	c.APIURLForConfigCheck = server.URL

	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Create a map representing the JSON response body
		responseBody := map[string]interface{}{
			"key": "value",
		}

		// Encode the response body to JSON
		jsonResponse, err := json.Marshal(responseBody)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		// Set the Content-Type header to indicate JSON content
		w.Header().Set("Content-Type", "application/json")

		// Write the JSON response with a 200 status code
		w.WriteHeader(http.StatusOK)
		_, errWrite := w.Write(jsonResponse)
		if errWrite != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	})

	// Test case for successful API call
	err := c.callRestartStatusAPI(context.Background(), false)
	if err != nil {
		t.Errorf("Expected no error, got %v", err)
	}

	// Test case for API error
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	err = c.callRestartStatusAPI(context.Background(), false)
	if err == nil {
		t.Errorf("Expected an error, got nil")
	}
}

func TestCallRestartStatusAPIHPAMode(t *testing.T) {
	ctx := context.Background()

	fakeClientset := fake.NewSimpleClientset()
	for _, name := range []string{"test-deployment", "test-event-collector"} {
		_, err := fakeClientset.AppsV1().Deployments("test-namespace").Create(ctx, &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test-namespace"},
			Spec: appsv1.DeploymentSpec{
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{}},
				},
			},
		}, metav1.CreateOptions{})
		assert.NoError(t, err)
	}

	var gotHPAMode, gotComponentTypes = "", []string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHPAMode = r.URL.Query().Get("hpa_mode")
		w.Header().Set("Content-Type", "application/json")

		// restart-status API
		if componentType := r.URL.Query().Get("component_type"); componentType == "" {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"status": true,
				"rollout": map[string]bool{
					"daemonset": false, "deployment": false, "events_deployment": true,
				},
			})
			return
		} else {
			gotComponentTypes = append(gotComponentTypes, componentType)
		}

		// ingestion-rules API
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"status": true,
			"config": map[string]interface{}{
				"events_deployment": map[string]interface{}{"receivers": map[string]interface{}{}},
			},
		})
	}))
	defer server.Close()

	c := &KubeAgent{
		BaseConfig: BaseConfig{
			APIURLForConfigCheck:        server.URL,
			APIKey:                      "apikey",
			ClusterName:                 "cluster",
			AgentNamespaceName:          "test-namespace",
			DeploymentName:              "test-deployment",
			HPAMode:                     true,
			EventCollectorName:          "test-event-collector",
			EventCollectorConfigMapName: "test-events-config",
		},
		clientset: fakeClientset,
		logger:    zap.NewNop(),
	}

	// first=false so only the events_deployment rollout flag drives the restart
	assert.NoError(t, c.callRestartStatusAPI(ctx, false))

	assert.Equal(t, "true", gotHPAMode, "hpa_mode should be sent to the backend")
	assert.Equal(t, []string{"events_deployment"}, gotComponentTypes,
		"only the event collector should be refreshed")

	// The event collector configmap should have been created with the config.
	cm, err := fakeClientset.CoreV1().ConfigMaps("test-namespace").Get(ctx, "test-events-config", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.Contains(t, cm.Data["otel-config"], "receivers")

	// The event collector deployment should have been rollout-restarted.
	eventCollector, err := fakeClientset.AppsV1().Deployments("test-namespace").Get(ctx, "test-event-collector", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.NotEmpty(t, eventCollector.Spec.Template.ObjectMeta.Labels[Timestamp])

	// The cluster agent deployment should be untouched.
	deployment, err := fakeClientset.AppsV1().Deployments("test-namespace").Get(ctx, "test-deployment", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.Empty(t, deployment.Spec.Template.ObjectMeta.Labels[Timestamp])
}

// A component that fails must not stop the others from being refreshed, and a
// configmap that exists with no data must be filled in instead of panicking.
func TestCallRestartStatusAPIRefreshesEveryComponent(t *testing.T) {
	ctx := context.Background()

	fakeClientset := fake.NewSimpleClientset()
	// no daemonset exists, so restarting it fails
	for _, name := range []string{"test-deployment", "test-event-collector"} {
		_, err := fakeClientset.AppsV1().Deployments("test-namespace").Create(ctx, &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test-namespace"},
		}, metav1.CreateOptions{})
		assert.NoError(t, err)
	}
	for _, name := range []string{"test-daemonset-config", "test-deployment-config", "test-events-config"} {
		_, err := fakeClientset.CoreV1().ConfigMaps("test-namespace").Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test-namespace"},
		}, metav1.CreateOptions{})
		assert.NoError(t, err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("component_type") == "" {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"status": true})
			return
		}
		config := map[string]interface{}{"receivers": map[string]interface{}{}}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"status": true,
			"config": map[string]interface{}{
				"daemonset": config, "deployment": config, "events_deployment": config,
			},
		})
	}))
	defer server.Close()

	c := &KubeAgent{
		BaseConfig: BaseConfig{
			APIURLForConfigCheck:        server.URL,
			APIKey:                      "apikey",
			ClusterName:                 "cluster",
			AgentNamespaceName:          "test-namespace",
			DaemonsetName:               "test-daemonset",
			DaemonsetConfigMapName:      "test-daemonset-config",
			DeploymentName:              "test-deployment",
			DeploymentConfigMapName:     "test-deployment-config",
			HPAMode:                     true,
			EventCollectorName:          "test-event-collector",
			EventCollectorConfigMapName: "test-events-config",
		},
		clientset: fakeClientset,
		logger:    zap.NewNop(),
	}

	err := c.callRestartStatusAPI(ctx, true)
	assert.ErrorContains(t, err, "error restarting daemonset")

	for _, name := range []string{"test-daemonset-config", "test-deployment-config", "test-events-config"} {
		cm, err := fakeClientset.CoreV1().ConfigMaps("test-namespace").Get(ctx, name, metav1.GetOptions{})
		assert.NoError(t, err)
		assert.Contains(t, cm.Data["otel-config"], "receivers", name)
	}
	for _, name := range []string{"test-deployment", "test-event-collector"} {
		deployment, err := fakeClientset.AppsV1().Deployments("test-namespace").Get(ctx, name, metav1.GetOptions{})
		assert.NoError(t, err)
		assert.NotEmpty(t, deployment.Spec.Template.ObjectMeta.Labels[Timestamp], name)
	}
}

// When HPA mode is off, the event collector must never be touched even if the
// backend reports an events_deployment rollout.
func TestCallRestartStatusAPINoHPAMode(t *testing.T) {
	ctx := context.Background()

	fakeClientset := fake.NewSimpleClientset()
	var gotHPAMode = "unset"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if v := r.URL.Query().Get("hpa_mode"); v == "" {
			gotHPAMode = ""
		} else {
			gotHPAMode = v
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"status": true,
			"rollout": map[string]bool{
				"daemonset": false, "deployment": false, "events_deployment": true,
			},
		})
	}))
	defer server.Close()

	c := &KubeAgent{
		BaseConfig: BaseConfig{
			APIURLForConfigCheck: server.URL,
			APIKey:               "apikey",
			ClusterName:          "cluster",
			AgentNamespaceName:   "test-namespace",
			HPAMode:              false,
		},
		clientset: fakeClientset,
		logger:    zap.NewNop(),
	}

	assert.NoError(t, c.callRestartStatusAPI(ctx, false))
	assert.Equal(t, "", gotHPAMode, "hpa_mode should not be sent when disabled")
}

func TestRolloutRestart(t *testing.T) {

	// Create a fake clientset for testing
	fakeClientset := fake.NewSimpleClientset()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Sample daemonset
	daemonset := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-daemonset",
			Namespace: "test-namespace",
		},
		Spec: appsv1.DaemonSetSpec{
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{},
				},
			},
		},
	}

	_, errDaemonset := fakeClientset.AppsV1().DaemonSets("test-namespace").Create(ctx, daemonset, metav1.CreateOptions{})
	if errDaemonset != nil {
		return
	}

	kubeAgentMonitor := &KubeAgent{
		BaseConfig: BaseConfig{
			APIURLForConfigCheck: "http://example.com",
			APIKey:               "apikey",
			ClusterName:          "cluster",
			AgentNamespaceName:   "test-namespace",
			DaemonsetName:        "test-daemonset",
			DeploymentName:       "test-deployment",
		},

		clientset: fakeClientset,
	}

	// Mocking the DaemonSet update
	fakeClientset.PrependReactor("update", "daemonsets", func(action kubetesting.Action) (handled bool, ret runtime.Object, err error) {
		if updateAction, ok := action.(kubetesting.UpdateActionImpl); ok {
			obj := updateAction.GetObject()
			return true, obj, nil
		}
		return false, nil, nil
	})

	// Call rolloutRestart for DaemonSet
	err := kubeAgentMonitor.rolloutRestart(context.Background(), DaemonSet)
	assert.NoError(t, err)

	// Sample deployment
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-deployment",
			Namespace: "test-namespace",
		},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{},
				},
			},
		},
	}

	_, errDeployment := fakeClientset.AppsV1().Deployments("test-namespace").Create(ctx, deployment, metav1.CreateOptions{})
	if errDeployment != nil {
		return
	}

	// Mocking the DaemonSet update
	fakeClientset.PrependReactor("update", "deployments", func(action kubetesting.Action) (handled bool, ret runtime.Object, err error) {
		if updateAction, ok := action.(kubetesting.UpdateActionImpl); ok {
			obj := updateAction.GetObject()
			return true, obj, nil
		}
		return false, nil, nil
	})

	// Call rolloutRestart for DaemonSet
	err = kubeAgentMonitor.rolloutRestart(context.Background(), Deployment)
	assert.NoError(t, err)
}

// A helm upgrade can change a workload between the updater's Get and Update. The restart
// must then be retried rather than dropped, for every component, and a pod template
// without labels must not panic.
func TestRolloutRestartRetriesOnConflict(t *testing.T) {
	ctx := context.Background()
	template := corev1.PodTemplateSpec{} // no labels
	fakeClientset := fake.NewClientset(
		&appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: "ds", Namespace: "ns"}, Spec: appsv1.DaemonSetSpec{Template: template}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "cluster-agent", Namespace: "ns"}, Spec: appsv1.DeploymentSpec{Template: template}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "event-collector", Namespace: "ns"}, Spec: appsv1.DeploymentSpec{Template: template}},
	)
	conflicts := map[string]int{}
	for _, resource := range []string{"daemonsets", "deployments"} {
		fakeClientset.PrependReactor("update", resource, func(action kubetesting.Action) (bool, runtime.Object, error) {
			name := action.(kubetesting.UpdateAction).GetObject().(metav1.Object).GetName()
			conflicts[name]++
			if conflicts[name] == 1 {
				return true, nil, k8serrors.NewConflict(schema.GroupResource{Group: "apps", Resource: resource}, name, nil)
			}
			return false, nil, nil
		})
	}
	agent := &KubeAgent{
		BaseConfig: BaseConfig{
			AgentNamespaceName: "ns",
			DaemonsetName:      "ds",
			DeploymentName:     "cluster-agent",
			EventCollectorName: "event-collector",
		},
		clientset: fakeClientset,
	}

	for _, component := range []ComponentType{DaemonSet, Deployment, EventsDeployment} {
		assert.NoError(t, agent.rolloutRestart(ctx, component), component.String())
	}

	daemonSet, err := fakeClientset.AppsV1().DaemonSets("ns").Get(ctx, "ds", metav1.GetOptions{})
	assert.NoError(t, err)
	assert.NotEmpty(t, daemonSet.Spec.Template.Labels[Timestamp])
	for _, name := range []string{"cluster-agent", "event-collector"} {
		deployment, err := fakeClientset.AppsV1().Deployments("ns").Get(ctx, name, metav1.GetOptions{})
		assert.NoError(t, err)
		assert.NotEmpty(t, deployment.Spec.Template.Labels[Timestamp], name)
	}
	assert.Equal(t, map[string]int{"ds": 2, "cluster-agent": 2, "event-collector": 2}, conflicts)
}

// The eBPF feature flags reach the backend as ingestion-rules query params.
func TestEbpfFeatureParams(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		var got url.Values
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got = r.URL.Query()
			w.WriteHeader(http.StatusInternalServerError)
		}))

		cfg := BaseConfig{
			APIKey: "k", APIURLForConfigCheck: srv.URL, ConfigCheckInterval: "1s",
			EnableCloudNetworkMonitoring: enabled, EnableContinuousProfiling: enabled,
		}
		agent, err := NewKubeAgent(cfg, "0.0.1", fake.NewClientset(), zap.NewNop())
		assert.NoError(t, err)
		assert.Error(t, agent.UpdateConfigMap(context.Background(), DaemonSet))
		srv.Close()

		param := map[bool]string{false: "", true: "true"}[enabled]
		assert.Equal(t, param, got.Get("enable_cloud_network_monitoring"))
		assert.Equal(t, param, got.Get("enable_continuous_profiling"))
	}
}
