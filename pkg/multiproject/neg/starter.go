package neg

import (
	"fmt"

	framework "github.com/GoogleCloudPlatform/gke-enterprise-mt/pkg/framework"
	networkclient "github.com/GoogleCloudPlatform/gke-networking-api/client/network/clientset/versioned"
	nodetopologyclient "github.com/GoogleCloudPlatform/gke-networking-api/client/nodetopology/clientset/versioned"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	providerconfig "k8s.io/ingress-gce/pkg/apis/providerconfig/v1"
	"k8s.io/ingress-gce/pkg/multiproject/common/gce"
	multiprojectinformers "k8s.io/ingress-gce/pkg/multiproject/neg/informerset"
	"k8s.io/ingress-gce/pkg/neg/syncers/labels"
	negbindingclient "k8s.io/ingress-gce/pkg/negbinding/client/clientset/versioned"
	svcnegclient "k8s.io/ingress-gce/pkg/svcneg/client/clientset/versioned"
	"k8s.io/ingress-gce/pkg/utils/namer"
	"k8s.io/klog/v2"
)

// NEGControllerStarter starts a NEG controller for a ProviderConfig.
// It encapsulates all NEG-specific dependencies and startup logic.
// Use FrameworkStarter to plug it into the gke-enterprise-mt framework.
type NEGControllerStarter struct {
	informers           *multiprojectinformers.InformerSet
	kubeClient          kubernetes.Interface
	svcNegClient        svcnegclient.Interface
	negBindingClient    negbindingclient.Interface
	networkClient       networkclient.Interface
	nodetopologyClient  nodetopologyclient.Interface
	eventRecorderClient kubernetes.Interface
	kubeSystemUID       types.UID
	clusterNamer        *namer.Namer
	l4Namer             *namer.L4Namer
	lpConfig            labels.PodLabelPropagationConfig
	gceCreator          gce.GCECreator
	globalStopCh        <-chan struct{}
	logger              klog.Logger
}

// NewNEGControllerStarter creates a new NEG controller starter with the given dependencies.
func NewNEGControllerStarter(
	informers *multiprojectinformers.InformerSet,
	kubeClient kubernetes.Interface,
	svcNegClient svcnegclient.Interface,
	negBindingClient negbindingclient.Interface,
	networkClient networkclient.Interface,
	nodetopologyClient nodetopologyclient.Interface,
	eventRecorderClient kubernetes.Interface,
	kubeSystemUID types.UID,
	clusterNamer *namer.Namer,
	l4Namer *namer.L4Namer,
	lpConfig labels.PodLabelPropagationConfig,
	gceCreator gce.GCECreator,
	globalStopCh <-chan struct{},
	logger klog.Logger,
) *NEGControllerStarter {
	return &NEGControllerStarter{
		informers:           informers,
		kubeClient:          kubeClient,
		svcNegClient:        svcNegClient,
		negBindingClient:    negBindingClient,
		networkClient:       networkClient,
		nodetopologyClient:  nodetopologyClient,
		eventRecorderClient: eventRecorderClient,
		kubeSystemUID:       kubeSystemUID,
		clusterNamer:        clusterNamer,
		l4Namer:             l4Namer,
		lpConfig:            lpConfig,
		gceCreator:          gceCreator,
		globalStopCh:        globalStopCh,
		logger:              logger,
	}
}

// StartController creates a GCE client for the ProviderConfig and starts the
// NEG controller.
func (s *NEGControllerStarter) StartController(pc *providerconfig.ProviderConfig) (chan<- struct{}, error) {
	logger := s.logger.WithValues("providerConfigId", pc.Name)

	cloud, err := s.gceCreator.GCEForProviderConfig(pc, logger)
	if err != nil {
		return nil, fmt.Errorf("failed to create GCE client for provider config %+v: %w", pc, err)
	}

	tenantNamer := namer.NewMTNamer(pc.Spec.PrincipalInfo.ID, s.clusterNamer.Firewall(), logger)

	negControllerStopCh, err := StartNEGController(
		s.informers,
		s.kubeClient,
		s.eventRecorderClient,
		s.svcNegClient,
		s.negBindingClient,
		s.networkClient,
		s.nodetopologyClient,
		s.kubeSystemUID,
		tenantNamer,
		s.l4Namer,
		s.lpConfig,
		cloud,
		s.globalStopCh,
		logger,
		pc,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to start NEG controller: %w", err)
	}

	return negControllerStopCh, nil
}

// FrameworkStarter adapts NEGControllerStarter to the gke-enterprise-mt
// framework.ControllerStarter interface, which passes ProviderConfigs as
// unstructured objects.
type FrameworkStarter struct {
	starter *NEGControllerStarter
}

var _ framework.ControllerStarter = (*FrameworkStarter)(nil)

// NewFrameworkStarter returns a framework.ControllerStarter that starts NEG
// controllers through starter.
func NewFrameworkStarter(starter *NEGControllerStarter) *FrameworkStarter {
	return &FrameworkStarter{starter: starter}
}

// StartController converts the unstructured ProviderConfig to the typed
// ProviderConfig and starts the NEG controller for it.
func (f *FrameworkStarter) StartController(u *unstructured.Unstructured) (chan<- struct{}, error) {
	pc, err := providerConfigFromUnstructured(u)
	if err != nil {
		return nil, err
	}
	return f.starter.StartController(pc)
}

func providerConfigFromUnstructured(u *unstructured.Unstructured) (*providerconfig.ProviderConfig, error) {
	pc := &providerconfig.ProviderConfig{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, pc); err != nil {
		return nil, fmt.Errorf("failed to convert ProviderConfig %q: %w", u.GetName(), err)
	}
	return pc, nil
}
