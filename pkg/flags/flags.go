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

package flags

import (
	goflag "flag"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	flag "github.com/spf13/pflag"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/component-base/config"
	leaderelectionconfig "k8s.io/component-base/config/options"
	"k8s.io/ingress-gce/pkg/validation"
	"k8s.io/klog/v2"
)

const (
	// DefaultClusterUID is the uid to use for clusters resources created by an
	// L7 controller created without specifying the --cluster-uid flag.
	DefaultClusterUID = ""
	// DefaultNodePortRange is the list of ports or port ranges used by kubernetes for
	// allocating NodePort services.
	DefaultNodePortRange = "30000-32767"

	// DefaultLeaseDuration is a 15 second lease duration.
	DefaultLeaseDuration = 15 * time.Second
	// DefaultRenewDeadline is a 10 second renewal deadline.
	DefaultRenewDeadline = 10 * time.Second
	// DefaultRetryPeriod is a 2 second retry period.
	DefaultRetryPeriod = 2 * time.Second

	// DefaultLockObjectNamespace is the namespace which owns the lock object.
	DefaultLockObjectNamespace string = "kube-system"

	// DefaultLockObjectName is the object name of the lock object.
	DefaultLockObjectName = "ingress-gce-lock"
)

// F are global flags for the controller.
var F = struct {
	APIServerHost                        string
	ClusterName                          string
	ConfigFilePath                       string
	DefaultSvc                           string
	DefaultSvcHealthCheckPath            string
	DefaultSvcPortName                   string
	GCEOperationPollInterval             time.Duration
	GCERateLimit                         RateLimitSpecs
	GCERateLimitScale                    float64
	GKEClusterName                       string
	GKEClusterHash                       string
	GKEClusterType                       string
	HealthCheckPath                      string
	HealthzPort                          int
	THCPort                              int
	InCluster                            bool
	IngressClass                         string
	KubeConfigFile                       string
	NegGCPeriod                          time.Duration
	NegEndpointSyncBatchPeriod           time.Duration
	NumNegGCWorkers                      int
	NodePortRanges                       PortRanges
	ResyncPeriod                         time.Duration
	ResyncPeriodJitterFactor             float64
	L4ResyncSpreadFactor                 float64
	L4NetLBProvisionDeadline             time.Duration
	NumL4Workers                         int
	NumL4NetLBWorkers                    int
	NumIngressWorkers                    int
	RunIngressController                 bool
	RunL4Controller                      bool
	RunL4NetLBController                 bool
	RunL4StandaloneNEGController         bool
	EnableL4StandaloneNEGs               bool
	EnableL4CustomStandaloneNEGNames     bool
	EnableL4StandaloneNEGPreprovisioning bool
	EnableIGController                   bool
	Version                              bool
	WatchNamespace                       string
	LeaderElection                       LeaderElectionConfiguration
	MetricsExportInterval                time.Duration
	NegMetricsExportInterval             time.Duration
	KubeClientQPS                        float32
	KubeClientBurst                      int
	ReadOnlyMode                         bool

	// Feature flags should be named Enablexxx.
	EnableNonGCPMode                            bool
	EnableReadinessReflector                    bool
	EnableV2FrontendNamer                       bool
	FinalizerAdd                                bool // Should have been named Enablexxx.
	FinalizerRemove                             bool // Should have been named Enablexxx.
	EnablePSC                                   bool
	EnableTrafficScaling                        bool
	EnableRecalculateUHCOnBCRemoval             bool
	EnableTransparentHealthChecks               bool
	EnableUpdateCustomHealthCheckDescription    bool
	EnablePinhole                               bool
	EnableL4ILBDualStack                        bool
	EnableL4NetLBDualStack                      bool
	EnableNEGController                         bool
	EnableNEGBinding                            bool
	EnableL4NEG                                 bool
	EnableL4NetLBNEG                            bool
	EnableL4NetLBNEGDefault                     bool
	GateNEGByLock                               bool
	GateL4ByLock                                bool
	EnableMultipleIGs                           bool
	EnableL4StrongSessionAffinity               bool
	EnableNEGLabelPropagation                   bool
	EnableMultiNetworking                       bool
	MaxIGSize                                   int
	EnableDegradedMode                          bool
	EnableDegradedModeMetrics                   bool
	EnableDualStackNEG                          bool
	EnableFirewallCR                            bool
	DisableFWEnforcement                        bool
	DisableL4LBFirewall                         bool
	EnableIngressRegionalExternal               bool
	EnableIngressGlobalExternal                 bool
	OverrideComputeAPIEndpoint                  string
	EnableIGMultiSubnetCluster                  bool
	EnableMultiSubnetCluster                    bool
	EnableMultiSubnetClusterPhase1              bool
	NodeTopologyCRName                          string
	EnableWeightedL4ILB                         bool
	EnableWeightedL4NetLB                       bool
	EnableDiscretePortForwarding                bool
	EnableMultiProjectMode                      bool
	EnableL4ILBZonalAffinity                    bool
	ProviderConfigNameLabelKey                  string
	EnableL4ILBMixedProtocol                    bool
	EnableL4NetLBMixedProtocol                  bool
	EnableL3ForwardingRuleForNetLBMixedProtocol bool
	EnableL4DenyFirewall                        bool
	EnableL4DenyFirewallRollbackCleanup         bool
	EnableIPV6OnlyNEG                           bool
	MultiProjectOwnerLabelKey                   string
	OverrideHealthCheckSourceCIDRs              string
	OverrideL4ILBHealthCheckSourceCIDRs         string
	OverrideL4NetLBHealthCheckSourceCIDRs       string
	ManageL4LBLogging                           bool
	EnableNEGsForIngress                        bool
	L4ILBLegacyHeadStartTime                    time.Duration
	EnableIPv6NodeNEGEndpoints                  bool
	EnableL4NEGDetachCancel                     bool
	EnableNEGPreprovisioning                    bool
	EnablePSCReconcileConnections               bool
	EnableL4NEGLocalIncludeDrainNodes           bool
	// EnableL4DenyFirewallExplicitlySet will be set to true if the argument was explicitly set by the user.
	EnableL4DenyFirewallExplicitlySet bool
	EnableL4NetLBRBSByDefault         bool
	EnableBYOIPv6                     bool
	EnablePSCIPv6FRSupport            bool
	EnableL4ILBOrchestrationInfo      bool
	// ===============================
	// DEPRECATED FLAGS
	// ===============================
	// DEPRECATED: ASM ConfigMap based config is no longer used and will be removed in a future release.
	DeprecatedEnableASMConfigMapBasedConfig    bool
	DeprecatedASMConfigMapBasedConfigCMName    string
	DeprecatedASMConfigMapBasedConfigNamespace string
	// DEPRECATED: DeprecatedEnableDeleteUnusedFrontends is on by default and will be removed in a future release.
	DeprecatedEnableDeleteUnusedFrontends bool
	// DEPRECATED: DeprecatedEnableFrontendConfig is on by default and will be removed in a future release.
	DeprecatedEnableFrontendConfig bool
}{
	GCERateLimitScale: 1.0,
}

type LeaderElectionConfiguration struct {
	config.LeaderElectionConfiguration

	// LockObjectNamespace defines the namespace of the lock object
	LockObjectNamespace string
	// LockObjectName defines the lock object name
	LockObjectName string
}

func defaultLeaderElectionConfiguration() LeaderElectionConfiguration {
	return LeaderElectionConfiguration{
		LeaderElectionConfiguration: config.LeaderElectionConfiguration{
			LeaderElect:   true,
			LeaseDuration: metav1.Duration{Duration: DefaultLeaseDuration},
			RenewDeadline: metav1.Duration{Duration: DefaultRenewDeadline},
			RetryPeriod:   metav1.Duration{Duration: DefaultRetryPeriod},
		},

		LockObjectNamespace: DefaultLockObjectNamespace,
		LockObjectName:      DefaultLockObjectName,
	}
}

func init() {
	F.NodePortRanges.ports = []string{DefaultNodePortRange}
	F.GCERateLimit.specs = []string{"alpha.Operations.Get,qps,10,10", "beta.Operations.Get,qps,10,10", "ga.Operations.Get,qps,10,10"}
	F.LeaderElection = defaultLeaderElectionConfiguration()
}

// Register flags with the command line parser.
func Register() {
	flag.CommandLine.AddGoFlagSet(goflag.CommandLine)

	flag.StringVar(&F.APIServerHost, "apiserver-host", "",
		`The address of the Kubernetes Apiserver to connect to in the format of
protocol://address:port, e.g., http://localhost:8080. If not specified, the
assumption is that the binary runs inside a Kubernetes cluster and local
discovery is attempted.`)
	flag.StringVar(&F.ClusterName, "cluster-uid", DefaultClusterUID,
		`Optional, used to tag cluster wide, shared loadbalancer resources such
as instance groups. Use this flag if you'd like to continue using the same
resources across a pod restart. Note that this does not need to  match the name
of you Kubernetes cluster, it's just an arbitrary name used to tag/lookup cloud
resources.`)
	flag.StringVar(&F.ConfigFilePath, "config-file-path", "",
		`Path to a file containing the gce config. If left unspecified this
controller only works with default zones.`)
	flag.StringVar(&F.DefaultSvcHealthCheckPath, "default-backend-health-check-path", "/healthz",
		`Path used to health-check the default backend service. This path must serve a 200 page.
Flags default-backend-service and default-backend-service-port should never be empty - default
values will be used if not specified.`)
	flag.StringVar(&F.DefaultSvc, "default-backend-service", "kube-system/default-http-backend",
		`Service used to serve a 404 page for the default backend. Takes the
form namespace/name.`)
	flag.StringVar(&F.DefaultSvcPortName, "default-backend-service-port", "http",
		`Specify the default service's port used to serve a 404 page for the default backend. Takes
only the port's name - not its number.`)
	flag.BoolVar(&F.DeprecatedEnableFrontendConfig, "enable-frontend-config", true,
		`DEPCREATED: Optional, whether or not to enable FrontendConfig.`)
	flag.Var(&F.GCERateLimit, "gce-ratelimit",
		`Optional, can be used to rate limit certain GCE API calls. Example usage:
--gce-ratelimit=ga.Addresses.Get,qps,1.5,5
(limit ga.Addresses.Get to maximum of 1.5 qps with a burst of 5).
Use the flag more than once to rate limit more than one call. If you do not
specify this flag, the default is to rate limit Operations.Get for all versions.
If you do specify this flag one or more times, this default will be overwritten.
If you want to still use the default, simply specify it along with your other
values.
Also dynamic throttling strategy is supported in this flag. Example usage:
--gce-ratelimit=ga.NetworkEndpointGroups.ListNetworkEndpoints,strategy,dynamic,10ms,5s,5,2,5,5s,30s
(use dynamic throttling strategy for ga.NetworkEndpointGroups.ListNetworkEndpoints
with the following parameters:
minimum delay = 10ms
maximum delay = 5s
number of quota errors before increasing the delay = 5
number of requests without quota errors before decreasing the delay = 2
number of requests without quota errors before resetting the delay = 5
the amount of time without any requests before decreasing the delay = 5s
the amount of time without any requests before resetting the delay = 30s
Dynamic throttling can be combined with QPS rate limiter for one API, in that
case dynamic throttling is used first, and then the QPS rate limiter introduces
additional delay if needed.`)
	flag.Float64Var(&F.GCERateLimitScale, "gce-ratelimit-scale", 1.0,
		`Optional, scales rate limit options by a constant factor.
1.0 is no multiplier. 5.0 means increase all rate and capacity by 5x.`)
	flag.DurationVar(&F.GCEOperationPollInterval, "gce-operation-poll-interval", time.Second,
		`Minimum time between polling requests to GCE for checking the status of an operation.`)
	flag.StringVar(&F.HealthCheckPath, "health-check-path", "/",
		`Path used to health-check a backend service. All Services must serve a
200 page on this path. Currently this is only configurable globally.`)
	flag.IntVar(&F.HealthzPort, "healthz-port", 8081,
		`Port to run healthz server. Must match the health check port in yaml.`)
	flag.BoolVar(&F.InCluster, "running-in-cluster", true,
		`Optional, if this controller is running in a kubernetes cluster, use
the pod secrets for creating a Kubernetes client.`)
	flag.StringVar(&F.KubeConfigFile, "kubeconfig", "",
		`Path to kubeconfig file with authorization and master location information.`)
	flag.DurationVar(&F.ResyncPeriod, "sync-period", 10*time.Minute,
		`Relist and confirm cloud resources this often.`)
	flag.Float64Var(&F.ResyncPeriodJitterFactor, "sync-period-jitter-factor", 0,
		`Maximum fractional random jitter added to --sync-period. The effective period
is drawn once at startup from [sync-period, (1+f)*sync-period), to de-synchronize
resyncs across controller instances. Must be in [0, 1]; 0 disables jitter.`)
	flag.Float64Var(&F.L4ResyncSpreadFactor, "l4-resync-spread-factor", 0,
		`Fraction of the (jittered) --sync-period over which the L4 ILB and NetLB
controllers spread the periodic re-reconciliation of their LoadBalancer
Services. Each Service gets a stable pseudo-random offset within that window,
so it is still re-reconciled once per resync period, but the Services of one
controller are no longer all re-reconciled on the same tick, and the periodic
cloud API load of many controller instances is uniform in time even when their
resync ticks are aligned. 0 (default) keeps re-enqueueing all Services
immediately on each resync; 1 spreads them over the whole period. Must be in
[0, 1].`)
	flag.DurationVar(&F.L4NetLBProvisionDeadline, "l4-netlb-provision-deadline", 20*time.Minute,
		`Deadline latency for L4 NetLB provisioning.`)
	flag.IntVar(&F.NumL4Workers, "num-l4-workers", 5,
		`Number of parallel L4 Internal Load Balancer Service worker goroutines.`)
	flag.IntVar(&F.NumL4NetLBWorkers, "num-l4-net-workers", 5,
		`Number of parallel L4 External Load Balancer Service worker goroutines.`)
	flag.IntVar(&F.NumIngressWorkers, "num-ingress-workers", 1,
		`Number of Ingress sync-queue worker goroutines.`)
	flag.StringVar(&F.WatchNamespace, "watch-namespace", v1.NamespaceAll,
		`Namespace to watch for Ingress/Services/Endpoints.`)
	flag.BoolVar(&F.Version, "version", false,
		`Print the version of the controller and exit`)
	flag.StringVar(&F.IngressClass, "ingress-class", "",
		`If set, overrides what ingress classes are managed by the controller.`)
	flag.Var(&F.NodePortRanges, "node-port-ranges", `Node port/port-ranges whitelisted for the
L7 load balancing. CSV values accepted. Example: -node-port-ranges=80,8080,400-500`)

	leaderelectionconfig.BindLeaderElectionFlags(&F.LeaderElection.LeaderElectionConfiguration, flag.CommandLine)
	flag.StringVar(&F.LeaderElection.LockObjectNamespace, "lock-object-namespace", F.LeaderElection.LockObjectNamespace, "Define the namespace of the lock object.")
	flag.StringVar(&F.LeaderElection.LockObjectName, "lock-object-name", F.LeaderElection.LockObjectName, "Define the name of the lock object.")
	flag.DurationVar(&F.NegGCPeriod, "neg-gc-period", 120*time.Second,
		`Relist and garbage collect NEGs this often.`)
	flag.DurationVar(&F.NegEndpointSyncBatchPeriod, "neg-endpoint-sync-batch-period", 0,
		`Delay between the first EndpointSlice update for a Service and the NEG sync it triggers. Updates for the same Service that arrive within the delay are coalesced into that sync. The default of 0 syncs without delay.`)
	flag.IntVar(&F.NumNegGCWorkers, "num-neg-gc-workers", 10, "Number of goroutines created by NEG garbage collector. This value controls the maximum number of concurrent calls made to the GCE NEG Delete API.")
	flag.BoolVar(&F.EnableReadinessReflector, "enable-readiness-reflector", true, "Enable NEG Readiness Reflector")
	flag.BoolVar(&F.FinalizerAdd, "enable-finalizer-add",
		F.FinalizerAdd, "Enable adding Finalizer to Ingress.")
	flag.BoolVar(&F.FinalizerRemove, "enable-finalizer-remove",
		F.FinalizerRemove, "Enable removing Finalizer from Ingress.")
	flag.BoolVar(&F.DeprecatedEnableASMConfigMapBasedConfig, "enable-asm-config-map-config", false, "DEPRECATED: Enable ASMConfigMapBasedConfig")
	flag.StringVar(&F.DeprecatedASMConfigMapBasedConfigNamespace, "asm-configmap-based-config-namespace", "kube-system", "DEPRECATED: ASM Configmap based config: configmap namespace")
	flag.StringVar(&F.DeprecatedASMConfigMapBasedConfigCMName, "asm-configmap-based-config-cmname", "ingress-controller-asm-cm-config", "DEPRECATED: ASM Configmap based config: configmap name")
	flag.BoolVar(&F.EnableNonGCPMode, "enable-non-gcp-mode", false, "Set to true when running on a non-GCP cluster.")
	flag.BoolVar(&F.DeprecatedEnableDeleteUnusedFrontends, "enable-delete-unused-frontends", true, "DEPRECATED: Enable deleting unused gce frontend resources.")
	flag.BoolVar(&F.EnableV2FrontendNamer, "enable-v2-frontend-namer", false, "Enable v2 ingress frontend naming policy.")
	flag.BoolVar(&F.RunIngressController, "run-ingress-controller", true, `Optional, if enabled then the ingress controller will be run.`)
	flag.BoolVar(&F.RunL4Controller, "run-l4-controller", false, `Optional, whether or not to run L4 Service Controller as part of glbc. If set to true, services of Type:LoadBalancer with Internal annotation will be processed by this controller.`)
	flag.BoolVar(&F.RunL4NetLBController, "run-l4-netlb-controller", false, `Optional, if enabled then the L4NetLbController will be run.`)
	flag.BoolVar(&F.RunL4StandaloneNEGController, "run-l4-standalone-neg-controller", false, `Optional, if enabled then the Standalone NEG L4 LB controller will be run.`)
	flag.BoolVar(&F.EnableL4StandaloneNEGs, "enable-l4-standalone-negs", false, `Optional, if enabled the NEG controller will process standalone NEGs for services using the StandalonePassthroughNegLoadBalancerClass.`)
	flag.BoolVar(&F.EnableL4CustomStandaloneNEGNames, "enable-l4-custom-standalone-neg-names", false, `Optional, if enabled services using the StandalonePassthroughNegLoadBalancerClass may set the networking.gke.io/standalone-passthrough-lb-neg-name annotation to choose their GCE_VM_IP NEG name.`)
	flag.BoolVar(&F.EnableL4StandaloneNEGPreprovisioning, "enable-l4-standalone-neg-preprovisioning", false, `Optional, if enabled services using the StandalonePassthroughNegLoadBalancerClass may set the networking.gke.io/standalone-passthrough-lb-neg-zones annotation to pre-provision GCE_VM_IP NEGs in specified zones.`)
	flag.BoolVar(&F.EnableNEGController, "enable-neg-controller", true, `Optional, if enabled then the NEG controller will be run.`)
	flag.BoolVar(&F.EnableNEGBinding, "enable-neg-binding", false, `Optional, if enabled then NEG controller will process NEGBinding CRs.`)
	flag.BoolVar(&F.EnableL4NEG, "enable-l4-neg", false, `Optional, if enabled then the NEG controller will process L4 NEGs.`)
	flag.BoolVar(&F.EnableL4NetLBNEG, "enable-l4-netlb-neg", false, `Optional, if enabled then the NetLB controller can create L4 NetLB services with NEG backends.`)
	flag.BoolVar(&F.EnableL4NetLBNEGDefault, "enable-l4-netlb-neg-default", false, `Optional, if enabled then newly created L4 NetLB services will use NEG backends. Has effect only if '--enable-l4-netlb-neg' is set to true.`)
	flag.BoolVar(&F.GateNEGByLock, "gate-neg-by-lock", false, "If enabled then the NEG controller will be run via leader election with NEG resource lock")
	flag.BoolVar(&F.GateL4ByLock, "gate-l4-by-lock", true, "If enabled then the L4 controllers will be run via leader election with L4 resource lock")
	flag.BoolVar(&F.EnableIGController, "enable-ig-controller", true, `Optional, if enabled then the IG controller will be run.`)
	flag.BoolVar(&F.EnablePSC, "enable-psc", false, "Enable PSC controller")
	flag.StringVar(&F.GKEClusterName, "gke-cluster-name", "", "The name of the GKE cluster this Ingress Controller will be interacting with")
	flag.StringVar(&F.GKEClusterHash, "gke-cluster-hash", "", "The cluster hash of the GKE cluster this Ingress Controller will be interacting with")
	flag.StringVar(&F.GKEClusterType, "gke-cluster-type", "ZONAL", "The cluster type of the GKE cluster this Ingress Controller will be interacting with")
	flag.BoolVar(&F.EnableTrafficScaling, "enable-traffic-scaling", false, "Enable support for Service {max-rate-per-endpoint, capacity-scaler}")
	flag.BoolVar(&F.EnableTransparentHealthChecks, "enable-transparent-health-checks", false, "Enable Transparent Health Checks.")
	flag.BoolVar(&F.EnableUpdateCustomHealthCheckDescription, "enable-update-hc-description", false, "Update health check Description when it is customized with BackendConfig CRD.")
	flag.BoolVar(&F.EnableRecalculateUHCOnBCRemoval, "enable-recalculate-uhc-on-backendconfig-removal", false, "Recalculate health check parameters when BackendConfig is removed from service. This flag cannot be used without --enable-update-hc-description.")
	flag.IntVar(&F.THCPort, "transparent-health-checks-port", 7877, "The port for Transparent Health Checks. It must be aligned with Transparent Health Check controller server. This flag only works when --enable-transparent-health-checks is enabled.")
	flag.BoolVar(&F.EnablePinhole, "enable-pinhole", true, "Enable Pinhole firewall feature")
	flag.BoolVar(&F.EnableL4ILBDualStack, "enable-l4ilb-dual-stack", true, "Enable Dual-Stack handling for L4 Internal Load Balancers")
	flag.BoolVar(&F.EnableL4NetLBDualStack, "enable-l4netlb-dual-stack", true, "Enable Dual-Stack handling for L4 External Load Balancers")
	// StrongSessionAffinity is a restricted feature that is enabled on
	// allow-listed projects only. If you need access to this feature for your
	// External L4 Load Balancer, please contact Google Cloud support team.
	flag.BoolVar(&F.EnableL4StrongSessionAffinity, "enable-l4lb-strong-sa", false, "Enable Strong Session Affinity for L4 External Load Balancers. The feature is restricted for allow-listed clusters only.")
	flag.BoolVar(&F.EnableMultipleIGs, "enable-multiple-igs", false, "Enable using multiple unmanaged instance groups")
	flag.BoolVar(&F.EnableMultiNetworking, "enable-multi-networking", false, "Enable support for multi-networking L4 load balancers.")
	flag.IntVar(&F.MaxIGSize, "max-ig-size", 1000, "Max number of instances in Instance Group")
	flag.DurationVar(&F.MetricsExportInterval, "metrics-export-interval", 10*time.Minute, `Period for calculating and exporting metrics related to state of managed objects.`)
	flag.DurationVar(&F.NegMetricsExportInterval, "neg-metrics-export-interval", 5*time.Second, `Period for calculating and exporting internal neg controller metrics, not usage.`)
	flag.BoolVar(&F.EnableDegradedMode, "enable-degraded-mode", false, `Enable degraded mode endpoint calculation and use results when error state is triggered. enabledDegradedMode also enables degrade mode correctness metrics with or without enabledDegradedModeMetrics.`)
	flag.BoolVar(&F.EnableDegradedModeMetrics, "enable-degraded-mode-metrics", false, `Enable metrics collection for degraded mode, but uses normal mode calculation result when error state is triggered.`)
	flag.BoolVar(&F.EnableNEGLabelPropagation, "enable-label-propagation", false, "Enable NEG endpoint label propagation")
	flag.BoolVar(&F.EnableDualStackNEG, "enable-dual-stack-neg", false, `Enable support for Dual-Stack NEGs within the NEG Controller`)
	flag.BoolVar(&F.EnableFirewallCR, "enable-firewall-cr", false, "Enable generating firewall CR")
	flag.BoolVar(&F.DisableFWEnforcement, "disable-fw-enforcement", false, "Disable Ingress controller to enforce the firewall rules. If set to true, Ingress Controller stops creating GCE firewall rules. We can only enable this if enable-firewall-cr sets to true.")
	flag.BoolVar(&F.DisableL4LBFirewall, "disable-l4-lb-fw", false, "Disable enforcement of L4 ILB and L4 NetLB VPC firewall rules. Required for firewall policies.")
	flag.BoolVar(&F.EnableIngressRegionalExternal, "enable-ingress-regional-external", false, "Enable L7 Ingress Regional External.")
	flag.BoolVar(&F.EnableIngressGlobalExternal, "enable-ingress-global-external", true, "Enable L7 Ingress Global External. Should be disabled when Regional External is enabled.")
	flag.StringVar(&F.OverrideComputeAPIEndpoint, "override-compute-api-endpoint", "", "Override endpoint that is used to communicate to GCP compute APIs.")
	flag.BoolVar(&F.EnableIGMultiSubnetCluster, "enable-ig-multi-subnet-cluster", false, "Enable Multi Subnet support for the controllers that use Instance Group backends.")
	flag.BoolVar(&F.EnableMultiSubnetCluster, "enable-multi-subnet-cluster", false, "Enable Multi Subnet support for all controllers that are running.")
	flag.BoolVar(&F.EnableMultiSubnetClusterPhase1, "enable-multi-subnet-cluster-phase1", false, "Enable Phase 1 Multi Subnet support for all controllers that are running.")
	flag.StringVar(&F.NodeTopologyCRName, "node-topology-cr-name", "default", "The name of the Node Topology CR.")
	flag.BoolVar(&F.EnableWeightedL4ILB, "enable-weighted-l4-ilb", false, "Enable Weighted Load balancing for L4 ILB.")
	flag.BoolVar(&F.EnableWeightedL4NetLB, "enable-weighted-l4-netlb", false, "EnableWeighted Load balancing for  L4 NetLB .")
	flag.BoolVar(&F.EnableL4ILBZonalAffinity, "enable-l4ilb-zonal-affinity", false, "Enable Zonal Affinity for L4 ILB.")
	flag.Float32Var(&F.KubeClientQPS, "kube-client-qps", 0.0, "The QPS that the controllers' kube client should adhere to through client side throttling. If zero, client will be created with default settings.")
	flag.IntVar(&F.KubeClientBurst, "kube-client-burst", 0, "The burst QPS that the controllers' kube client should adhere to through client side throttling. If zero, client will be created with default settings.")
	flag.BoolVar(&F.EnableDiscretePortForwarding, "enable-discrete-port-forwarding", false, "Enable forwarding of individual ports instead of port ranges.")
	flag.BoolVar(&F.EnableMultiProjectMode, "enable-multi-project-mode", false, "Enable running in multi-project mode.")
	flag.BoolVar(&F.EnableL4ILBMixedProtocol, "enable-l4ilb-mixed-protocol", false, "Enable support for mixed protocol L4 internal load balancers.")
	flag.BoolVar(&F.EnableL4NetLBMixedProtocol, "enable-l4netlb-mixed-protocol", false, "Enable support for mixed protocol L4 external load balancers.")
	flag.BoolVar(&F.EnableL3ForwardingRuleForNetLBMixedProtocol, "enable-l3-default-forwarding-rule-for-netlb-mixed-protocol", false, "Enable support for mixed protocol L4 external load balancers using L3_DEFAULT forwarding rule. This has multiple benefits over the previous NetLB mixed protocol implementation, including lower cost and no traffic interruption on mixed-to-mixed port changes. This flag will eventually be a default implementation for --enable-l4netlb-mixed-protocol.")
	flag.BoolVar(&F.EnableL4DenyFirewall, "enable-l4-deny-firewall", false, "Enable creation and updates of Deny VPC Firewall Rules for L4 external load balancers. Requires --enable-pinhole and --enable-l4-deny-firewall-rollback-cleanup to be true.")
	flag.BoolVar(&F.EnableL4DenyFirewallRollbackCleanup, "enable-l4-deny-firewall-rollback-cleanup", false, "Enable cleanup codepath of the deny firewalls for rollback. The reason for it not being enabled by default is the additional GCE API calls that are made for checking if the deny firewalls exist/deletion which will eat up the quota unnecessarily.")
	flag.StringVar(&F.ProviderConfigNameLabelKey, "provider-config-name-label-key", "cloud.gke.io/provider-config-name", "The label key for provider-config name, which is used to identify the provider-config of objects in multi-project mode.")
	flag.BoolVar(&F.EnableIPV6OnlyNEG, "enable-ipv6-only-neg", false, "Enable support for IPV6 Only NEG's.")
	flag.StringVar(&F.MultiProjectOwnerLabelKey, "multi-project-owner-label-key", "multiproject.gke.io/owner", "The label key for multi-project owner, which is used to identify the owner of objects in multi-project mode.")
	flag.StringVar(&F.OverrideHealthCheckSourceCIDRs, "override-health-check-src-cidrs", "", "Overrides the default source IP ranges used when configuring firewall rules to allow health check probes for L7 load balancers. Provide the ranges as a comma-separated list of CIDRs. Example: --override-health-check-src-cidrs=130.211.0.0/22,35.191.0.0/16")
	flag.StringVar(&F.OverrideL4ILBHealthCheckSourceCIDRs, "override-l4-ilb-health-check-src-cidrs", "", "Overrides the default source IPv4/v6 ranges used when configuring firewall rules to allow health check probes for L4 ILB load balancers. Provide the ranges as a comma-separated list of CIDRs. Example: --override-l4-ilb-health-check-src-cidrs=35.191.192.0/18,2600:2d00:1:b029:0:2b::/96")
	flag.StringVar(&F.OverrideL4NetLBHealthCheckSourceCIDRs, "override-l4-netlb-health-check-src-cidrs", "", "Overrides the default source IPv4/v6 ranges used when configuring firewall rules to allow health check probes for L4 NetLB load balancers. Provide the ranges as a comma-separated list of CIDRs. Example: --override-l4-netlb-health-check-src-cidrs=209.85.204.0/22,2600:1901:8001::/48")
	flag.BoolVar(&F.ManageL4LBLogging, "manage-l4lb-logging", false, "Manage L4 ILB/NetLB logging.")
	flag.BoolVar(&F.ReadOnlyMode, "read-only-controllers", false, "When enabled, this flag runs the IG, NEG, L4 ILB, and L4 NetLB controllers in a read-only mode. This prevents them from executing any mutating API calls (e.g., create, update, delete), allowing you to safely observe controller behavior without modifying resources. The Ingress controller is exempt from this mode.")
	flag.BoolVar(&F.EnableNEGsForIngress, "enable-negs-for-ingress", true, "Allow the NEG controller to create NEGs for Ingress services.")
	flag.DurationVar(&F.L4ILBLegacyHeadStartTime, "prevent-legacy-race-l4-ilb", 0*time.Second, "Delay before processing new L4 ILB services without existing finalizers. This gives the legacy controller a head start to claim the service, preventing a race condition upon service creation.")
	flag.BoolVar(&F.EnableIPv6NodeNEGEndpoints, "enable-ipv6-node-neg-endpoints", false, "Enable populating IPv6 addresses for Node IPs in GCE_VM_IP NEGs. Requires --enable-dual-stack-neg, which gates reading those addresses back from GCE.")
	flag.BoolVar(&F.EnableL4NEGDetachCancel, "enable-l4-neg-detach-cancel", false, "Enable cancelling NEG detach when endpoints need to be re-attached.")
	flag.BoolVar(&F.EnablePSCReconcileConnections, "enable-psc-reconcile-connections", false, "Enable support for PSC ServiceAttachment reconcile connections field")
	flag.BoolVar(&F.EnableL4NEGLocalIncludeDrainNodes, "enable-l4-neg-local-include-drain-nodes", false, "For L4 LB NEGs with externalTrafficPolicy=Local, keep nodes carrying the GKE drain label in the NEG as long as they still host a backing pod. Unready-node behavior is unchanged.")
	flag.BoolVar(&F.EnableL4NetLBRBSByDefault, "enable-l4-netlb-rbs-by-default", false, "Enable L4 NetLB Regional Backend Services by default for new L4 NetLB services.")
	flag.BoolVar(&F.EnableNEGPreprovisioning, "enable-neg-preprovisioning", false, "Enable support for NEG pre-provisioning.")
	flag.BoolVar(&F.EnableBYOIPv6, "enable-byo-ipv6", false, "Enable Bring Your Own IPv6 (BYOIPv6) feature for ip-collection annotations.")
	flag.BoolVar(&F.EnablePSCIPv6FRSupport, "enable-psc-ipv6-fr-support", false, "Enable IPv6 FR support for PSC ServiceAttachments.")
	flag.BoolVar(&F.EnableL4ILBOrchestrationInfo, "enable-l4-ilb-orchestration-info", false, "Enable setting OrchestrationInfo on L4 ILB BackendServices.")
}

func Validate() {
	if F.EnableRecalculateUHCOnBCRemoval && !F.EnableUpdateCustomHealthCheckDescription {
		klog.Fatalf("The flag --enable-recalculate-uhc-on-backendconfig-removal cannot be used without --enable-update-hc-description.")
	}

	// There is no information available whether --transparent-health-checks-port is set, but it is certainly set if F.THCPort stores a non-default value.
	if F.THCPort != 7877 && !F.EnableTransparentHealthChecks {
		klog.Fatalf("The flag --transparent-health-checks-port cannot be used without --enable-transparent-health-checks.")
	}

	if err := validation.ValidateHealthCheckSourceCIDRs(F.OverrideHealthCheckSourceCIDRs); err != nil {
		klog.Fatalf("Invalid --override-health-check-src-cidrs flag: %v", err)
	}
	if err := validation.ValidateHealthCheckSourceCIDRs(F.OverrideL4ILBHealthCheckSourceCIDRs); err != nil {
		klog.Fatalf("Invalid --override-l4-ilb-health-check-src-cidrs flag: %v", err)
	}
	if err := validation.ValidateHealthCheckSourceCIDRs(F.OverrideL4NetLBHealthCheckSourceCIDRs); err != nil {
		klog.Fatalf("Invalid --override-l4-netlb-health-check-src-cidrs flag: %v", err)
	}

	if F.EnableL4DenyFirewall && (!F.EnablePinhole || !F.EnableL4DenyFirewallRollbackCleanup) {
		klog.Fatalf("The flag --enable-l4-deny-firewall requires --enable-pinhole and --enable-l4-deny-firewall-rollback-cleanup to be true.")
	}

	if F.EnableL3ForwardingRuleForNetLBMixedProtocol && !F.EnableL4NetLBMixedProtocol {
		klog.Fatalf("The flag --enable-l3-default-forwarding-rule-for-netlb-mixed-protocol requires --enable-l4netlb-mixed-protocol to be true.")
	}

	// TODO(08volt): gate on a single flag in the future. Right now, getSubsetPerZone populates
	// NetworkEndpoint.IPv6 for GCE_VM_IP NEGs based on EnableIPv6NodeNEGEndpoints, while
	// retrieveExistingZoneNetworkEndpointMap reads it back based on EnableDualStackNEG.
	// NetworkEndpoint is the key used to diff desired against observed endpoints, so with
	// only the first flag set the desired endpoints never equal the observed ones and every sync
	// detaches and re-attaches every node.
	if F.EnableIPv6NodeNEGEndpoints && !F.EnableDualStackNEG {
		klog.Fatalf("The flag --enable-ipv6-node-neg-endpoints requires --enable-dual-stack-neg to be true.")
	}

	if f := F.ResyncPeriodJitterFactor; math.IsNaN(f) || f < 0 || f > 1 {
		klog.Fatalf("The flag --sync-period-jitter-factor must be in the range [0, 1], got %v.", f)
	}
	if f := F.L4ResyncSpreadFactor; math.IsNaN(f) || f < 0 || f > 1 {
		klog.Fatalf("The flag --l4-resync-spread-factor must be in the range [0, 1], got %v.", f)
	}
}

// JitteredResyncPeriod returns period extended by a random duration of up to
// jitterFactor*period, i.e. a value uniformly distributed in
// [period, (1+jitterFactor)*period). A jitterFactor <= 0 returns period
// unchanged.
//
// A new random value is drawn on every call, so call it once per process and
// share the result: all informers of one controller instance then resync
// together, while different instances (e.g. one per cluster) drift apart
// instead of hitting the cloud APIs in lockstep.
func JitteredResyncPeriod(period time.Duration, jitterFactor float64) time.Duration {
	if jitterFactor <= 0 {
		// Do not delegate this case to wait.Jitter, which treats a
		// non-positive factor as "use the default factor of 1.0".
		return period
	}
	return wait.Jitter(period, jitterFactor)
}

// Setup will register, parse and validate flags. Setup should be called before any flags are used.
func Setup() {
	Register()
	flag.Parse()
	Validate()

	// Work that needs to be done after flags are parsed
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "enable-l4-deny-firewall" && f.Changed {
			F.EnableL4DenyFirewallExplicitlySet = true
		}
	})
}

type RateLimitSpecs struct {
	specs []string
	isSet bool
}

// Part of the flag.Value interface.
func (r *RateLimitSpecs) String() string {
	return strings.Join(r.specs, ";")
}

// Set supports the flag being repeated multiple times. Part of the flag.Value interface.
func (r *RateLimitSpecs) Set(value string) error {
	// On first Set(), clear the original defaults
	// On subsequent Set()'s, append.
	if !r.isSet {
		r.specs = []string{}
		r.isSet = true
	}
	r.specs = append(r.specs, value)
	return nil
}

func (r *RateLimitSpecs) Values() []string {
	return r.specs
}

func (r *RateLimitSpecs) Type() string {
	return "rateLimitSpecs"
}

type PortRanges struct {
	ports []string
	isSet bool
}

// String is the method to format the flag's value, part of the flag.Value interface.
func (c *PortRanges) String() string {
	return strings.Join(c.ports, ",")
}

// Set supports a value of CSV or the flag repeated multiple times
func (c *PortRanges) Set(value string) error {
	// On first Set(), clear the original defaults
	if !c.isSet {
		c.isSet = true
	} else {
		return fmt.Errorf("NodePort Ranges have already been set")
	}

	c.ports = strings.Split(value, ",")
	sort.Strings(c.ports)
	return nil
}

// Set supports a value of CSV or the flag repeated multiple times
func (c *PortRanges) Values() []string {
	return c.ports
}

func (c *PortRanges) Type() string {
	return "portRanges"
}
