/*
Copyright 2017 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package app

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	cloudprovider "k8s.io/cloud-provider"
	"k8s.io/cloud-provider-gcp/providers/gce"
	"k8s.io/klog/v2"

	// Register the GCP authorization provider.
	_ "k8s.io/client-go/plugin/pkg/client/auth/gcp"
	_ "k8s.io/client-go/plugin/pkg/client/auth/oidc"

	"k8s.io/ingress-gce/pkg/flags"
	"k8s.io/ingress-gce/pkg/ratelimit"
	"k8s.io/ingress-gce/pkg/utils"
	"k8s.io/ingress-gce/pkg/version"
)

const (
	// Sleep interval to retry cloud client creation.
	cloudClientRetryInterval = 10 * time.Second
	// Optional environment variable specifying the component version for the User-Agent header.
	ingressVersionEnv = "INGRESS_VERSION"
)

// createAndValidateGCEClient creates a GCE cloud provider, configures rate limiting,
// and validates connectivity by listing backend services.
func createAndValidateGCEClient(configReader func() io.Reader, logger klog.Logger) (*gce.Cloud, error) {
	provider, err := cloudprovider.GetCloudProvider("gce", configReader())
	if err != nil {
		return nil, fmt.Errorf("failed to get cloud provider: %w", err)
	}

	cloud := provider.(*gce.Cloud)
	setComputeServicesUserAgent(cloud.ComputeServices(), gceUserAgent())

	// Configure GCE rate limiting
	rl, err := ratelimit.NewGCERateLimiter(flags.F.GCERateLimit.Values(), flags.F.GCEOperationPollInterval, logger)
	if err != nil {
		klog.Fatalf("Error configuring rate limiting: %v", err)
	}
	cloud.SetRateLimiter(rl)

	// If this controller is scheduled on a node without compute/rw
	// it won't be allowed to list backends. We can assume that the
	// user has no need for Ingress in this case. If they grant
	// permissions to the node they will have to restart the controller
	// manually to re-create the client.
	// TODO: why do we bail with success out if there is a permission error???
	if _, err = cloud.ListGlobalBackendServices(); err == nil || utils.IsHTTPErrorCode(err, http.StatusForbidden) {
		return cloud, nil
	}

	return nil, fmt.Errorf("failed to list backend services: %w", err)
}

// NewKubeConfigForProtobuf returns a Kubernetes client config that uses protobufs
// for given the command line settings.
func NewKubeConfigForProtobuf(logger klog.Logger) (*rest.Config, error) {
	config, err := NewKubeConfig(logger)
	if err != nil {
		return nil, err
	}
	addIngressUserAgent(config)
	// Use protobufs for communication with apiserver
	config.ContentType = "application/vnd.kubernetes.protobuf"
	addKubeClientQPSSettings(config, logger)
	return config, nil
}

// NewKubeConfig returns a Kubernetes client config given the command line settings.
func NewKubeConfig(logger klog.Logger) (*rest.Config, error) {
	if flags.F.InCluster {
		logger.V(0).Info("Using in cluster configuration")
		return rest.InClusterConfig()
	}

	logger.V(0).Info("Got APIServerHost and KubeConfig", "APIServerHost", flags.F.APIServerHost, "KubeConfig", flags.F.KubeConfigFile)
	config, err := clientcmd.BuildConfigFromFlags(flags.F.APIServerHost, flags.F.KubeConfigFile)
	if err != nil {
		return nil, err
	}
	addIngressUserAgent(config)
	addKubeClientQPSSettings(config, logger)
	return config, nil
}

// GCEConfString returns the default GCE cluster config file content as a string.
func GCEConfString(logger klog.Logger) (string, error) {
	if flags.F.ConfigFilePath == "" {
		return "", fmt.Errorf("config file path is not specified")
	}

	logger.Info("Reading config from the specified path", "path", flags.F.ConfigFilePath)
	configBytes, err := os.ReadFile(flags.F.ConfigFilePath)
	if err != nil {
		return "", fmt.Errorf("failed to read config file: %v", err)
	}

	configString := string(configBytes)
	logger.V(4).Info("Cloudprovider config file", "config", configString)

	return configString, nil
}

// NewGCEClient returns a client to the GCE environment. This will block until
// a valid configuration file can be read.
func NewGCEClient(logger klog.Logger) *gce.Cloud {
	var configReader func() io.Reader
	if flags.F.ConfigFilePath != "" {
		allConfig, err := GCEConfString(logger)
		if err != nil {
			klog.Fatalf("Error getting default cluster GCE config: %v", err)
		}

		configReader = generateConfigReaderFunc([]byte(allConfig))
	} else {
		logger.V(2).Info("No cloudprovider config file provided, using default values")
		configReader = func() io.Reader { return nil }
	}

	return GCEClientForConfigReader(configReader, logger)
}

// GCEClientForConfigReaderMT returns a client to the GCE environment, retrying
// up to maxAttempts times before returning an error. This prevents workers
// from getting stuck in infinite retry loops in multi-tenant environments.
func GCEClientForConfigReaderMT(configReader func() io.Reader, logger klog.Logger, maxAttempts int) (*gce.Cloud, error) {
	var lastErr error
	for i := 0; i < maxAttempts; i++ {
		cloud, err := createAndValidateGCEClient(configReader, logger)
		if err == nil {
			return cloud, nil
		}
		lastErr = err
		logger.Info("Failed to create GCE client, retrying", "err", err, "attempt", i+1, "maxAttempts", maxAttempts)

		if i < maxAttempts-1 {
			time.Sleep(cloudClientRetryInterval)
		}
	}
	// If we exhausts all attempts, we return the last error encountered. The task will be failed and requeued according to the backoff policy
	return nil, fmt.Errorf("failed to create GCE client after %d attempts: %w", maxAttempts, lastErr)
}

func GCEClientForConfigReader(configReader func() io.Reader, logger klog.Logger) *gce.Cloud {
	// Creating the cloud interface involves resolving the metadata server to get
	// an oauth token. If this fails, the token provider assumes it's not on GCE.
	// No errors are thrown. So we need to keep retrying till it works because
	// we know we're on GCE.
	for {
		cloud, err := createAndValidateGCEClient(configReader, logger)
		if err == nil {
			return cloud
		}
		logger.Info("Failed to create GCE client, retrying", "err", err)
		time.Sleep(cloudClientRetryInterval)
	}
}

type readerFunc func() io.Reader

func generateConfigReaderFunc(config []byte) readerFunc {
	return func() io.Reader {
		return bytes.NewReader(config)
	}
}

// ingressUserAgent returns l7controller/$VERSION ($GOOS/$GOARCH)
func ingressUserAgent() string {
	return fmt.Sprintf("%s/%s (%s/%s)", filepath.Base(os.Args[0]), version.Version, runtime.GOOS, runtime.GOARCH)
}

// gceUserAgent returns the User-Agent string for outgoing GCE Compute API requests.
// When INGRESS_VERSION is set (injected via Downward API from the
// components.gke.io/component-version pod annotation on GKE), it uses
// gke-ingress-gce/<INGRESS_VERSION>; otherwise it falls back to ingress-gce/<version.Version>.
func gceUserAgent() string {
	if v := strings.TrimSpace(os.Getenv(ingressVersionEnv)); v != "" {
		return fmt.Sprintf("gke-ingress-gce/%s", v)
	}
	return fmt.Sprintf("ingress-gce/%s", version.Version)
}

// setComputeServicesUserAgent sets the User-Agent on all underlying GCE Compute API clients.
func setComputeServicesUserAgent(svcs *gce.Services, userAgent string) {
	if svcs == nil {
		return
	}
	if svcs.GA != nil {
		svcs.GA.UserAgent = userAgent
	}
	if svcs.Beta != nil {
		svcs.Beta.UserAgent = userAgent
	}
	if svcs.Alpha != nil {
		svcs.Alpha.UserAgent = userAgent
	}
}

// addIngressUserAgent updates the provided config with IngressUserAgent()
func addIngressUserAgent(config *rest.Config) {
	config.UserAgent = ingressUserAgent()
}

// addKubeClientQPSSettings updates the provided config with the QPS settings
// determined by the KubeClientQPS and KubeClientBurst flags
func addKubeClientQPSSettings(config *rest.Config, logger klog.Logger) {
	if flags.F.KubeClientQPS == 0 {
		logger.Info("Setting Kubernetes Client QPS to default by setting to 0")
	} else {
		logger.Info("Setting Kubernetes Client QPS", "qps", flags.F.KubeClientQPS)
	}

	if flags.F.KubeClientBurst == 0 {
		logger.Info("Setting Kubernetes Client Burst to default by setting to 0")
	} else {
		logger.Info("Setting Kubernetes Client Burst", "burst", flags.F.KubeClientBurst)
	}

	config.QPS = flags.F.KubeClientQPS
	config.Burst = flags.F.KubeClientBurst
}
