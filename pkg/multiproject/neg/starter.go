package neg

import (
	"fmt"

	networkclient "github.com/GoogleCloudPlatform/gke-networking-api/client/network/clientset/versioned"
	nodetopologyclient "github.com/GoogleCloudPlatform/gke-networking-api/client/nodetopology/clientset/versioned"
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

// NEGControllerStarter implements framework.ControllerStarter for NEG controllers.
// It encapsulates all NEG-specific dependencies and startup logic.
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
		lpConfig:            lpConfig,
		gceCreator:          gceCreator,
		globalStopCh:        globalStopCh,
		logger:              logger,
	}
}

// StartController implements framework.ControllerStarter.
// It creates a GCE client for the ProviderConfig and starts the NEG controller.
func (s *NEGControllerStarter) StartController(pc *providerconfig.ProviderConfig) (chan<- struct{}, error) {
	logger := s.logger.WithValues("providerConfigId", pc.Name)

	tenantUID, err := namer.ResolveTenantUID(pc, string(s.kubeSystemUID))
	if err != nil {
		return nil, fmt.Errorf("failed to resolve tenant UID for provider config %q: %w", pc.Name, err)
	}

	cloud, err := s.gceCreator.GCEForProviderConfig(pc, logger)
	if err != nil {
		return nil, fmt.Errorf("failed to create GCE client for provider config %+v: %w", pc, err)
	}

	tenantNamer := namer.NewMTNamer(tenantUID, s.clusterNamer.Firewall(), logger)
	tenantL4Namer := namer.NewL4MTNamer(tenantUID, s.clusterNamer, logger)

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
		tenantL4Namer,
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
