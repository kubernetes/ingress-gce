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

package neg

import (
	context2 "context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud"
	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud/meta"
	"github.com/google/go-cmp/cmp"
	"google.golang.org/api/googleapi"
	"k8s.io/cloud-provider-gcp/providers/gce"
	"k8s.io/ingress-gce/pkg/composite"
	"k8s.io/ingress-gce/pkg/flags"
	l4annotations "k8s.io/ingress-gce/pkg/l4/annotations"
	"k8s.io/ingress-gce/pkg/utils"
	"k8s.io/klog/v2"

	apiv1 "k8s.io/api/core/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	apitypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"
	negv1beta1 "k8s.io/ingress-gce/pkg/apis/svcneg/v1beta1"
	"k8s.io/ingress-gce/pkg/neg/metrics"
	"k8s.io/ingress-gce/pkg/neg/metrics/metricscollector"
	"k8s.io/ingress-gce/pkg/neg/syncers/labels"
	"k8s.io/ingress-gce/pkg/neg/types"
	negtypes "k8s.io/ingress-gce/pkg/neg/types"
	"k8s.io/ingress-gce/pkg/negannotation"
	svcnegclient "k8s.io/ingress-gce/pkg/svcneg/client/clientset/versioned"
	negfake "k8s.io/ingress-gce/pkg/svcneg/client/clientset/versioned/fake"
	"k8s.io/ingress-gce/pkg/utils/common"
	namer_util "k8s.io/ingress-gce/pkg/utils/namer"
	"k8s.io/ingress-gce/pkg/utils/zonegetter"
)

const (
	ClusterID     = "clusterid"
	KubeSystemUID = "kube-system-uid"

	namespace1 = "ns1"
	namespace2 = "ns2"
	name1      = "svc1"
	name2      = "svc2"
	name3      = "svc3"

	portName1   = "foo"
	portName2   = "bar"
	port1       = int32(1000)
	port2       = int32(2000)
	port3       = int32(3000)
	port4       = int32(4000)
	targetPort1 = "80"
	targetPort2 = "443"
	targetPort3 = "namedport"
	targetPort4 = "4000"
	labelKey1   = "l1"
	labelKey2   = "l2"
	labelValue1 = "v1"
	labelValue2 = "v2"
	negName1    = "neg1"

	defaultTestSubnet    = "default"
	defaultTestSubnetURL = "https://www.googleapis.com/compute/v1/projects/mock-project/regions/test-region/subnetworks/default"
)

func NewTestSyncerManager(kubeClient kubernetes.Interface) (*syncerManager, *gce.Cloud, *negtypes.TestContext, error) {
	testContext := negtypes.NewTestContextWithKubeClient(kubeClient)
	nodeInformer := zonegetter.FakeNodeInformer()
	zonegetter.PopulateFakeNodeInformer(nodeInformer, false)
	zoneGetter, err := zonegetter.NewFakeZoneGetter(nodeInformer, zonegetter.FakeNodeTopologyInformer(), defaultTestSubnetURL, false)
	if err != nil {
		return nil, nil, nil, err
	}
	manager := newSyncerManager(
		testContext.NegNamer,
		testContext.L4Namer,
		record.NewFakeRecorder(100),
		negtypes.NewAdapter(testContext.Cloud, testContext.NegMetrics),
		zoneGetter,
		testContext.SvcNegClient,
		testContext.KubeSystemUID,
		"https://container.googleapis.com/v1/projects/test-project/locations/us-central1/clusters/test-cluster",
		testContext.PodInformer.GetIndexer(),
		testContext.ServiceInformer.GetIndexer(),
		testContext.EndpointSliceInformer.GetIndexer(),
		testContext.NodeInformer.GetIndexer(),
		testContext.SvcNegInformer.GetIndexer(),
		metricscollector.FakeSyncerMetrics(),
		false, //enableNonGcpMode
		testContext.EnableDualStackNEG,
		testContext.EnableIPv6NodeNEGEndpoints,
		testContext.NumGCWorkers,
		labels.PodLabelPropagationConfig{},
		klog.TODO(),
		metrics.FakeNegMetrics(),
		false,
	)
	return manager, testContext.Cloud, testContext, nil
}

func TestEnsureAndStopSyncer(t *testing.T) {
	t.Parallel()

	manager, _, _, err := NewTestSyncerManager(fake.NewSimpleClientset())
	if err != nil {
		t.Fatalf("failed to create test syncer manager: %v", err)
	}
	namer := manager.namer

	svcName := "n1"
	svcNamespace1 := "ns1"
	svcNamespace2 := "ns2"
	portName0 := ""
	portName1 := "http"
	portName2 := "bar"
	testCases := []struct {
		desc        string
		namespace   string
		name        string
		portInfoMap negtypes.PortInfoMap
		stop        bool
		// NegSyncerKey -> readinessGate
		expectInternals   map[negtypes.NegSyncerKey]bool
		expectEnsureError bool
	}{
		{
			desc:        "add 2 new ports",
			namespace:   svcNamespace1,
			name:        svcName,
			portInfoMap: negtypes.NewPortInfoMap(svcNamespace1, svcName, types.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: 1000, TargetPort: "80"}, negtypes.SvcPortTuple{Port: 2000, TargetPort: "443"}), namer, false, nil, defaultNetwork),
			stop:        false,
			expectInternals: map[negtypes.NegSyncerKey]bool{
				manager.getSyncerKey(svcNamespace1, svcName, negtypes.PortInfoMapKey{ServicePort: 1000}, negtypes.PortInfo{PortTuple: negtypes.SvcPortTuple{Port: 1000, TargetPort: "80"}, NegName: namer.NEG(svcNamespace1, svcName, 1000)}):  false,
				manager.getSyncerKey(svcNamespace1, svcName, negtypes.PortInfoMapKey{ServicePort: 2000}, negtypes.PortInfo{PortTuple: negtypes.SvcPortTuple{Port: 2000, TargetPort: "443"}, NegName: namer.NEG(svcNamespace1, svcName, 2000)}): false,
			},
		},
		{
			desc:        "modify 1 port to enable readinessGate",
			namespace:   svcNamespace1,
			name:        svcName,
			portInfoMap: portInfoUnion(negtypes.NewPortInfoMap(svcNamespace1, svcName, types.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: 1000, TargetPort: "80"}), namer, false, nil, defaultNetwork), negtypes.NewPortInfoMap(svcNamespace1, svcName, types.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: 2000, TargetPort: "443"}), namer, true, nil, defaultNetwork)),
			stop:        false,
			expectInternals: map[negtypes.NegSyncerKey]bool{
				manager.getSyncerKey(svcNamespace1, svcName, negtypes.PortInfoMapKey{ServicePort: 1000}, negtypes.PortInfo{PortTuple: negtypes.SvcPortTuple{Port: 1000, TargetPort: "80"}, NegName: namer.NEG(svcNamespace1, svcName, 1000)}):  false,
				manager.getSyncerKey(svcNamespace1, svcName, negtypes.PortInfoMapKey{ServicePort: 2000}, negtypes.PortInfo{PortTuple: negtypes.SvcPortTuple{Port: 2000, TargetPort: "443"}, NegName: namer.NEG(svcNamespace1, svcName, 2000)}): true,
			},
			expectEnsureError: true,
		},
		{
			desc:        "add 2 new ports, remove 2 existing ports",
			namespace:   svcNamespace1,
			name:        svcName,
			portInfoMap: negtypes.NewPortInfoMap(svcNamespace1, svcName, types.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: 3000, TargetPort: "80"}, negtypes.SvcPortTuple{Port: 4000, TargetPort: "namedport"}), namer, false, nil, defaultNetwork),
			stop:        false,
			expectInternals: map[negtypes.NegSyncerKey]bool{
				manager.getSyncerKey(svcNamespace1, svcName, negtypes.PortInfoMapKey{ServicePort: 3000}, negtypes.PortInfo{PortTuple: negtypes.SvcPortTuple{Port: 3000, TargetPort: "80"}, NegName: namer.NEG(svcNamespace1, svcName, 3000)}):        false,
				manager.getSyncerKey(svcNamespace1, svcName, negtypes.PortInfoMapKey{ServicePort: 4000}, negtypes.PortInfo{PortTuple: negtypes.SvcPortTuple{Port: 4000, TargetPort: "namedport"}, NegName: namer.NEG(svcNamespace1, svcName, 4000)}): false,
			},
		},
		{
			desc:        "modify 2 existing ports to enable readinessGate",
			namespace:   svcNamespace1,
			name:        svcName,
			portInfoMap: negtypes.NewPortInfoMap(svcNamespace1, svcName, types.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: 3000, TargetPort: "80"}, negtypes.SvcPortTuple{Port: 4000, TargetPort: "namedport"}), namer, true, nil, defaultNetwork),
			stop:        false,
			expectInternals: map[negtypes.NegSyncerKey]bool{
				manager.getSyncerKey(svcNamespace1, svcName, negtypes.PortInfoMapKey{ServicePort: 3000}, negtypes.PortInfo{PortTuple: negtypes.SvcPortTuple{Port: 3000, TargetPort: "80"}, NegName: namer.NEG(svcNamespace1, svcName, 3000)}):        true,
				manager.getSyncerKey(svcNamespace1, svcName, negtypes.PortInfoMapKey{ServicePort: 4000}, negtypes.PortInfo{PortTuple: negtypes.SvcPortTuple{Port: 4000, TargetPort: "namedport"}, NegName: namer.NEG(svcNamespace1, svcName, 4000)}): true,
			},
		},
		{
			desc:        "add 1 new port for a different service",
			namespace:   svcNamespace2,
			name:        svcName,
			portInfoMap: negtypes.NewPortInfoMap(svcNamespace2, svcName, types.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: 3000, TargetPort: "80"}), namer, false, nil, defaultNetwork),
			stop:        false,
			expectInternals: map[negtypes.NegSyncerKey]bool{
				manager.getSyncerKey(svcNamespace1, svcName, negtypes.PortInfoMapKey{ServicePort: 3000}, negtypes.PortInfo{PortTuple: negtypes.SvcPortTuple{Port: 3000, TargetPort: "80"}, NegName: namer.NEG(svcNamespace1, svcName, 3000)}):        true,
				manager.getSyncerKey(svcNamespace1, svcName, negtypes.PortInfoMapKey{ServicePort: 4000}, negtypes.PortInfo{PortTuple: negtypes.SvcPortTuple{Port: 4000, TargetPort: "namedport"}, NegName: namer.NEG(svcNamespace1, svcName, 4000)}): true,
				manager.getSyncerKey(svcNamespace2, svcName, negtypes.PortInfoMapKey{ServicePort: 3000}, negtypes.PortInfo{PortTuple: negtypes.SvcPortTuple{Port: 3000, TargetPort: "80"}, NegName: namer.NEG(svcNamespace2, svcName, 3000)}):        false,
			},
		},
		{
			desc:        "change target port of 1 existing port",
			namespace:   svcNamespace1,
			name:        svcName,
			portInfoMap: negtypes.NewPortInfoMap(svcNamespace1, svcName, types.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: 3000, TargetPort: "80"}, negtypes.SvcPortTuple{Port: 4000, TargetPort: "443"}), namer, true, nil, defaultNetwork),
			stop:        false,
			expectInternals: map[negtypes.NegSyncerKey]bool{
				manager.getSyncerKey(svcNamespace1, svcName, negtypes.PortInfoMapKey{ServicePort: 3000}, negtypes.PortInfo{PortTuple: negtypes.SvcPortTuple{Port: 3000, TargetPort: "80"}, NegName: namer.NEG(svcNamespace1, svcName, 3000)}):  true,
				manager.getSyncerKey(svcNamespace1, svcName, negtypes.PortInfoMapKey{ServicePort: 4000}, negtypes.PortInfo{PortTuple: negtypes.SvcPortTuple{Port: 4000, TargetPort: "443"}, NegName: namer.NEG(svcNamespace1, svcName, 4000)}): true,
				manager.getSyncerKey(svcNamespace2, svcName, negtypes.PortInfoMapKey{ServicePort: 3000}, negtypes.PortInfo{PortTuple: negtypes.SvcPortTuple{Port: 3000, TargetPort: "80"}, NegName: namer.NEG(svcNamespace2, svcName, 3000)}):  false,
			},
			expectEnsureError: true,
		},
		{
			desc:      "remove all ports for ns1/n1 service",
			namespace: svcNamespace1,
			name:      svcName,
			stop:      true,
			expectInternals: map[negtypes.NegSyncerKey]bool{
				manager.getSyncerKey(svcNamespace2, svcName, negtypes.PortInfoMapKey{ServicePort: 3000}, negtypes.PortInfo{PortTuple: negtypes.SvcPortTuple{Port: 3000, TargetPort: "80"}, NegName: namer.NEG(svcNamespace2, svcName, 3000)}): false,
			},
		},
		{
			desc:        "add named ports for ns2/n1 service",
			namespace:   svcNamespace1,
			name:        svcName,
			stop:        false,
			portInfoMap: negtypes.NewPortInfoMap(svcNamespace1, svcName, types.NewSvcPortTupleSet(negtypes.SvcPortTuple{Name: portName1, Port: 3000, TargetPort: "80"}, negtypes.SvcPortTuple{Name: portName2, Port: 4000, TargetPort: "bar"}), namer, true, nil, defaultNetwork),
			expectInternals: map[negtypes.NegSyncerKey]bool{
				manager.getSyncerKey(svcNamespace2, svcName, negtypes.PortInfoMapKey{ServicePort: 3000}, negtypes.PortInfo{PortTuple: negtypes.SvcPortTuple{Port: 3000, TargetPort: "80"}, NegName: namer.NEG(svcNamespace2, svcName, 3000)}):                   false,
				manager.getSyncerKey(svcNamespace1, svcName, negtypes.PortInfoMapKey{ServicePort: 3000}, negtypes.PortInfo{PortTuple: negtypes.SvcPortTuple{Name: portName1, Port: 3000, TargetPort: "80"}, NegName: namer.NEG(svcNamespace1, svcName, 3000)}):  true,
				manager.getSyncerKey(svcNamespace1, svcName, negtypes.PortInfoMapKey{ServicePort: 4000}, negtypes.PortInfo{PortTuple: negtypes.SvcPortTuple{Name: portName2, Port: 4000, TargetPort: "bar"}, NegName: namer.NEG(svcNamespace1, svcName, 4000)}): true,
			},
			expectEnsureError: false,
		},
		{
			desc:        "change named ports for ns2/n1 service",
			namespace:   svcNamespace1,
			name:        svcName,
			stop:        false,
			portInfoMap: negtypes.NewPortInfoMap(svcNamespace1, svcName, types.NewSvcPortTupleSet(negtypes.SvcPortTuple{Name: portName2, Port: 3000, TargetPort: "80"}, negtypes.SvcPortTuple{Name: portName0, Port: 4000, TargetPort: "bar"}), namer, true, nil, defaultNetwork),
			expectInternals: map[negtypes.NegSyncerKey]bool{
				manager.getSyncerKey(svcNamespace2, svcName, negtypes.PortInfoMapKey{ServicePort: 3000}, negtypes.PortInfo{PortTuple: negtypes.SvcPortTuple{Port: 3000, TargetPort: "80"}, NegName: namer.NEG(svcNamespace2, svcName, 3000)}):                   false,
				manager.getSyncerKey(svcNamespace1, svcName, negtypes.PortInfoMapKey{ServicePort: 3000}, negtypes.PortInfo{PortTuple: negtypes.SvcPortTuple{Name: portName2, Port: 3000, TargetPort: "80"}, NegName: namer.NEG(svcNamespace1, svcName, 3000)}):  true,
				manager.getSyncerKey(svcNamespace1, svcName, negtypes.PortInfoMapKey{ServicePort: 4000}, negtypes.PortInfo{PortTuple: negtypes.SvcPortTuple{Name: portName0, Port: 4000, TargetPort: "bar"}, NegName: namer.NEG(svcNamespace1, svcName, 4000)}): true,
			},
			expectEnsureError: false,
		},
		{
			desc:        "add a new l4 ilb port for ns2/n1 service",
			namespace:   svcNamespace1,
			name:        svcName,
			stop:        false,
			portInfoMap: negtypes.NewPortInfoMap(svcNamespace1, svcName, types.NewSvcPortTupleSet(negtypes.SvcPortTuple{Name: portName2, Port: 3000, TargetPort: "80"}, negtypes.SvcPortTuple{Name: portName0, Port: 4000, TargetPort: "bar"}, negtypes.SvcPortTuple{Name: string(negtypes.VmIpEndpointType), Port: 0}), namer, true, nil, defaultNetwork),
			expectInternals: map[negtypes.NegSyncerKey]bool{
				manager.getSyncerKey(svcNamespace2, svcName, negtypes.PortInfoMapKey{ServicePort: 3000}, negtypes.PortInfo{PortTuple: negtypes.SvcPortTuple{Port: 3000, TargetPort: "80"}, NegName: namer.NEG(svcNamespace2, svcName, 3000)}):                   false,
				manager.getSyncerKey(svcNamespace1, svcName, negtypes.PortInfoMapKey{ServicePort: 3000}, negtypes.PortInfo{PortTuple: negtypes.SvcPortTuple{Name: portName2, Port: 3000, TargetPort: "80"}, NegName: namer.NEG(svcNamespace1, svcName, 3000)}):  true,
				manager.getSyncerKey(svcNamespace1, svcName, negtypes.PortInfoMapKey{ServicePort: 4000}, negtypes.PortInfo{PortTuple: negtypes.SvcPortTuple{Name: portName0, Port: 4000, TargetPort: "bar"}, NegName: namer.NEG(svcNamespace1, svcName, 4000)}): true,
				manager.getSyncerKey(svcNamespace1, svcName, negtypes.PortInfoMapKey{ServicePort: 0}, negtypes.PortInfo{PortTuple: negtypes.SvcPortTuple{Name: string(negtypes.VmIpEndpointType), Port: 0}, NegName: namer.NEG(svcNamespace1, svcName, 0)}):     true,
			},
			expectEnsureError: false,
		},
	}

	for _, tc := range testCases {
		manager.serviceLister.Add(&v1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: tc.namespace, Name: tc.name}})
		if tc.stop {
			manager.StopSyncer(tc.namespace, tc.name)
		} else {
			if tc.expectEnsureError {
				if err := wait.Poll(time.Second, 10*time.Second, func() (bool, error) {
					rebuildSvcNegCache(t, manager, manager.svcNegClient, tc.namespace)
					if _, _, err := manager.EnsureSyncers(tc.namespace, tc.name, tc.portInfoMap); err != nil {
						return false, nil
					}
					return true, nil
				}); err != nil {
					t.Errorf("For case %q, timeout waiting for ensure syncer %s/%s-%v: %v", tc.desc, tc.namespace, tc.name, tc.portInfoMap, err)
				}
			} else {
				// Expect EnsureSyncers returns successfully immediately
				rebuildSvcNegCache(t, manager, manager.svcNegClient, tc.namespace)
				if _, _, err := manager.EnsureSyncers(tc.namespace, tc.name, tc.portInfoMap); err != nil {
					t.Errorf("For case %q, failed to ensure syncer %s/%s-%v: %v", tc.desc, tc.namespace, tc.name, tc.portInfoMap, err)
				}
			}
		}

		// check if all expected syncers are present
		for key, readinessGate := range tc.expectInternals {
			syncer, ok := manager.syncerMap[key]
			if !ok {
				t.Errorf("For case %q, expect syncer key %+v to be present.", tc.desc, key)
				continue
			}
			if syncer.IsStopped() || syncer.IsShuttingDown() {
				t.Errorf("For case %q, expect syncer %+v to be running.", tc.desc, key)
			}

			// validate portInfo
			svcKey := serviceKey{namespace: key.Namespace, name: key.Name}
			if portInfoMap, svcFound := manager.svcPortMap[svcKey]; svcFound {
				if info, portFound := portInfoMap[negtypes.PortInfoMapKey{ServicePort: key.PortTuple.Port}]; portFound {
					if info.ReadinessGate != readinessGate {
						t.Errorf("For case %q, expect readinessGate of key %q to be %v, but got %v", tc.desc, key.String(), readinessGate, info.ReadinessGate)
					}

					expectNegName := namer.NEG(key.Namespace, key.Name, key.PortTuple.Port)
					if info.NegName != expectNegName {
						t.Errorf("For case %q, expect NEG name %q, but got %q", tc.desc, expectNegName, info.NegName)
					}

				} else {
					t.Errorf("For case %q, expect port %d of service %q to be registered", tc.desc, key.PortTuple.Port, svcKey.Key())
				}
			} else {
				t.Errorf("For case %q, expect service key %q to be registered", tc.desc, svcKey.Key())
			}
		}

		// check if the there is unexpected syncer
		for key, syncer := range manager.syncerMap {
			found := false
			for k := range tc.expectInternals {
				if k == key {
					found = true
					break
				}
			}
			if found {
				continue
			}
			if !syncer.IsStopped() {
				t.Errorf("Expect syncer %+v to be stopped.", key)
			}
		}
	}

	// make sure there is no leaking go routine
	manager.StopSyncer(svcNamespace1, svcName)
	manager.StopSyncer(svcNamespace2, svcName)
}

func TestGarbageCollectionSyncer(t *testing.T) {
	t.Parallel()

	manager, _, _, err := NewTestSyncerManager(fake.NewSimpleClientset())
	if err != nil {
		t.Fatalf("failed to create test syncer manager: %v", err)
	}
	namer := manager.namer
	namespace := testServiceNamespace
	name := testServiceName
	portName1 := ""
	portName2 := "foo"
	svcPort1 := int32(3000)
	svcPort2 := int32(4000)
	targetPort1 := "80"
	targetPort2 := "namedport"
	negName1 := namer.NEG(namespace, name, svcPort1)
	negName2 := namer.NEG(namespace, name, svcPort2)
	portMap := make(types.PortInfoMap)
	portInfo1 := types.PortInfo{PortTuple: negtypes.SvcPortTuple{Name: portName1, Port: svcPort1, TargetPort: targetPort1}, NegName: negName1}
	portInfo2 := types.PortInfo{PortTuple: negtypes.SvcPortTuple{Name: portName2, Port: svcPort2, TargetPort: targetPort2}, NegName: negName2}

	portMap[negtypes.PortInfoMapKey{ServicePort: svcPort1}] = portInfo1
	portMap[negtypes.PortInfoMapKey{ServicePort: svcPort2}] = portInfo2

	manager.serviceLister.Add(&v1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}})

	if _, _, err := manager.EnsureSyncers(namespace, name, portMap); err != nil {
		t.Fatalf("Failed to ensure syncer: %v", err)
	}
	manager.StopSyncer(namespace, name)

	syncer1 := manager.syncerMap[manager.getSyncerKey(namespace, name, negtypes.PortInfoMapKey{ServicePort: svcPort1}, portInfo1)]
	syncer2 := manager.syncerMap[manager.getSyncerKey(namespace, name, negtypes.PortInfoMapKey{ServicePort: svcPort2}, portInfo2)]

	if err := wait.PollImmediate(time.Second, 30*time.Second, func() (bool, error) {
		return !syncer1.IsShuttingDown() && syncer1.IsStopped() && !syncer2.IsShuttingDown() && syncer2.IsStopped(), nil
	}); err != nil {
		t.Fatalf("Syncer failed to shutdown: %v", err)
	}

	if err := manager.GC(); err != nil {
		t.Fatalf("Failed to GC: %v", err)
	}

	if len(manager.syncerMap) != 0 {
		t.Fatalf("Expect 0 syncers left, but got %v", len(manager.syncerMap))
	}
}

func TestEnsureSyncersWithMissingSyncer(t *testing.T) {
	manager, _, _, err := NewTestSyncerManager(fake.NewSimpleClientset())
	if err != nil {
		t.Fatalf("failed to create test syncer manager: %v", err)
	}
	namer := manager.namer
	namespace := testServiceNamespace
	name := testServiceName
	portName := ""
	svcPort := int32(3000)
	targetPort := "80"
	negName := namer.NEG(namespace, name, svcPort)
	portMap := make(types.PortInfoMap)
	portInfo := types.PortInfo{PortTuple: negtypes.SvcPortTuple{Name: portName, Port: svcPort, TargetPort: targetPort}, NegName: negName}

	portMap[negtypes.PortInfoMapKey{ServicePort: svcPort}] = portInfo

	manager.serviceLister.Add(&v1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}})

	svcKey := serviceKey{namespace: namespace, name: name}
	negSyncerKey := manager.getSyncerKey(namespace, name, negtypes.PortInfoMapKey{ServicePort: svcPort}, portInfo)
	manager.svcPortMap[svcKey] = portMap

	if _, _, err := manager.EnsureSyncers(namespace, name, portMap); err != nil {
		t.Fatalf("Failed to ensure syncer: %v", err)
	}
	if syncer, ok := manager.syncerMap[negSyncerKey]; !ok {
		t.Error("No syncer found for the service port")
	} else if syncer.IsShuttingDown() || syncer.IsStopped() {
		t.Errorf("Syner is not started, current status: IsShuttingDown: %v, IsStopped: %v", syncer.IsShuttingDown(), syncer.IsStopped())
	}
	// make sure there is no leaking go routine
	manager.StopSyncer(namespace, name)
}

func TestGarbageCollectionNEG(t *testing.T) {
	t.Parallel()
	kubeClient := fake.NewSimpleClientset()
	if _, err := kubeClient.CoreV1().Endpoints(testServiceNamespace).Create(context2.TODO(), getDefaultEndpoint(), metav1.CreateOptions{}); err != nil {
		t.Fatalf("Failed to create endpoint: %v", err)
	}
	manager, _, _, err := NewTestSyncerManager(kubeClient)
	if err != nil {
		t.Fatalf("failed to create test syncer manager: %v", err)
	}
	svcPort := int32(80)
	ports := make(types.PortInfoMap)
	manager.serviceLister.Add(&v1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: testServiceNamespace, Name: testServiceName}})
	ports[negtypes.PortInfoMapKey{ServicePort: svcPort}] = types.PortInfo{PortTuple: negtypes.SvcPortTuple{TargetPort: "namedport"}, NegName: manager.namer.NEG(testServiceNamespace, testServiceName, svcPort)}
	if _, _, err := manager.EnsureSyncers(testServiceNamespace, testServiceName, ports); err != nil {
		t.Fatalf("Failed to ensure syncer: %v", err)
	}

	version := meta.VersionGA
	for _, networkEndpointType := range []negtypes.NetworkEndpointType{negtypes.VmIpPortEndpointType, negtypes.NonGCPPrivateEndpointType, negtypes.VmIpEndpointType} {

		if networkEndpointType == negtypes.VmIpEndpointType {
			version = meta.VersionAlpha
		}
		negName := manager.namer.NEG("test", "test", 80)
		manager.cloud.CreateNetworkEndpointGroup(&composite.NetworkEndpointGroup{
			Version:             version,
			Name:                negName,
			NetworkEndpointType: string(networkEndpointType),
		}, negtypes.TestZone1, klog.TODO())
		manager.cloud.CreateNetworkEndpointGroup(&composite.NetworkEndpointGroup{
			Version:             version,
			Name:                negName,
			NetworkEndpointType: string(networkEndpointType),
		}, negtypes.TestZone2, klog.TODO())

		svcNeg := &negv1beta1.ServiceNetworkEndpointGroup{
			ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: negName},
			Spec:       negv1beta1.ServiceNetworkEndpointGroupSpec{},
			Status:     negv1beta1.ServiceNetworkEndpointGroupStatus{},
		}
		manager.svcNegLister.Add(svcNeg)
		manager.svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups("test").Create(context2.Background(), svcNeg, metav1.CreateOptions{})

		if err := manager.GC(); err != nil {
			t.Fatalf("Failed to GC: %v", err)
		}
		for _, zone := range []string{negtypes.TestZone1, negtypes.TestZone2} {
			negs, _ := manager.cloud.ListNetworkEndpointGroup(zone, version, klog.TODO())
			for _, neg := range negs {
				if neg.Name == negName {
					t.Errorf("Expect NEG %q in zone %q to be GCed.", negName, zone)
				}
			}
		}
	}

	// make sure there is no leaking go routine
	manager.StopSyncer(testServiceNamespace, testServiceName)
}

func TestReadinessGateEnabledNegs(t *testing.T) {
	t.Parallel()

	kubeClient := fake.NewSimpleClientset()
	manager, _, _, err := NewTestSyncerManager(kubeClient)
	if err != nil {
		t.Fatalf("failed to create test syncer manager: %v", err)
	}
	populateSyncerManager(manager, kubeClient)

	testCases := []struct {
		desc      string
		namespace string
		labels    map[string]string
		expect    sets.String
	}{
		{
			desc:   "empty input 1",
			expect: sets.NewString(),
		},
		{
			desc:      "empty input 2",
			namespace: namespace1,
			expect:    sets.NewString(),
		},
		{
			desc:      "does not match 1",
			namespace: namespace1,
			labels:    map[string]string{labelKey1: labelValue2},
			expect:    sets.NewString(),
		},
		{
			desc:      "does not match 2",
			namespace: namespace2,
			labels:    map[string]string{labelKey1: "not-matching"},
			expect:    sets.NewString(),
		},
		{
			desc:      "does not match 3",
			namespace: namespace2,
			labels:    map[string]string{labelKey2: labelValue1},
			expect:    sets.NewString(),
		},
		{
			desc:      "match service ns2/svc1 but not enabled",
			namespace: namespace2,
			labels:    map[string]string{labelKey1: labelValue1},
			expect:    sets.NewString(),
		},
		{
			desc:      "match service ns1/svc1 and enabled 1",
			namespace: namespace1,
			labels:    map[string]string{labelKey1: labelValue1},
			expect: sets.NewString(
				"k8s1-clusteri-ns1-svc1-3000-03eb18a3",
				"k8s1-clusteri-ns1-svc1-4000-2afaa36d"),
		},
		{
			desc:      "match 2 services ns2/svc1, ns2/svc2 and enabled 3 ports",
			namespace: namespace2,
			labels:    map[string]string{labelKey1: labelValue1, labelKey2: labelValue2},
			expect: sets.NewString(
				"k8s1-clusteri-ns2-svc2-1000-d1ff5450",
				"k8s1-clusteri-ns2-svc2-2000-c83ca053",
				"k8s1-clusteri-ns2-svc2-3000-ff1b34d8"),
		},
		{
			desc:      "match 2 services ns2/svc2, ns2/svc3 and enabled 4 ports",
			namespace: namespace2,
			labels:    map[string]string{labelKey1: labelValue2, labelKey2: labelValue2},
			expect: sets.NewString(
				"k8s1-clusteri-ns2-svc3-4000-bcf82183",
				"k8s1-clusteri-ns2-svc2-1000-d1ff5450",
				"k8s1-clusteri-ns2-svc2-2000-c83ca053",
				"k8s1-clusteri-ns2-svc2-3000-ff1b34d8"),
		},
	}

	for _, tc := range testCases {
		ret := manager.ReadinessGateEnabledNegs(tc.namespace, tc.labels)
		retSet := sets.NewString(ret...)
		if !retSet.Equal(tc.expect) {
			t.Errorf("For case %q, expect %v, but got %v", tc.desc, tc.expect, retSet)
		}
	}
}

func TestReadinessGateEnabled(t *testing.T) {
	t.Parallel()

	kubeClient := fake.NewSimpleClientset()
	manager, _, _, err := NewTestSyncerManager(kubeClient)
	if err != nil {
		t.Fatalf("failed to create test syncer manager: %v", err)
	}
	populateSyncerManager(manager, kubeClient)

	testCases := []struct {
		desc   string
		key    negtypes.NegSyncerKey
		expect bool
	}{
		{
			desc:   "empty key",
			expect: false,
		},
		{
			desc: "non exists key 1",
			key: negtypes.NegSyncerKey{
				Namespace: namespace1,
				Name:      name1,
				PortTuple: negtypes.SvcPortTuple{
					Port:       port1,
					TargetPort: targetPort2,
				},
			},
			expect: false,
		},
		{
			desc: "non exists key 2",
			key: negtypes.NegSyncerKey{
				Namespace: namespace1,
				Name:      name2,
				PortTuple: negtypes.SvcPortTuple{
					Port:       port1,
					TargetPort: targetPort1,
				},
			},
			expect: false,
		},
		{
			desc: "key exists but not enabled",
			key: negtypes.NegSyncerKey{
				Namespace: namespace1,
				Name:      name1,
				PortTuple: negtypes.SvcPortTuple{
					Port:       port1,
					TargetPort: targetPort1,
				},
			},
			expect: false,
		},
		{
			desc: "key exists but not enabled 2",
			key: negtypes.NegSyncerKey{
				Namespace: namespace2,
				Name:      name3,
				PortTuple: negtypes.SvcPortTuple{
					Port:       port2,
					TargetPort: targetPort2,
				},
			},
			expect: false,
		},
		{
			desc: "key exists and enabled 1",
			key: negtypes.NegSyncerKey{
				Namespace: namespace2,
				Name:      name2,
				PortTuple: negtypes.SvcPortTuple{
					Port:       port1,
					TargetPort: targetPort1,
				},
			},
			expect: true,
		},
		{
			desc: "key exists and enabled 2",
			key: negtypes.NegSyncerKey{
				Namespace: namespace2,
				Name:      name2,
				PortTuple: negtypes.SvcPortTuple{
					Port:       port2,
					TargetPort: targetPort2,
				},
			},
			expect: true,
		},
		{
			desc: "key exists and enabled 3",
			key: negtypes.NegSyncerKey{
				Namespace: namespace2,
				Name:      name2,
				PortTuple: negtypes.SvcPortTuple{
					Port:       port3,
					TargetPort: targetPort3,
				},
			},
			expect: true,
		},
		{
			desc: "key exists and enabled 4",
			key: negtypes.NegSyncerKey{
				Namespace: namespace1,
				Name:      name1,
				PortTuple: negtypes.SvcPortTuple{
					Port:       port3,
					TargetPort: targetPort3,
				},
			},
			expect: true,
		},
		{
			desc: "key exists and enabled 5",
			key: negtypes.NegSyncerKey{
				Namespace: namespace1,
				Name:      name1,
				PortTuple: negtypes.SvcPortTuple{
					Port:       port4,
					TargetPort: targetPort4,
				},
			},
			expect: true,
		},
	}

	for _, tc := range testCases {
		if manager.ReadinessGateEnabled(tc.key) != tc.expect {
			t.Errorf("For case %q, expect %v, but got %v", tc.desc, tc.expect, manager.ReadinessGateEnabled(tc.key))
		}
	}
}

func TestFilterCommonPorts(t *testing.T) {
	t.Parallel()
	namer := namer_util.NewNamer(ClusterID, "", klog.TODO())
	kubeClient := fake.NewSimpleClientset()
	manager, _, _, err := NewTestSyncerManager(kubeClient)
	if err != nil {
		t.Fatalf("failed to create test syncer manager: %v", err)
	}

	for _, tc := range []struct {
		desc     string
		p1       negtypes.PortInfoMap
		p2       negtypes.PortInfoMap
		expectP1 negtypes.PortInfoMap
		expectP2 negtypes.PortInfoMap
	}{
		{
			desc:     "empty input 1",
			p1:       negtypes.PortInfoMap{},
			p2:       negtypes.PortInfoMap{},
			expectP1: negtypes.PortInfoMap{},
			expectP2: negtypes.PortInfoMap{},
		},
		{
			desc:     "empty input 2",
			p1:       negtypes.NewPortInfoMap(namespace1, name1, types.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: port1, TargetPort: targetPort1}, negtypes.SvcPortTuple{Port: port2, TargetPort: targetPort2}), namer, false, nil, defaultNetwork),
			p2:       negtypes.PortInfoMap{},
			expectP1: negtypes.NewPortInfoMap(namespace1, name1, types.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: port1, TargetPort: targetPort1}, negtypes.SvcPortTuple{Port: port2, TargetPort: targetPort2}), namer, false, nil, defaultNetwork),
			expectP2: negtypes.PortInfoMap{},
		},
		{
			desc:     "empty input 3",
			p1:       negtypes.PortInfoMap{},
			p2:       negtypes.NewPortInfoMap(namespace1, name1, types.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: port1, TargetPort: targetPort1}, negtypes.SvcPortTuple{Port: port2, TargetPort: targetPort2}), namer, true, nil, defaultNetwork),
			expectP1: negtypes.PortInfoMap{},
			expectP2: negtypes.NewPortInfoMap(namespace1, name1, types.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: port1, TargetPort: targetPort1}, negtypes.SvcPortTuple{Port: port2, TargetPort: targetPort2}), namer, true, nil, defaultNetwork),
		},
		{
			desc:     "difference in readiness gate",
			p1:       negtypes.NewPortInfoMap(namespace1, name1, types.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: port1, TargetPort: targetPort1}, negtypes.SvcPortTuple{Port: port2, TargetPort: targetPort2}), namer, false, nil, defaultNetwork),
			p2:       negtypes.NewPortInfoMap(namespace1, name1, types.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: port1, TargetPort: targetPort1}, negtypes.SvcPortTuple{Port: port2, TargetPort: targetPort2}), namer, true, nil, defaultNetwork),
			expectP1: negtypes.PortInfoMap{},
			expectP2: negtypes.PortInfoMap{},
		},
		{
			desc:     "difference in port name and readiness gate",
			p1:       negtypes.NewPortInfoMap(namespace1, name1, types.NewSvcPortTupleSet(negtypes.SvcPortTuple{Name: portName1, Port: port1, TargetPort: targetPort1}, negtypes.SvcPortTuple{Port: port2, TargetPort: targetPort2}), namer, false, nil, defaultNetwork),
			p2:       negtypes.NewPortInfoMap(namespace1, name1, types.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: port1, TargetPort: targetPort1}, negtypes.SvcPortTuple{Port: port2, TargetPort: targetPort2}), namer, true, nil, defaultNetwork),
			expectP1: negtypes.NewPortInfoMap(namespace1, name1, types.NewSvcPortTupleSet(negtypes.SvcPortTuple{Name: portName1, Port: port1, TargetPort: targetPort1}), namer, false, nil, defaultNetwork),
			expectP2: negtypes.NewPortInfoMap(namespace1, name1, types.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: port1, TargetPort: targetPort1}), namer, true, nil, defaultNetwork),
		},
		{
			desc:     "difference in neg name",
			p1:       negtypes.NewPortInfoMap(namespace1, name1, types.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: port1, TargetPort: targetPort1}, negtypes.SvcPortTuple{Port: port2, TargetPort: targetPort2}), namer, false, map[negtypes.SvcPortTuple]string{{Port: port1, TargetPort: targetPort1}: negName1}, defaultNetwork),
			p2:       negtypes.NewPortInfoMap(namespace1, name1, types.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: port1, TargetPort: targetPort1}, negtypes.SvcPortTuple{Port: port2, TargetPort: targetPort2}), namer, true, nil, defaultNetwork),
			expectP1: negtypes.NewPortInfoMap(namespace1, name1, types.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: port1, TargetPort: targetPort1}), namer, false, map[negtypes.SvcPortTuple]string{{Port: port1, TargetPort: targetPort1}: negName1}, defaultNetwork),
			expectP2: negtypes.NewPortInfoMap(namespace1, name1, types.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: port1, TargetPort: targetPort1}), namer, true, nil, defaultNetwork),
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			manager.removeCommonPorts(tc.p1, tc.p2)

			if !reflect.DeepEqual(tc.p1, tc.expectP1) {
				t.Errorf("Expect p1 to be %v, but got %v", tc.expectP1, tc.p1)
			}

			if !reflect.DeepEqual(tc.p2, tc.expectP2) {
				t.Errorf("Expect p2 to be %v, but got %v", tc.expectP2, tc.p2)
			}
		})

	}
}

func TestNegCRCreations(t *testing.T) {
	t.Parallel()
	manager, _, _, err := NewTestSyncerManager(fake.NewSimpleClientset())
	if err != nil {
		t.Fatalf("failed to create test syncer manager: %v", err)
	}
	svcNegClient := manager.svcNegClient
	namer := manager.namer

	svcName := "n1"
	svcNamespace := "ns1"
	customNegName := "neg-name"
	var svcUID apitypes.UID = "svc-uid"
	svc := &v1.Service{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Service",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: svcNamespace,
			Name:      svcName,
		},
	}
	svc.SetUID(svcUID)
	if err := manager.serviceLister.Add(svc); err != nil {
		t.Errorf("failed to add sample service to service store: %s", err)
	}

	expectedPortInfoMap := negtypes.NewPortInfoMap(svcNamespace, svcName, types.NewSvcPortTupleSet(
		negtypes.SvcPortTuple{Port: port1, TargetPort: targetPort1},
		negtypes.SvcPortTuple{Port: port2, TargetPort: targetPort2}), namer, false, map[negtypes.SvcPortTuple]string{{Port: port1, TargetPort: targetPort1}: customNegName}, defaultNetwork)

	if _, _, err := manager.EnsureSyncers(svcNamespace, svcName, expectedPortInfoMap); err != nil {
		t.Errorf("failed to ensure syncer %s/%s-%v: %v", svcNamespace, svcName, expectedPortInfoMap, err)
	}

	// validate portInfo
	if len(manager.svcPortMap) != 1 {
		t.Errorf("manager should have one service has %d", len(manager.svcPortMap))
	}

	svcKey := serviceKey{namespace: svcNamespace, name: svcName}
	if portInfoMap, svcFound := manager.svcPortMap[svcKey]; svcFound {
		for key, expectedInfo := range expectedPortInfoMap {
			if info, portFound := portInfoMap[key]; portFound {
				if info.NegName != expectedInfo.NegName {
					t.Errorf("expected NEG name %q, but got %q", expectedInfo.NegName, info.NegName)
				}

				if info.PortTuple.Port == port1 && info.NegName != customNegName {
					t.Errorf("expected Neg name for port %d, to be %s, but was %s", port1, customNegName, info.NegName)
				}
			} else {
				t.Errorf("expected port %d of service %q to be registered", key.ServicePort, svcKey.Key())
			}

			neg, err := svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(svcKey.namespace).Get(context2.TODO(), expectedInfo.NegName, metav1.GetOptions{})
			if err != nil {
				t.Errorf("error getting neg from neg client: %s", err)
			}
			checkNegCR(t, neg, svcKey, svcUID, expectedInfo)
		}

	} else {
		t.Errorf("expect service key %q to be registered", svcKey.Key())
	}

	rebuildSvcNegCache(t, manager, svcNegClient, svcNamespace)
	// Second call of EnsureSyncers shouldn't cause any changes or errors
	if _, _, err := manager.EnsureSyncers(svcNamespace, svcName, expectedPortInfoMap); err != nil {
		t.Errorf("failed to ensure syncer after creating %s/%s-%v: %v", svcNamespace, svcName, expectedPortInfoMap, err)
	}

	for _, expectedInfo := range expectedPortInfoMap {
		neg, err := svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(svcKey.namespace).Get(context2.TODO(), expectedInfo.NegName, metav1.GetOptions{})
		if err != nil {
			t.Errorf("error getting neg from neg client: %s", err)
			continue
		}
		checkNegCR(t, neg, svcKey, svcUID, expectedInfo)
	}

	// Delete Neg CRs
	for _, expectedInfo := range expectedPortInfoMap {
		err := svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(namespace1).Delete(context2.TODO(), expectedInfo.NegName, metav1.DeleteOptions{})
		if err != nil {
			t.Errorf("error deleting neg from neg client: %s", err)
			continue
		}
	}

	rebuildSvcNegCache(t, manager, svcNegClient, svcNamespace)
	// EnsureSyncers should recreate the deleted CRs
	if _, _, err := manager.EnsureSyncers(svcNamespace, svcName, expectedPortInfoMap); err != nil {
		t.Errorf("failed to ensure syncer after creating %s/%s-%v: %v", svcNamespace, svcName, expectedPortInfoMap, err)
	}
	rebuildSvcNegCache(t, manager, svcNegClient, svcNamespace)

	for _, expectedInfo := range expectedPortInfoMap {
		neg, err := svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(svcKey.namespace).Get(context2.TODO(), expectedInfo.NegName, metav1.GetOptions{})
		if err != nil {
			t.Errorf("error getting neg from neg client: %s", err)
			continue
		}
		checkNegCR(t, neg, svcKey, svcUID, expectedInfo)
	}

}

func TestNegCRDuplicateCreations(t *testing.T) {
	t.Parallel()

	svc1Name := "svc1"
	svc2Name := "svc2"
	namespace := "ns1"
	customNegName := "neg-name"

	var svc1UID apitypes.UID = "svc-1-uid"
	var svc2UID apitypes.UID = "svc-2-uid"
	svc1 := &v1.Service{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Service",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      svc1Name,
		},
	}
	svc1.SetUID(svc1UID)

	svc2 := svc1.DeepCopy()
	svc2.Name = svc2Name
	svc2.SetUID(svc2UID)

	svcTuple1 := negtypes.SvcPortTuple{Port: port1, TargetPort: targetPort1}
	svcTuple2 := negtypes.SvcPortTuple{Port: port2, TargetPort: targetPort1}

	testCases := []struct {
		desc              string
		svc               *v1.Service
		svcTuple          negtypes.SvcPortTuple
		markedForDeletion bool
		expectErr         bool
		extraLabel        bool
		incorrectLabel    bool
		incorrectSvcUID   bool
		missingLabel      bool
		crExists          bool
		expectUpdate      bool
	}{
		{desc: "no cr exists yet",
			crExists:     false,
			expectUpdate: true,
		},
		{desc: "same service, same port configuration, original cr is not marked for deletion",
			svc:               svc1,
			svcTuple:          svcTuple1,
			markedForDeletion: false,
			expectErr:         false,
			crExists:          true,
			expectUpdate:      false,
		},
		{desc: "same service, same port configuration, original cr and has extra labels",
			svc:               svc1,
			svcTuple:          svcTuple1,
			markedForDeletion: false,
			expectErr:         false,
			extraLabel:        true,
			crExists:          true,
			expectUpdate:      false,
		},
		{desc: "same service, same port configuration, original cr is marked for deletion",
			svc:               svc1,
			svcTuple:          svcTuple1,
			markedForDeletion: true,
			expectErr:         false,
			crExists:          true,
			expectUpdate:      false,
		},
		{desc: "same service, different port configuration, original cr",
			svc:               svc1,
			svcTuple:          svcTuple2,
			markedForDeletion: false,
			expectErr:         true,
			crExists:          true,
			expectUpdate:      false,
		},
		{desc: "different service name",
			svc:               svc2,
			svcTuple:          svcTuple1,
			markedForDeletion: false,
			expectErr:         true,
			crExists:          true,
			expectUpdate:      false,
		},
		{desc: "same service, same port config, incorrect svcUID",
			svc:               svc1,
			svcTuple:          svcTuple1,
			markedForDeletion: false,
			incorrectSvcUID:   true,
			expectErr:         false,
			crExists:          true,
			expectUpdate:      true,
		},
		{desc: "same service, same port config, incorrect label",
			svc:               svc1,
			svcTuple:          svcTuple1,
			markedForDeletion: false,
			incorrectLabel:    true,
			expectErr:         true,
			crExists:          true,
			expectUpdate:      false,
		},
		{desc: "same service, same port config, missing label",
			svc:               svc1,
			svcTuple:          svcTuple1,
			markedForDeletion: false,
			missingLabel:      true,
			expectErr:         false,
			crExists:          true,
			expectUpdate:      true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			manager, _, _, err := NewTestSyncerManager(fake.NewSimpleClientset())
			if err != nil {
				t.Fatalf("failed to create test syncer manager: %v", err)
			}
			svcNegClient := manager.svcNegClient

			namer := manager.namer

			var testNeg negv1beta1.ServiceNetworkEndpointGroup
			if tc.crExists {
				if err := manager.serviceLister.Add(tc.svc); err != nil {
					t.Errorf("failed to add original service to service store: %s", err)
				}
				svcKey := serviceKey{namespace: namespace, name: tc.svc.Name}
				portInfo := negtypes.PortInfo{PortTuple: tc.svcTuple, NegName: customNegName}
				testNeg = createNegCR(tc.svc, svcKey, portInfo)
				if tc.markedForDeletion {
					deletionTS := metav1.Now()
					testNeg.SetDeletionTimestamp(&deletionTS)
				}

				if tc.extraLabel {
					testNeg.Labels["extra-label"] = "extra-value"
				}

				if tc.incorrectLabel {
					testNeg.Labels[negtypes.NegCRManagedByKey] = "wrong-value"
				}

				if tc.missingLabel {
					delete(testNeg.Labels, negtypes.NegCRManagedByKey)
				}

				if tc.incorrectSvcUID {
					testNeg.OwnerReferences = append(testNeg.OwnerReferences, metav1.OwnerReference{UID: "extra-uid"})
				}

				_, err := svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(namespace1).Create(context2.TODO(), &testNeg, metav1.CreateOptions{})
				if err != nil {
					t.Errorf("error creating test neg")
				}
			}

			if err := manager.serviceLister.Add(svc1); err != nil {
				t.Errorf("failed to add sample service to service store: %s", err)
			}

			portInfoMap := negtypes.NewPortInfoMap(namespace, svc1.Name, types.NewSvcPortTupleSet(svcTuple1), namer, false, map[negtypes.SvcPortTuple]string{svcTuple1: customNegName}, defaultNetwork)

			rebuildSvcNegCache(t, manager, manager.svcNegClient, namespace)
			_, _, err = manager.EnsureSyncers(namespace, svc1.Name, portInfoMap)
			if tc.expectErr && err == nil {
				t.Errorf("expected error when ensuring syncer %s/%s %+v", namespace, svc1.Name, portInfoMap)
			} else if !tc.expectErr && err != nil {
				t.Errorf("unexpected error when ensuring syncer %s/%s %+v: %s", namespace, svc1.Name, portInfoMap, err)
			}

			negs, err := svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(namespace).List(context2.TODO(), metav1.ListOptions{})
			if len(negs.Items) != 1 {
				t.Errorf("expected to retrieve one negs, retrieved %d", len(negs.Items))
			}

			if !tc.expectUpdate {
				// If errored or if neg cr is already correct, no update should occur
				if !reflect.DeepEqual(testNeg, negs.Items[0]) {
					t.Errorf("test neg should not have been updated")
				}
			} else {
				svcKey := serviceKey{namespace: namespace, name: svc1Name}
				portInfo := portInfoMap[negtypes.PortInfoMapKey{ServicePort: svcTuple1.Port}]
				checkNegCR(t, &negs.Items[0], svcKey, svc1.UID, portInfo)
				// If update was unnecessary, the resource version should not change.
				// If update was necessary, the same CR should be used for an update so the resource
				// version should be unchanged. API server will change resource version.
				if negs.Items[0].ResourceVersion != testNeg.ResourceVersion {
					t.Errorf("neg resource version should not be updated")
				}
			}

			// make sure there is no leaking go routine
			manager.StopSyncer(namespace, svc1Name)
		})
	}
}

func TestNegCRDeletions(t *testing.T) {
	t.Parallel()
	svcName := "n1"
	svcNamespace := "ns1"
	customNegName := "neg-name"
	svcKey := serviceKey{namespace: svcNamespace, name: svcName}
	var svcUID apitypes.UID = "svc-uid"
	svc := &v1.Service{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Service",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: svcNamespace,
			Name:      svcName,
		},
	}
	svc.SetUID(svcUID)

	testCases := []struct {
		desc          string
		negsExist     bool
		hasDeletionTS bool
	}{
		{
			desc:          "negs exist, no deletion timestamp, remove desired ports",
			negsExist:     true,
			hasDeletionTS: false,
		},
		{
			desc:          "negs already have deletion timestamp, remove desired ports",
			negsExist:     true,
			hasDeletionTS: true,
		},
		{
			desc:          "negs don't exist, remove desired ports",
			negsExist:     false,
			hasDeletionTS: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			manager, _, _, err := NewTestSyncerManager(fake.NewSimpleClientset())
			if err != nil {
				t.Fatalf("failed to create test syncer manager: %v", err)
			}
			svcNegClient := manager.svcNegClient

			if err := manager.serviceLister.Add(svc); err != nil {
				t.Errorf("failed to add sample service to service store: %s", err)
			}

			// set up manager current state before deleting
			namer := manager.namer
			expectedPortInfoMap := negtypes.NewPortInfoMap(svcNamespace, svcName, types.NewSvcPortTupleSet(
				negtypes.SvcPortTuple{Port: port1, TargetPort: targetPort1},
				negtypes.SvcPortTuple{Port: port2, TargetPort: targetPort2}), namer, false, map[negtypes.SvcPortTuple]string{{Port: port1, TargetPort: targetPort1}: customNegName}, defaultNetwork)

			svcPortMap := map[serviceKey]negtypes.PortInfoMap{
				{namespace: svcNamespace, name: svcName}: expectedPortInfoMap,
			}
			manager.svcPortMap = svcPortMap

			var deletionTS metav1.Time
			if tc.hasDeletionTS {
				deletionTS = metav1.Now()
			}

			if tc.negsExist {
				for _, portInfo := range expectedPortInfoMap {
					neg := createNegCR(svc, svcKey, portInfo)
					if tc.hasDeletionTS {
						neg.SetDeletionTimestamp(&deletionTS)
					}
					manager.svcNegLister.Add(&neg)
					if _, err := svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(svcKey.namespace).Create(context2.TODO(), &neg, metav1.CreateOptions{}); err != nil {
						t.Errorf("failed adding neg %s to fake neg client: %s", portInfo.NegName, err)
					}
				}
			}

			if _, _, err := manager.EnsureSyncers(svcNamespace, svcName, nil); err != nil {

				t.Errorf("unexpected error when deleting negs: %s", err)
			}

			negs, err := svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(svcKey.namespace).List(context2.TODO(), metav1.ListOptions{})
			if err != nil {
				t.Errorf("error retrieving negs : %s", err)
			}

			if tc.hasDeletionTS {
				if len(negs.Items) != 2 {
					t.Errorf("expected to retrieve two neg, retrieved %d", len(negs.Items))
				}

				for _, neg := range negs.Items {
					if tc.hasDeletionTS && !neg.GetDeletionTimestamp().Equal(&deletionTS) {
						t.Errorf("Expected neg cr %s deletion timestamp to be unchanged", neg.Name)
					} else if !tc.hasDeletionTS && neg.GetDeletionTimestamp().IsZero() {
						t.Errorf("Expected neg cr %s deletion timestamp to be set", neg.Name)
					}
				}
				//clear all existing neg CRs
				for _, portInfo := range expectedPortInfoMap {
					if err = svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(svcKey.namespace).Delete(context2.TODO(), portInfo.NegName, metav1.DeleteOptions{}); err != nil {
						t.Errorf("failed deleting neg %s in fake neg client: %s", portInfo.NegName, err)
					}
				}
			} else {
				if len(negs.Items) != 0 {
					t.Errorf("expected to retrieve zero negs, retrieved %d", len(negs.Items))
				}
			}
			//ensure all goroutines are stopped
			manager.StopSyncer(svcNamespace, svcName)
		})
	}
}

func TestGarbageCollectionNegCrdEnabled(t *testing.T) {
	t.Parallel()

	svc := &v1.Service{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Service",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testServiceNamespace,
			Name:      testServiceName,
		},
	}
	svc.SetUID("svc-uid")
	port80 := int32(80)
	zones := []string{negtypes.TestZone1, negtypes.TestZone2}

	matchingDesc := utils.StandardNEGDescription{
		ClusterUID:  KubeSystemUID,
		Namespace:   testServiceNamespace,
		ServiceName: testServiceName,
		Port:        fmt.Sprintf("%v", port80),
	}

	wrongDesc := utils.StandardNEGDescription{
		ClusterUID:  "another-cluster",
		Namespace:   "another-namespace",
		ServiceName: "another-svc",
		Port:        "another-port",
	}

	testCases := []struct {
		desc                 string
		negsExist            bool
		markedForDeletion    bool
		desiredConfig        bool
		emptyNegRefList      bool
		negDesc              string
		malformedNegSelflink bool
		selflinkWithoutName  bool
		expectNegGC          bool
		expectCrGC           bool
		expectErr            bool
		negGCError           error
		negGCErrorZone       []string
		negCrGCError         error
		expectedNegCount     int

		// expectGenNamedNegGC indicates that the Neg GC only occurs if using a generated name
		// expectNegGC will take precedence over this value
		expectGenNamedNegGC bool
	}{
		{desc: "neg config not in svcPortMap, marked for deletion",
			negsExist:         true,
			markedForDeletion: true,
			expectNegGC:       true,
			expectCrGC:        true,
			negDesc:           matchingDesc.String(),
		},
		{desc: "neg config not in svcPortMap",
			negsExist:         true,
			markedForDeletion: false,
			expectNegGC:       true,
			expectCrGC:        true,
			negDesc:           matchingDesc.String(),
		},
		{desc: "neg config not in svcPortMap, marked for deletion, empty neg list",
			negsExist:         true,
			markedForDeletion: true,
			emptyNegRefList:   true,
			expectNegGC:       true,
			expectCrGC:        true,
			negDesc:           matchingDesc.String(),
		},
		{desc: "neg config not in svcPortMap, empty neg list",
			negsExist:         true,
			markedForDeletion: false,
			emptyNegRefList:   true,
			expectNegGC:       true,
			expectCrGC:        true,
			negDesc:           matchingDesc.String(),
		},
		{desc: "neg config not in svcPortMap, malformed neg selflink",
			negsExist:            true,
			markedForDeletion:    false,
			malformedNegSelflink: true,
			emptyNegRefList:      false,
			expectNegGC:          true,
			expectCrGC:           true,
			expectErr:            true,
			negDesc:              matchingDesc.String(),
		},
		{desc: "neg config not in svcPortMap, neg selflink without resource name",
			negsExist:           true,
			markedForDeletion:   false,
			selflinkWithoutName: true,
			expectNegGC:         true,
			expectCrGC:          true,
			expectErr:           true,
			negDesc:             matchingDesc.String(),
		},
		{desc: "neg config not in svcPortMap, empty neg list, neg has matching description",
			negsExist:         true,
			markedForDeletion: false,
			emptyNegRefList:   true,
			expectNegGC:       true,
			expectCrGC:        true,
			negDesc:           matchingDesc.String(),
		},
		{desc: "neg config not in svcPortMap, empty neg list, neg does not have matching description",
			negsExist:         true,
			markedForDeletion: false,
			emptyNegRefList:   true,
			expectNegGC:       false,
			expectCrGC:        true,
			negDesc:           wrongDesc.String(),
			expectedNegCount:  2,
		},
		{desc: "neg config not in svcPortMap, empty neg list, neg has empty description",
			negsExist:           true,
			markedForDeletion:   false,
			emptyNegRefList:     true,
			expectGenNamedNegGC: true,
			expectCrGC:          true,
			negDesc:             "",
			expectedNegCount:    2,
		},
		{desc: "neg config in svcPortMap, marked for deletion",
			negsExist:         true,
			markedForDeletion: true,
			desiredConfig:     true,
			expectNegGC:       false,
			expectCrGC:        false,
			expectedNegCount:  2,
		},
		{desc: "neg config in svcPortMap",
			negsExist:         true,
			markedForDeletion: false,
			desiredConfig:     true,
			expectNegGC:       false,
			expectCrGC:        false,
			expectedNegCount:  2,
		},
		{desc: "negs don't exist, config not in svcPortMap",
			negsExist:         false,
			markedForDeletion: false,
			expectCrGC:        true,
		},
		{desc: "negs don't exist, config not in svcPortMap, marked for deletion",
			negsExist:         false,
			markedForDeletion: true,
			expectCrGC:        true,
		},
		{desc: "400 Bad Request error during neg gc, config not in svcPortMap",
			negsExist:         false,
			markedForDeletion: true,
			expectCrGC:        true,
			expectErr:         false,
			negGCError:        &googleapi.Error{Code: http.StatusBadRequest},
			negGCErrorZone:    []string{negtypes.TestZone1, negtypes.TestZone2},
			negDesc:           matchingDesc.String(),
		},
		{desc: "error on all NEG deletions during neg gc, config not in svcPortMap, NEG CR should still have all NEG ref",
			negsExist:         true,
			markedForDeletion: true,
			expectCrGC:        true,
			expectErr:         true,
			negGCError:        fmt.Errorf("neg-gc-error"),
			negGCErrorZone:    []string{negtypes.TestZone1, negtypes.TestZone2},
			negDesc:           matchingDesc.String(),
			expectedNegCount:  2,
		},
		{desc: "error on one NEG deletion during neg gc, config not in svcPortMap, NEG CR should not have the deleted NEG ref",
			negsExist:         true,
			markedForDeletion: true,
			expectCrGC:        true,
			expectErr:         true,
			negGCError:        fmt.Errorf("neg-gc-error"),
			negGCErrorZone:    []string{negtypes.TestZone1},
			negDesc:           matchingDesc.String(),
			expectedNegCount:  1,
		},
		{desc: "error when deleting NEG CR during neg gc, config not in svcPortMap, NEG CR should not have any stale NEG ref",
			negsExist:         true,
			markedForDeletion: false, // Make sure deletion timestamp is not set so we will trigger error when delete NEG CR
			expectErr:         true,
			expectCrGC:        false, // NEG CR deletion should fail due to error from deletion API call
			negCrGCError:      fmt.Errorf("neg-cr-gc-error"),
			negDesc:           matchingDesc.String(),
			expectedNegCount:  0,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			for _, customName := range []bool{true, false} {
				for _, networkEndpointType := range []negtypes.NetworkEndpointType{negtypes.VmIpPortEndpointType, negtypes.NonGCPPrivateEndpointType, negtypes.VmIpEndpointType} {

					kubeClient := fake.NewSimpleClientset()
					manager, testCloud, _, err := NewTestSyncerManager(kubeClient)
					if err != nil {
						t.Fatalf("failed to create test syncer manager: %v", err)
					}
					svcNegClient := manager.svcNegClient

					if tc.negCrGCError != nil {
						svcNegClientFake := svcNegClient.(*negfake.Clientset)
						svcNegClientFake.PrependReactor("delete", "servicenetworkendpointgroups", func(action k8stesting.Action) (handled bool, ret runtime.Object, err error) {
							return true, &negv1beta1.ServiceNetworkEndpointGroup{}, tc.negCrGCError
						})
					}

					manager.serviceLister.Add(svc)
					fakeNegCloud := manager.cloud

					version := meta.VersionGA
					if networkEndpointType == negtypes.VmIpEndpointType {
						version = meta.VersionAlpha
					}

					// Create NEG to be GC'ed
					negName := manager.namer.NEG("test", "test", port80)
					if customName {
						negName = "test"
					}

					for _, zone := range zones {
						fakeNegCloud.CreateNetworkEndpointGroup(&composite.NetworkEndpointGroup{
							Version:             version,
							Name:                negName,
							NetworkEndpointType: string(networkEndpointType),
							Description:         tc.negDesc,
						}, zone, klog.TODO())
					}

					gcPortInfo := negtypes.PortInfo{PortTuple: negtypes.SvcPortTuple{Port: port80}, NegName: negName}
					cr := createNegCR(svc, serviceKey{namespace: testServiceNamespace, name: testServiceName}, gcPortInfo)
					if tc.markedForDeletion {
						now := metav1.Now()
						cr.SetDeletionTimestamp(&now)
					}

					if !tc.emptyNegRefList {
						if !tc.malformedNegSelflink {
							cr.Status.NetworkEndpointGroups = getNegObjectRefs(t, fakeNegCloud, zones, negName, version)
						} else {
							cr.Status.NetworkEndpointGroups = []negv1beta1.NegObjectReference{{SelfLink: ""}}
						}
					}
					if tc.selflinkWithoutName {
						// A project URL is parsed without an error, but has no resource name.
						projectRef := negv1beta1.NegObjectReference{SelfLink: "https://www.googleapis.com/compute/v1/projects/test-project"}
						cr.Status.NetworkEndpointGroups = append([]negv1beta1.NegObjectReference{projectRef}, cr.Status.NetworkEndpointGroups...)
					}

					if _, err := manager.svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(cr.Namespace).Create(context2.TODO(), &cr, metav1.CreateOptions{}); err != nil {
						t.Fatalf("failed to create neg cr: %v", err)
					}

					crs := getNegCRs(t, svcNegClient, testServiceNamespace)
					populateSvcNegCache(t, manager, svcNegClient, testServiceNamespace)

					if tc.desiredConfig {
						// Add config to svc map
						serviceKey := getServiceKey(testServiceNamespace, testServiceName)
						ports := make(negtypes.PortInfoMap)
						ports[negtypes.PortInfoMapKey{ServicePort: port80}] = gcPortInfo

						manager.svcPortMap[serviceKey] = ports
					}

					if !tc.negsExist {
						for _, zone := range []string{negtypes.TestZone1, negtypes.TestZone2} {
							fakeNegCloud.DeleteNetworkEndpointGroup(negName, zone, version, klog.TODO())
						}
					}

					if tc.negGCError != nil {
						mockCloud := testCloud.Compute().(*cloud.MockGCE)
						mockNEG := mockCloud.NetworkEndpointGroups().(*cloud.MockNetworkEndpointGroups)

						for _, zone := range tc.negGCErrorZone {
							mockNEG.DeleteError[*meta.ZonalKey(negName, zone)] = tc.negGCError
						}
					}

					err = manager.GC()
					if !tc.expectErr && err != nil {
						t.Fatalf("failed to GC: %v", err)
					}
					if tc.expectErr && err == nil {
						t.Errorf("expected GC to error")
					}

					negs, err := fakeNegCloud.AggregatedListNetworkEndpointGroup(version, klog.TODO())
					if err != nil {
						t.Errorf("failed getting negs from cloud: %s", err)
					}

					numExistingNegs := checkForNegs(negs, negName)

					expectNegGC := tc.expectNegGC || (tc.expectGenNamedNegGC && !customName)
					if tc.negsExist && expectNegGC && numExistingNegs != 0 {
						t.Errorf("expected negs to be GCed, but found %d", numExistingNegs)
					}
					if tc.negsExist && !expectNegGC && numExistingNegs != tc.expectedNegCount {
						t.Errorf("expected %d negs in the cloud, but found %d", tc.expectedNegCount, numExistingNegs)
					}

					crs = getNegCRs(t, svcNegClient, testServiceNamespace)
					crDeleted := checkForNegCRDeletion(crs, negName)

					if tc.expectCrGC && !crDeleted {
						t.Errorf("expected neg %s to be deleted", negName)
					}
					if !tc.expectCrGC && crDeleted && !tc.markedForDeletion {
						t.Errorf("expected neg %s to not be deleted", negName)
					}

					if !tc.expectCrGC && !crDeleted && tc.negCrGCError == nil {
						if len(crs[0].Status.NetworkEndpointGroups) != tc.expectedNegCount {
							t.Errorf("SvcNeg CR contains %d Negs, expected %d", len(crs[0].Status.NetworkEndpointGroups), tc.expectedNegCount)
						}
					}
				}
			}
		})
	}
}

func TestGarbageCollectTBDNegs(t *testing.T) {
	svc := &v1.Service{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Service",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testServiceNamespace,
			Name:      testServiceName,
			UID:       "svc-uid",
		},
	}
	port80 := int32(80)
	matchingDesc := utils.StandardNEGDescription{
		ClusterUID:  KubeSystemUID,
		Namespace:   testServiceNamespace,
		ServiceName: testServiceName,
		Port:        fmt.Sprintf("%v", port80),
	}

	defaultNegName := "default-neg-name"
	defaultNeg := &composite.NetworkEndpointGroup{
		Version:     meta.VersionGA,
		Name:        defaultNegName,
		Description: matchingDesc.String(),
		Zone:        negtypes.TestZone1,
	}
	tbdNegName := "tbd-neg-name"
	tbdNeg := &composite.NetworkEndpointGroup{
		Version:     meta.VersionGA,
		Name:        tbdNegName,
		Description: matchingDesc.String(),
		Zone:        negtypes.TestZone1,
	}

	testcases := []struct {
		desc               string
		negDesired         bool
		activeNegs         []*composite.NetworkEndpointGroup
		tbdNegs            []*composite.NetworkEndpointGroup
		expectedActiveNegs []*composite.NetworkEndpointGroup
		expectedTBDNegs    []*composite.NetworkEndpointGroup
		negGCError         error
		// if expectCR is true, then we expect that the NEG CR was not deleted
		expectCR bool
	}{
		{
			desc:               "neg is desired, no TBD Negs",
			negDesired:         true,
			activeNegs:         []*composite.NetworkEndpointGroup{defaultNeg},
			expectedActiveNegs: []*composite.NetworkEndpointGroup{defaultNeg},
			expectCR:           true,
		},
		{
			desc:               "neg is desired, has TBD Negs",
			negDesired:         true,
			activeNegs:         []*composite.NetworkEndpointGroup{defaultNeg},
			tbdNegs:            []*composite.NetworkEndpointGroup{tbdNeg},
			expectedActiveNegs: []*composite.NetworkEndpointGroup{defaultNeg},
			expectCR:           true,
		},
		{
			desc:               "neg is desired, has TBD Negs, but fails deletion",
			negDesired:         true,
			activeNegs:         []*composite.NetworkEndpointGroup{defaultNeg},
			tbdNegs:            []*composite.NetworkEndpointGroup{tbdNeg},
			expectedActiveNegs: []*composite.NetworkEndpointGroup{defaultNeg},
			expectedTBDNegs:    []*composite.NetworkEndpointGroup{tbdNeg},
			negGCError:         fmt.Errorf("neg-in-use"),
			expectCR:           true,
		},
		{
			desc:       "neg is not desired",
			negDesired: false,
			activeNegs: []*composite.NetworkEndpointGroup{defaultNeg},
			tbdNegs:    []*composite.NetworkEndpointGroup{tbdNeg},
		},
	}

	for _, tc := range testcases {
		t.Run(tc.desc, func(t *testing.T) {
			kubeClient := fake.NewSimpleClientset()
			manager, testCloud, _, err := NewTestSyncerManager(kubeClient)
			fakeNegCloud := manager.cloud
			if err != nil {
				t.Fatalf("failed to create test syncer manager: %v", err)
			}

			var negRefs []negv1beta1.NegObjectReference
			for _, negRes := range tc.activeNegs {
				err := fakeNegCloud.CreateNetworkEndpointGroup(negRes, negRes.Zone, klog.TODO())
				if err != nil {
					t.Fatalf("failed to create neg: %s", err)
				}
				negRefs = append(negRefs, getNegObjectRefsWithState(t, fakeNegCloud, []string{negRes.Zone}, negRes.Name, meta.VersionGA, negv1beta1.ActiveState)...)
			}
			for _, negRes := range tc.tbdNegs {
				err := fakeNegCloud.CreateNetworkEndpointGroup(negRes, negRes.Zone, klog.TODO())
				if err != nil {
					t.Fatalf("failed to create neg: %s", err)
				}
				negRefs = append(negRefs, getNegObjectRefsWithState(t, fakeNegCloud, []string{negRes.Zone}, negRes.Name, meta.VersionGA, negv1beta1.ToBeDeletedState)...)
			}

			gcPortInfo := negtypes.PortInfo{PortTuple: negtypes.SvcPortTuple{Port: port80}, NegName: defaultNegName}
			cr := createNegCR(svc, serviceKey{namespace: svc.Namespace, name: svc.Name}, gcPortInfo)
			cr.Status.NetworkEndpointGroups = negRefs

			if tc.negDesired {
				manager.serviceLister.Add(svc)
				// Create and Update manager svcPortMap to indicate Service is desired
				portMap := make(types.PortInfoMap)
				portMap[negtypes.PortInfoMapKey{ServicePort: port80}] = gcPortInfo
				svcKey := serviceKey{namespace: svc.Namespace, name: svc.Name}
				manager.svcPortMap[svcKey] = portMap
			}

			if _, err := manager.svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(cr.Namespace).Create(context2.TODO(), &cr, metav1.CreateOptions{}); err != nil {
				t.Fatalf("failed to create neg cr: %v", err)
			}
			populateSvcNegCache(t, manager, manager.svcNegClient, cr.Namespace)

			if tc.negGCError != nil {
				mockCloud := testCloud.Compute().(*cloud.MockGCE)
				mockNEG := mockCloud.NetworkEndpointGroups().(*cloud.MockNetworkEndpointGroups)

				mockNEG.DeleteError[*meta.ZonalKey(tbdNegName, negtypes.TestZone1)] = tc.negGCError
			}

			err = manager.GC()
			if tc.negGCError == nil && err != nil {
				t.Fatalf("failed to GC: %v", err)
			}
			if tc.negGCError != nil && err == nil {
				t.Errorf("expected GC to error")
			}

			negs, err := fakeNegCloud.AggregatedListNetworkEndpointGroup(meta.VersionGA, klog.TODO())
			if err != nil {
				t.Errorf("failed getting negs from cloud: %s", err)
			}

			expectedNegCount := len(tc.expectedActiveNegs) + len(tc.expectedTBDNegs)

			if len(negs) != expectedNegCount {
				t.Errorf("got %d NEGs, expected %d Negs", len(negs), expectedNegCount)
			}

			var expectedNegRefs []negv1beta1.NegObjectReference
			for _, negRes := range tc.expectedActiveNegs {
				count := checkForNegs(negs, negRes.Name)
				if count != 1 {
					t.Errorf("got %d NEGs with name %s, expected only 1 Neg", count, negRes.Name)
				}

				expectedNegRefs = append(expectedNegRefs, getNegObjectRefsWithState(t, fakeNegCloud, []string{negRes.Zone}, negRes.Name, meta.VersionGA, negv1beta1.ActiveState)...)
			}
			for _, negRes := range tc.expectedTBDNegs {
				count := checkForNegs(negs, negRes.Name)
				if count != 1 {
					t.Errorf("got %d NEGs with name %s, expected only 1 Neg", count, negRes.Name)
				}

				expectedNegRefs = append(expectedNegRefs, getNegObjectRefsWithState(t, fakeNegCloud, []string{negRes.Zone}, negRes.Name, meta.VersionGA, negv1beta1.ToBeDeletedState)...)
			}

			updatedCR, err := manager.svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(svc.Namespace).Get(context2.TODO(), cr.Name, metav1.GetOptions{})
			if tc.expectCR && err != nil {
				t.Errorf("failed to get neg cr: %s", err)
			} else if !tc.expectCR && err == nil {
				t.Error("expected no CR, but recieved no error")
			}

			if updatedCR == nil {
				return
			}

			if diff := cmp.Diff(updatedCR.Status.NetworkEndpointGroups, expectedNegRefs); diff != "" {
				t.Errorf("Unexpected neg refs. (got-, want+): %s", diff)
			}
		})
	}
}

func TestSyncNodesConditions(t *testing.T) {
	testcases := []struct {
		desc          string
		syncerStopped bool
		negType       negtypes.NetworkEndpointType
		expectSync    bool
		addZones      map[string][]string
		deleteZones   []string
	}{
		{
			desc:       "vm ip port neg, zones added",
			expectSync: true,
			negType:    negtypes.VmIpPortEndpointType,
			addZones: map[string][]string{
				"zoneA": {"added-instance"},
			},
		},
		{
			desc:        "vm ip port neg, zones deleted",
			expectSync:  true,
			negType:     negtypes.VmIpPortEndpointType,
			deleteZones: []string{"zone1"},
		},
		{
			desc:       "vm ip port neg, zones are the same",
			expectSync: false,
			negType:    negtypes.VmIpPortEndpointType,
		},
		{
			desc:       "vm ip neg, should always sync on any node change",
			expectSync: true,
			negType:    negtypes.VmIpEndpointType,
		},
		{
			desc:       "vm ip neg, zones added",
			expectSync: true,
			negType:    negtypes.VmIpEndpointType,
			addZones: map[string][]string{
				"zoneA": {"added-instance"},
			},
		},
		{
			desc:        "vm ip neg, zones deleted",
			expectSync:  true,
			negType:     negtypes.VmIpEndpointType,
			deleteZones: []string{"zone1"},
		},
		{
			desc:       "vm ip neg, zones are the same",
			expectSync: true,
			negType:    negtypes.VmIpEndpointType,
		},
		{
			desc:          "vm ip neg syncer is stopped",
			expectSync:    false,
			syncerStopped: true,
			negType:       negtypes.VmIpEndpointType,
		},
		{
			desc:          "vm ip port neg syncer is stopped",
			expectSync:    false,
			syncerStopped: true,
			negType:       negtypes.VmIpPortEndpointType,
			deleteZones:   []string{"zone1"},
		},
	}

	for _, tc := range testcases {
		t.Run(tc.desc, func(t *testing.T) {
			syncCalled := false
			syncFunc := func() bool {
				syncCalled = true
				return false
			}

			manager, _, _, err := NewTestSyncerManager(fake.NewSimpleClientset())
			if err != nil {
				t.Fatalf("failed to create test syncer manager: %v", err)
			}

			syncer := &fakeSyncer{
				isStopped: tc.syncerStopped,
				syncFunc:  syncFunc,
			}
			key := negtypes.NegSyncerKey{
				NegType: tc.negType,
			}
			manager.syncerMap = map[negtypes.NegSyncerKey]negtypes.NegSyncer{
				key: syncer,
			}
			fakeZoneGetter := manager.zoneGetter
			for zone, instances := range tc.addZones {
				// Add a node in the zone to add a new zone to the ZoneGetter.
				err := zonegetter.AddFakeNodes(fakeZoneGetter, zone, instances...)
				if err != nil {
					t.Errorf("failed to add zone: %s", err)
				}
			}

			for _, zone := range tc.deleteZones {
				zonegetter.DeleteFakeNodesInZone(t, zone, fakeZoneGetter)
			}

			manager.SyncNodes()
			if syncCalled != tc.expectSync {
				t.Errorf("syncCalled is %t, expected %t", syncCalled, tc.expectSync)
			}

			if tc.negType == negtypes.VmIpPortEndpointType {
				syncCalled = false
				manager.SyncNodes()
				if syncCalled {
					t.Errorf("no zone change, sync should not have been called again")
				}
			}
		})
	}
}

func TestL4SyncerUpdates(t *testing.T) {
	t.Parallel()

	type trafficPolicy bool
	const local trafficPolicy = true
	const cluster trafficPolicy = false

	// L4 services always use this empty key
	vmIpPortInfoMapKey := negtypes.PortInfoMapKey{}

	testCases := []struct {
		desc              string
		fromLBType        negtypes.L4LBType
		fromTrafficPolicy trafficPolicy
		toLBType          negtypes.L4LBType
		toTrafficPolicy   trafficPolicy
		expectNewSyncer   bool
	}{
		{
			desc:              "ILB cluster to ILB cluster",
			fromLBType:        negtypes.L4InternalLB,
			fromTrafficPolicy: cluster,
			toLBType:          negtypes.L4InternalLB,
			toTrafficPolicy:   cluster,
			expectNewSyncer:   false,
		},
		{
			desc:              "NetLB cluster to NetLB cluster",
			fromLBType:        negtypes.L4ExternalLB,
			fromTrafficPolicy: cluster,
			toLBType:          negtypes.L4ExternalLB,
			toTrafficPolicy:   cluster,
			expectNewSyncer:   false,
		},
		{
			desc:              "NetLB local to NetLB cluster",
			fromLBType:        negtypes.L4ExternalLB,
			fromTrafficPolicy: local,
			toLBType:          negtypes.L4ExternalLB,
			toTrafficPolicy:   cluster,
			expectNewSyncer:   true,
		},
		{
			desc:              "ILB cluster to ILB local",
			fromLBType:        negtypes.L4InternalLB,
			fromTrafficPolicy: cluster,
			toLBType:          negtypes.L4InternalLB,
			toTrafficPolicy:   local,
			expectNewSyncer:   true,
		},
		{
			desc:              "ILB cluster to NetLB cluster",
			fromLBType:        negtypes.L4InternalLB,
			fromTrafficPolicy: cluster,
			toLBType:          negtypes.L4ExternalLB,
			toTrafficPolicy:   cluster,
			expectNewSyncer:   true,
		},
		{
			desc:              "NetLB cluster to ILB cluster",
			fromLBType:        negtypes.L4ExternalLB,
			fromTrafficPolicy: cluster,
			toLBType:          negtypes.L4InternalLB,
			toTrafficPolicy:   cluster,
			expectNewSyncer:   true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {

			manager, _, testContext, err := NewTestSyncerManager(fake.NewSimpleClientset())
			if err != nil {
				t.Fatalf("failed to create test syncer manager: %v", err)
			}
			defer manager.ShutDown()

			svcNamespace := "ns1"
			svcName := "svc1"
			manager.serviceLister.Add(&v1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: svcNamespace, Name: svcName}})

			initialPortInfoMap := negtypes.NewPortInfoMapForVMIPNEG(svcNamespace, svcName, testContext.L4Namer, bool(tc.fromTrafficPolicy), "", defaultNetwork, tc.fromLBType)

			_, _, err = manager.EnsureSyncers(svcNamespace, svcName, initialPortInfoMap)
			if err != nil {
				t.Fatalf("manager.EnsureSyncers() err: %v", err)
			}

			initialSyncer, ok := manager.syncerMap[manager.getSyncerKey(svcNamespace, svcName, vmIpPortInfoMapKey, initialPortInfoMap[vmIpPortInfoMapKey])]
			if !ok {
				t.Errorf("initialSyncer for LB type: %s, local: %v, was not created", tc.fromLBType, tc.fromTrafficPolicy)
			}
			if initialSyncer.IsStopped() {
				t.Errorf("initialSyncer for LB type: %s, local: %v, was expected to be running but is is not", tc.fromLBType, tc.fromTrafficPolicy)
			}

			updatedPortInfoMap := negtypes.NewPortInfoMapForVMIPNEG(svcNamespace, svcName, testContext.L4Namer, bool(tc.toTrafficPolicy), "", defaultNetwork, tc.toLBType)

			rebuildSvcNegCache(t, manager, manager.svcNegClient, svcNamespace)

			_, _, err = manager.EnsureSyncers(svcNamespace, svcName, updatedPortInfoMap)
			if err != nil {
				t.Errorf("manager.EnsureSyncers() err: %v", err)
			}

			updatedSyncer, ok := manager.syncerMap[manager.getSyncerKey(svcNamespace, svcName, vmIpPortInfoMapKey, updatedPortInfoMap[vmIpPortInfoMapKey])]
			if !ok {
				t.Errorf("updatedSyncer for LB type: %s, local: %v, was not created", tc.toLBType, tc.toTrafficPolicy)
			}
			if updatedSyncer.IsStopped() {
				t.Errorf("updatedSyncer for LB type: %s, local: %v, was expected to be running but is is not", tc.toLBType, tc.toTrafficPolicy)
			}
			if tc.expectNewSyncer {
				if !initialSyncer.IsStopped() {
					t.Errorf("initialSyncer for LB type: %s, local: %v,  should not be running anymore", tc.fromLBType, tc.fromTrafficPolicy)
				}
			} else {
				if initialSyncer != updatedSyncer {
					t.Errorf("expected that the syncer would not be recreated but it has been")
				}
			}

			// Test that when the Ports for service are removed we stop the syncers.
			emptyPortInfoMap := negtypes.PortInfoMap{}
			rebuildSvcNegCache(t, manager, manager.svcNegClient, svcNamespace)
			_, _, err = manager.EnsureSyncers(svcNamespace, svcName, emptyPortInfoMap)
			if err != nil {
				t.Errorf("manager.EnsureSyncers() err: %v", err)
			}
			if !initialSyncer.IsStopped() {
				t.Errorf("initialSyncer for LB type: %s, local: %v, should not be running anymore", tc.fromLBType, tc.fromTrafficPolicy)
			}
			if !updatedSyncer.IsStopped() {
				t.Errorf("updatedSyncer for LB type: %s, local: %v, should not be running anymore", tc.toLBType, tc.toTrafficPolicy)
			}
		})
	}
}

type fakeSyncer struct {
	isStopped      bool
	isShuttingDown bool
	syncFunc       func() bool
}

func (s *fakeSyncer) Start() error         { return nil }
func (s *fakeSyncer) Stop()                {}
func (s *fakeSyncer) Sync() bool           { return s.syncFunc() }
func (s *fakeSyncer) IsStopped() bool      { return s.isStopped }
func (s *fakeSyncer) IsShuttingDown() bool { return s.isShuttingDown }

// getNegObjectRefs generates the NegObjectReference list of all negs with the specified negName in the specified zones
func getNegObjectRefs(t *testing.T, cloud negtypes.NetworkEndpointGroupCloud, zones []string, negName string, version meta.Version) []negv1beta1.NegObjectReference {
	return getNegObjectRefsWithState(t, cloud, zones, negName, version, negv1beta1.ActiveState)
}

func getNegObjectRefsWithState(t *testing.T, cloud negtypes.NetworkEndpointGroupCloud, zones []string, negName string, version meta.Version, state negv1beta1.NegState) []negv1beta1.NegObjectReference {
	t.Helper()
	var negRefs []negv1beta1.NegObjectReference
	for _, zone := range zones {
		neg, err := cloud.GetNetworkEndpointGroup(negName, zone, version, klog.TODO())
		if err != nil {
			t.Errorf("failed to get neg %s, from zone %s", negName, zone)
			continue
		}
		negRefs = append(negRefs, negv1beta1.NegObjectReference{
			Id:                  fmt.Sprint(neg.Id),
			SelfLink:            neg.SelfLink,
			NetworkEndpointType: negv1beta1.NetworkEndpointType(neg.NetworkEndpointType),
			State:               state,
		})
	}
	return negRefs
}

// checkForNegs gets the count of neg objects in negs that has the provided negName.
func checkForNegs(negs map[*meta.Key]*composite.NetworkEndpointGroup, negName string) int {
	foundNegs := 0
	for _, neg := range negs {
		if neg.Name == negName {
			foundNegs += 1
		}
	}

	return foundNegs
}

// checkForNegCRDeletion verifies that either no cr with name `negName` exists or a cr withe name `negName` has its deletion timestamp set
func checkForNegCRDeletion(negs []negv1beta1.ServiceNetworkEndpointGroup, negName string) bool {
	for _, neg := range negs {
		if neg.Name == negName {
			if neg.GetDeletionTimestamp().IsZero() {
				return false
			}
			return true
		}
	}

	return true
}

// Check that NEG CR Conditions exist and are in the expected condition
func checkNegCR(t *testing.T, neg *negv1beta1.ServiceNetworkEndpointGroup, svcKey serviceKey, svcUID apitypes.UID, expectedInfo negtypes.PortInfo) {

	if neg.GetNamespace() != svcKey.namespace {
		t.Errorf("neg namespace is %s, expected %s", neg.GetNamespace(), svcKey.namespace)
	}

	//check labels
	labels := neg.GetLabels()
	if len(labels) != 3 {
		t.Errorf("Expected 3 labels for neg %s, found %d", neg.Name, len(labels))
	} else {

		if val, ok := labels[negtypes.NegCRManagedByKey]; !ok || val != negtypes.NegCRControllerValue {
			t.Errorf("Expected neg to have label %s, with value %s found %s", negtypes.NegCRManagedByKey, negtypes.NegCRControllerValue, val)
		}

		if val, ok := labels[negtypes.NegCRServiceNameKey]; !ok || val != svcKey.name {
			t.Errorf("Expected neg to have label %s, with value %s found %s", negtypes.NegCRServiceNameKey, expectedInfo.NegName, val)
		}

		if val, ok := labels[negtypes.NegCRServicePortKey]; !ok || val != fmt.Sprint(expectedInfo.PortTuple.Port) {
			t.Errorf("Expected neg to have label %s, with value %d found %s", negtypes.NegCRServicePortKey, expectedInfo.PortTuple.Port, val)
		}
	}

	ownerRefs := neg.GetOwnerReferences()
	if len(ownerRefs) != 1 {
		t.Errorf("Expected neg to have one owner ref, has %d", len(ownerRefs))
	} else {

		if ownerRefs[0].Name != svcKey.name {
			t.Errorf("Expected neg owner ref to have name %s, instead has %s", svcKey.name, ownerRefs[0].Name)
		}

		if ownerRefs[0].UID != svcUID {
			t.Errorf("Expected neg owner ref to have UID %s, instead has %s", svcUID, ownerRefs[0].UID)
		}

		if *ownerRefs[0].BlockOwnerDeletion != false {
			t.Errorf("Expected neg owner ref not block owner deletion")
		}
	}

	finalizers := neg.GetFinalizers()
	if len(finalizers) != 1 {
		t.Errorf("Expected neg to have one finalizer, has %d", len(finalizers))
	} else {
		if finalizers[0] != common.NegFinalizerKey {
			t.Errorf("Expected neg to have finalizer %s, but found %s", common.NegFinalizerKey, finalizers[0])
		}
	}
}

// populateSyncerManager for testing
func populateSyncerManager(manager *syncerManager, kubeClient kubernetes.Interface) {
	namer := manager.namer

	inputs := []struct {
		namespace   string
		name        string
		portInfoMap negtypes.PortInfoMap
		selector    map[string]string
	}{
		{
			namespace: namespace1,
			name:      name1,
			portInfoMap: portInfoUnion(negtypes.NewPortInfoMap(namespace1, name1, types.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: port1, TargetPort: targetPort1}, negtypes.SvcPortTuple{Port: port2, TargetPort: targetPort2}), namer, false, nil, defaultNetwork),
				negtypes.NewPortInfoMap(namespace1, name1, types.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: port3, TargetPort: targetPort3}, negtypes.SvcPortTuple{Port: port4, TargetPort: targetPort4}), namer, true, nil, defaultNetwork)),
			selector: map[string]string{labelKey1: labelValue1},
		},
		{
			// nil selector
			namespace: namespace1,
			name:      name2,
			portInfoMap: portInfoUnion(negtypes.NewPortInfoMap(namespace1, name2, types.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: port1, TargetPort: targetPort1}, negtypes.SvcPortTuple{Port: port2, TargetPort: targetPort2}), namer, false, nil, defaultNetwork),
				negtypes.NewPortInfoMap(namespace1, name2, types.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: port3, TargetPort: targetPort3}, negtypes.SvcPortTuple{Port: port4, TargetPort: targetPort4}), namer, true, nil, defaultNetwork)),
			selector: nil,
		},
		{
			namespace:   namespace2,
			name:        name1,
			portInfoMap: negtypes.NewPortInfoMap(namespace1, name1, types.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: port1, TargetPort: targetPort1}, negtypes.SvcPortTuple{Port: port2, TargetPort: targetPort2}), namer, false, nil, defaultNetwork),
			selector:    map[string]string{labelKey1: labelValue1},
		},
		{
			namespace:   namespace2,
			name:        name2,
			portInfoMap: negtypes.NewPortInfoMap(namespace2, name2, types.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: port1, TargetPort: targetPort1}, negtypes.SvcPortTuple{Port: port2, TargetPort: targetPort2}, negtypes.SvcPortTuple{Port: port3, TargetPort: targetPort3}), namer, true, nil, defaultNetwork),
			selector:    map[string]string{labelKey2: labelValue2},
		},
		{
			namespace: namespace2,
			name:      name3,
			portInfoMap: portInfoUnion(negtypes.NewPortInfoMap(namespace2, name3, types.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: port1, TargetPort: targetPort1}, negtypes.SvcPortTuple{Port: port2, TargetPort: targetPort2}, negtypes.SvcPortTuple{Port: port3, TargetPort: targetPort3}), namer, false, nil, defaultNetwork),
				negtypes.NewPortInfoMap(namespace2, name3, types.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: port4, TargetPort: targetPort4}), namer, true, nil, defaultNetwork)),
			selector: map[string]string{labelKey1: labelValue2},
		},
	}

	for _, in := range inputs {
		manager.EnsureSyncers(in.namespace, in.name, in.portInfoMap)
		manager.serviceLister.Add(&v1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: in.namespace,
				Name:      in.name,
			},
			Spec: v1.ServiceSpec{
				Selector: in.selector,
			},
		})
	}
}

func getDefaultEndpoint() *apiv1.Endpoints {
	instance1 := negtypes.TestInstance1
	instance2 := negtypes.TestInstance2
	instance3 := negtypes.TestInstance3
	instance4 := negtypes.TestInstance4
	return &apiv1.Endpoints{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testServiceName,
			Namespace: testServiceNamespace,
		},
		Subsets: []apiv1.EndpointSubset{
			{
				Addresses: []apiv1.EndpointAddress{
					{
						IP:       "10.100.1.1",
						NodeName: &instance1,
					},
					{
						IP:       "10.100.1.2",
						NodeName: &instance1,
					},
					{
						IP:       "10.100.2.1",
						NodeName: &instance2,
					},
					{
						IP:       "10.100.3.1",
						NodeName: &instance3,
					},
				},
				Ports: []apiv1.EndpointPort{
					{
						Name:     "",
						Port:     int32(80),
						Protocol: apiv1.ProtocolTCP,
					},
				},
			},
			{
				Addresses: []apiv1.EndpointAddress{
					{
						IP:       "10.100.2.2",
						NodeName: &instance2,
					},
					{
						IP:       "10.100.4.1",
						NodeName: &instance4,
					},
				},
				Ports: []apiv1.EndpointPort{
					{
						Name:     testNamedPort,
						Port:     int32(81),
						Protocol: apiv1.ProtocolTCP,
					},
				},
			},
			{
				Addresses: []apiv1.EndpointAddress{
					{
						IP:       "10.100.3.2",
						NodeName: &instance3,
					},
					{
						IP:       "10.100.4.2",
						NodeName: &instance4,
					},
				},
				Ports: []apiv1.EndpointPort{
					{
						Name:     testNamedPort,
						Port:     int32(8081),
						Protocol: apiv1.ProtocolTCP,
					},
				},
			},
		},
	}
}

func portInfoUnion(p1, p2 negtypes.PortInfoMap) negtypes.PortInfoMap {
	p1.Merge(p2)
	return p1
}

func createNegCR(service *v1.Service, svcKey serviceKey, portInfo negtypes.PortInfo) negv1beta1.ServiceNetworkEndpointGroup {
	ownerReference := metav1.NewControllerRef(service, service.GroupVersionKind())
	*ownerReference.BlockOwnerDeletion = false
	labels := map[string]string{
		negtypes.NegCRManagedByKey:   negtypes.NegCRControllerValue,
		negtypes.NegCRServiceNameKey: svcKey.name,
		negtypes.NegCRServicePortKey: fmt.Sprint(portInfo.PortTuple.Port),
	}

	return negv1beta1.ServiceNetworkEndpointGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:            portInfo.NegName,
			Namespace:       svcKey.namespace,
			OwnerReferences: []metav1.OwnerReference{*ownerReference},
			Labels:          labels,
			Finalizers:      []string{common.NegFinalizerKey},
			ResourceVersion: "rv",
		},
	}
}

// getNegCRs returns a list of NEG CRs under the specified namespace using the svcNegClient provided.
func getNegCRs(t *testing.T, svcNegClient svcnegclient.Interface, namespace string) []negv1beta1.ServiceNetworkEndpointGroup {
	crs, err := svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(namespace).List(context2.TODO(), metav1.ListOptions{})
	if err != nil {
		t.Errorf("failed to get neg crs")
	}
	return crs.Items
}

// populateSvcNegCache takes all the NEG CRs under the specified namespace using the provided the svcNegClient
// and use them to populate the manager's svcNeg cache.
func populateSvcNegCache(t *testing.T, manager *syncerManager, svcNegClient svcnegclient.Interface, namespace string) {
	crs, err := svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(namespace).List(context2.TODO(), metav1.ListOptions{})
	if err != nil {
		t.Errorf("failed to get neg crs")
	}
	for _, cr := range crs.Items {
		negCR := cr
		manager.svcNegLister.Add(&negCR)
	}
}

// rebuildSvcNegCache will clear the the manager's svcNeg cache and repopulate
// it with items from the provided `namespace` using the `svcNegClient`
func rebuildSvcNegCache(t *testing.T, manager *syncerManager, svcNegClient svcnegclient.Interface, namespace string) {
	manager.svcNegLister.Replace([]any{}, "")
	populateSvcNegCache(t, manager, svcNegClient, namespace)
}

// TestGetSyncerKeyIncludeDrainNodesL4Local verifies that getSyncerKey correctly
// stamps the manager-level includeDrainNodesL4Local flag into NegSyncerKey so
// that syncer-map lookups are always consistent with the key used at creation.
func TestGetSyncerKeyIncludeDrainNodesL4Local(t *testing.T) {
	t.Parallel()
	kubeClient := fake.NewSimpleClientset()
	testContext := negtypes.NewTestContextWithKubeClient(kubeClient)
	nodeInformer := zonegetter.FakeNodeInformer()
	zonegetter.PopulateFakeNodeInformer(nodeInformer, false)
	zoneGetter, err := zonegetter.NewFakeZoneGetter(nodeInformer, zonegetter.FakeNodeTopologyInformer(), defaultTestSubnetURL, false)
	if err != nil {
		t.Fatalf("NewFakeZoneGetter: %v", err)
	}

	portInfo := negtypes.PortInfo{
		PortTuple: negtypes.SvcPortTuple{},
		NegName:   "test-neg",
	}
	portKey := negtypes.PortInfoMapKey{ServicePort: 80}

	for _, wantDrain := range []bool{false, true} {
		manager := newSyncerManager(
			testContext.NegNamer,
			testContext.L4Namer,
			record.NewFakeRecorder(100),
			negtypes.NewAdapter(testContext.Cloud, testContext.NegMetrics),
			zoneGetter,
			testContext.SvcNegClient,
			testContext.KubeSystemUID,
			"https://container.googleapis.com/v1/projects/test-project/locations/us-central1/clusters/test-cluster",
			testContext.PodInformer.GetIndexer(),
			testContext.ServiceInformer.GetIndexer(),
			testContext.EndpointSliceInformer.GetIndexer(),
			testContext.NodeInformer.GetIndexer(),
			testContext.SvcNegInformer.GetIndexer(),
			metricscollector.FakeSyncerMetrics(),
			false,
			testContext.EnableDualStackNEG,
			testContext.EnableIPv6NodeNEGEndpoints,
			testContext.NumGCWorkers,
			labels.PodLabelPropagationConfig{},
			klog.TODO(),
			metrics.FakeNegMetrics(),
			wantDrain,
		)

		key := manager.getSyncerKey("ns", "svc", portKey, portInfo)
		if key.IncludeDrainNodesL4Local != wantDrain {
			t.Errorf("getSyncerKey with includeDrainNodesL4Local=%v: got key.IncludeDrainNodesL4Local=%v",
				wantDrain, key.IncludeDrainNodesL4Local)
		}
	}
}

type mockNegSyncer struct {
	syncCount int
	stopped   bool
	mu        sync.Mutex
}

func (m *mockNegSyncer) Start() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopped = false
	return nil
}

func (m *mockNegSyncer) Stop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopped = true
}

func (m *mockNegSyncer) Sync() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.syncCount++
	return true
}

func (m *mockNegSyncer) IsStopped() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stopped
}

func (m *mockNegSyncer) IsShuttingDown() bool {
	return false
}

// TestEnsureSyncersWithPreprovisioningZonesChange covers the following scenarios for EnsureSyncers when pre-provisioning zones change:
// 1. Call EnsureSyncers with no annotation changes (initial state with empty zones): Expect no Sync() call on mockNegSyncer.
// 2. Add pre-provisioning zones to the service annotation and call EnsureSyncers: Expect 1 Sync() call on mockNegSyncer because zones changed.
// 3. Call EnsureSyncers again with no changes: Expect no additional Sync() call (syncCount stays 1).
// 4. Remove pre-provisioning zones from the service annotation and call EnsureSyncers: Expect 1 Sync() call on mockNegSyncer because zones changed back.
func TestEnsureSyncersWithPreprovisioningZonesChange(t *testing.T) {
	oldFlag := flags.F.EnableNEGPreprovisioning
	flags.F.EnableNEGPreprovisioning = true
	defer func() { flags.F.EnableNEGPreprovisioning = oldFlag }()

	manager, _, testContext, err := NewTestSyncerManager(fake.NewSimpleClientset())
	if err != nil {
		t.Fatalf("failed to create test syncer manager: %v", err)
	}

	svcNamespace := "ns1"
	svcName := "svc1"
	key := getServiceKey(svcNamespace, svcName)

	// Create service
	svc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: svcNamespace,
			Name:      svcName,
			Annotations: map[string]string{
				negannotation.NEGAnnotationKey: `{"exposed_ports":{"80":{}}}`,
			},
		},
	}
	testContext.ServiceInformer.GetIndexer().Add(svc)

	// Setup fake syncer in map
	portTuple := negtypes.SvcPortTuple{Port: 80, TargetPort: "80"}
	portInfo := negtypes.PortInfo{PortTuple: portTuple, NegName: "neg1"}
	portInfoMapKey := negtypes.PortInfoMapKey{ServicePort: 80}
	syncerKey := manager.getSyncerKey(svcNamespace, svcName, portInfoMapKey, portInfo)

	mSyncer := &mockNegSyncer{}
	manager.syncerMap[syncerKey] = mSyncer

	// Create NEG CR in client and lister to prevent "already exists" errors during ensureSvcNegCR
	gvk := schema.GroupVersionKind{Version: "v1", Kind: "Service"}
	ownerReference := metav1.NewControllerRef(svc, gvk)
	blockOwnerDeletion := false
	ownerReference.BlockOwnerDeletion = &blockOwnerDeletion
	negCR := &negv1beta1.ServiceNetworkEndpointGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:            portInfo.NegName,
			Namespace:       svcNamespace,
			OwnerReferences: []metav1.OwnerReference{*ownerReference},
			Labels: map[string]string{
				negtypes.NegCRManagedByKey:   negtypes.NegCRControllerValue,
				negtypes.NegCRServiceNameKey: svcName,
				negtypes.NegCRServicePortKey: fmt.Sprint(portInfo.PortTuple.Port),
			},
			Finalizers: []string{common.NegFinalizerKey},
		},
	}
	_, err = manager.svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(svcNamespace).Create(context2.Background(), negCR, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("failed to create fake NEG CR: %v", err)
	}
	manager.svcNegLister.Add(negCR)

	// Initialize manager's svcPortMap and svcPreprovisioningZonesMap to match the initial state
	portMap := negtypes.PortInfoMap{portInfoMapKey: portInfo}
	manager.svcPortMap[key] = portMap
	// Start with empty pre-provisioning zones.
	manager.svcPreprovisioningZonesMap[preprovisioningZonesKey{serviceKey: key, negType: negtypes.VmIpPortEndpointType}] = sets.New[string]()

	// 1. Call EnsureSyncers with the same ports, and no annotation change.
	// Expect no Sync() call on mockNegSyncer.
	_, _, err = manager.EnsureSyncers(svcNamespace, svcName, portMap)
	if err != nil {
		t.Fatalf("EnsureSyncers failed: %v", err)
	}
	if mSyncer.syncCount != 0 {
		t.Errorf("Expected 0 sync calls, got %d", mSyncer.syncCount)
	}

	// 2. Change the service annotation to add pre-provisioning zones.
	svc.Annotations[negannotation.NEGAnnotationKey] = `{"exposed_ports":{"80":{}},"zones":["zone1"]}`
	testContext.ServiceInformer.GetIndexer().Update(svc)

	// Call EnsureSyncers. Expect a Sync() call on mockNegSyncer because zones changed.
	_, _, err = manager.EnsureSyncers(svcNamespace, svcName, portMap)
	if err != nil {
		t.Fatalf("EnsureSyncers failed: %v", err)
	}
	if mSyncer.syncCount != 1 {
		t.Errorf("Expected 1 sync call, got %d", mSyncer.syncCount)
	}

	// 3. Call EnsureSyncers again with no changes.
	// Expect no additional Sync() call (syncCount stays 1).
	_, _, err = manager.EnsureSyncers(svcNamespace, svcName, portMap)
	if err != nil {
		t.Fatalf("EnsureSyncers failed: %v", err)
	}
	if mSyncer.syncCount != 1 {
		t.Errorf("Expected sync count to remain 1, got %d", mSyncer.syncCount)
	}

	// 4. Change annotation to remove pre-provisioning zones.
	svc.Annotations[negannotation.NEGAnnotationKey] = `{"exposed_ports":{"80":{}}}`
	testContext.ServiceInformer.GetIndexer().Update(svc)

	// Call EnsureSyncers. Expect a Sync() call on mockNegSyncer because zones changed back.
	_, _, err = manager.EnsureSyncers(svcNamespace, svcName, portMap)
	if err != nil {
		t.Fatalf("EnsureSyncers failed: %v", err)
	}
	if mSyncer.syncCount != 2 {
		t.Errorf("Expected 2 sync calls, got %d", mSyncer.syncCount)
	}
}

// TestUpdatePreprovisioningZones covers the following scenarios for the updatePreprovisioningZones function:
// 1. Service does not exist: Verification that no change is detected and the cache remains empty.
// 2. Service exists but has no NEG annotation: Verification that no change is detected and the cache remains empty.
// 3. Service exists and has NEG annotation with zones: Verification that a change is detected and the cache is correctly populated.
// 4. No zone changes: Verification that no change is detected on a second call with the same zones.
// 5. Zones updated: Verification that a change is detected and the cache is updated with the new zones.
// 6. Zones removed (empty list): Verification that a change is detected and the service entry is removed from the cache.
// 7. Zones added again: Verification that a change is detected and the cache is repopulated.
// 8. Zones attribute removed from NEG annotation: Verification that a change is detected and the service entry is removed from the cache.
func TestUpdatePreprovisioningZones(t *testing.T) {
	manager, _, testContext, err := NewTestSyncerManager(fake.NewSimpleClientset())
	if err != nil {
		t.Fatalf("failed to create test syncer manager: %v", err)
	}

	svcNamespace := "ns1"
	svcName := "svc1"
	key := getServiceKey(svcNamespace, svcName)
	mapKey := preprovisioningZonesKey{serviceKey: key, negType: negtypes.VmIpPortEndpointType}

	// Case 1: Service does not exist
	// Expect return value false, map remains empty
	changed := manager.updatePreprovisioningZones(key, negtypes.VmIpPortEndpointType)
	if changed {
		t.Errorf("Expected changed to be false when service does not exist")
	}
	if _, ok := manager.svcPreprovisioningZonesMap[mapKey]; ok {
		t.Errorf("Expected key %v to not exist in svcPreprovisioningZonesMap", mapKey)
	}

	// Case 2: Service exists but has no NEG annotation
	svc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: svcNamespace,
			Name:      svcName,
		},
	}
	testContext.ServiceInformer.GetIndexer().Add(svc)
	changed = manager.updatePreprovisioningZones(key, negtypes.VmIpPortEndpointType)
	if changed {
		t.Errorf("Expected changed to be false when service has no NEG annotation")
	}
	if _, ok := manager.svcPreprovisioningZonesMap[mapKey]; ok {
		t.Errorf("Expected key %v to not exist in svcPreprovisioningZonesMap", mapKey)
	}

	// Case 3: Service exists and has NEG annotation with zones
	svc.Annotations = map[string]string{
		negannotation.NEGAnnotationKey: "{\"exposed_ports\":{\"80\":{}},\"zones\":[\"zone1\",\"zone2\"]}",
	}
	testContext.ServiceInformer.GetIndexer().Update(svc)
	changed = manager.updatePreprovisioningZones(key, negtypes.VmIpPortEndpointType)
	if !changed {
		t.Errorf("Expected changed to be true when zones are added")
	}
	zones, ok := manager.svcPreprovisioningZonesMap[mapKey]
	if !ok {
		t.Fatalf("Expected key %v to exist in svcPreprovisioningZonesMap", mapKey)
	}
	expectedZones := sets.New("zone1", "zone2")
	if !zones.Equal(expectedZones) {
		t.Errorf("Expected zones %v, got %v", expectedZones, zones)
	}

	// Case 4: Call again with same zones
	// Expect return value false, map remains unchanged.
	changed = manager.updatePreprovisioningZones(key, negtypes.VmIpPortEndpointType)
	if changed {
		t.Errorf("expected no change")
	}

	// Case 5: Change zones
	// Expect return value true, map is updated with the new zones.
	svc.Annotations[negannotation.NEGAnnotationKey] = "{\"exposed_ports\":{\"80\":{}},\"zones\":[\"zone2\",\"zone3\"]}"
	testContext.ServiceInformer.GetIndexer().Update(svc)
	changed = manager.updatePreprovisioningZones(key, negtypes.VmIpPortEndpointType)
	if !changed {
		t.Errorf("expected change")
	}
	zones, ok = manager.svcPreprovisioningZonesMap[mapKey]
	if !ok {
		t.Fatalf("expected key to exist")
	}
	expectedZones = sets.New("zone2", "zone3")
	if !zones.Equal(expectedZones) {
		t.Errorf("expected zones %v, got %v", expectedZones, zones)
	}

	// Case 6: Remove zones (empty zones list in annotation)
	// Expect return value true, key is deleted from map.
	svc.Annotations[negannotation.NEGAnnotationKey] = "{\"exposed_ports\":{\"80\":{}},\"zones\":[]}"
	testContext.ServiceInformer.GetIndexer().Update(svc)
	changed = manager.updatePreprovisioningZones(key, negtypes.VmIpPortEndpointType)
	if !changed {
		t.Errorf("expected change")
	}
	if _, ok = manager.svcPreprovisioningZonesMap[mapKey]; ok {
		t.Errorf("expected key to be deleted")
	}

	// Case 7: Add zones again to test deletion via missing zones attribute later
	// Expect return value true.
	svc.Annotations[negannotation.NEGAnnotationKey] = "{\"exposed_ports\":{\"80\":{}},\"zones\":[\"zone1\"]}"
	testContext.ServiceInformer.GetIndexer().Update(svc)
	changed = manager.updatePreprovisioningZones(key, negtypes.VmIpPortEndpointType)
	if !changed {
		t.Errorf("expected change")
	}

	// Case 8: Remove zones attribute from NEG annotation
	// Expect return value true, key is deleted from map.
	svc.Annotations[negannotation.NEGAnnotationKey] = "{\"exposed_ports\":{\"80\":{}}}"
	testContext.ServiceInformer.GetIndexer().Update(svc)
	changed = manager.updatePreprovisioningZones(key, negtypes.VmIpPortEndpointType)
	if !changed {
		t.Errorf("expected change")
	}
	if _, ok = manager.svcPreprovisioningZonesMap[mapKey]; ok {
		t.Errorf("expected key to be deleted")
	}
}

// TestEnsureDeleteNetworkEndpointGroupDoesNotDeleteForeignNEG verifies GC never removes a NEG
// that is not provably ours, even when its name collides with a name we manage.
// The GC is intentionally not gated by EnableL4CustomStandaloneNEGNames, so that NEGs are
// still cleaned up after the flag is disabled.
func TestEnsureDeleteNetworkEndpointGroupDoesNotDeleteForeignNEG(t *testing.T) {
	const (
		customName = "my-custom-neg"
		testZone   = "zone1"
		namespace  = "test-ns"
		svcName    = "test-svc"
		port       = "0"
	)
	namerManager, _, _, err := NewTestSyncerManager(fake.NewSimpleClientset())
	if err != nil {
		t.Fatalf("failed to create test syncer manager: %v", err)
	}
	generatedName := namerManager.l4Namer.L4Backend(namespace, svcName)
	generatedNonDefaultSubnetName, err := namerManager.l4Namer.NonDefaultSubnetNEG(namespace, svcName, "additional-subnet", 0)
	if err != nil {
		t.Fatalf("NonDefaultSubnetNEG() = %v", err)
	}
	customNonDefaultSubnetName, err := namerManager.l4Namer.NonDefaultSubnetCustomNEG(customName, "additional-subnet")
	if err != nil {
		t.Fatalf("NonDefaultSubnetCustomNEG() = %v", err)
	}
	ownDesc := utils.StandardNEGDescription{
		ClusterUID: string(KubeSystemUID), Namespace: namespace, ServiceName: svcName, Port: port,
	}.String()
	ownDescWithoutPort := fmt.Sprintf(`{"cluster-uid":%q,"namespace":%q,"service-name":%q}`, KubeSystemUID, namespace, svcName)

	testCases := []struct {
		desc         string
		existingDesc string
		// crName is the name of the svcneg CR, defaults to customName.
		crName string
		// negName is the name of the NEG, defaults to crName.
		negName string
		// negType is the NEG type stored in the CR NEG reference.
		negType      negv1beta1.NetworkEndpointType
		expectDelete bool
	}{
		{
			desc:         "custom named NEG with empty description is kept",
			existingDesc: "",
			negType:      negv1beta1.VmIpEndpointType,
			expectDelete: false,
		},
		{
			desc: "NEG owned by another cluster is kept",
			existingDesc: utils.StandardNEGDescription{
				ClusterUID: "another-cluster-uid", Namespace: namespace, ServiceName: svcName, Port: port,
			}.String(),
			negType:      negv1beta1.VmIpEndpointType,
			expectDelete: false,
		},
		{
			desc: "NEG owned by another service is kept",
			existingDesc: utils.StandardNEGDescription{
				ClusterUID: string(KubeSystemUID), Namespace: namespace, ServiceName: "another-svc", Port: port,
			}.String(),
			negType:      negv1beta1.VmIpEndpointType,
			expectDelete: false,
		},
		{
			desc: "NEG owned by another namespace is kept",
			existingDesc: utils.StandardNEGDescription{
				ClusterUID: string(KubeSystemUID), Namespace: "another-ns", ServiceName: svcName, Port: port,
			}.String(),
			negType:      negv1beta1.VmIpEndpointType,
			expectDelete: false,
		},
		{
			desc:         "our own NEG is deleted",
			existingDesc: ownDesc,
			negType:      negv1beta1.VmIpEndpointType,
			expectDelete: true,
		},
		{
			desc:         "adopted NEG with description without port is deleted",
			existingDesc: ownDescWithoutPort,
			negType:      negv1beta1.VmIpEndpointType,
			expectDelete: true,
		},
		{
			desc:         "custom named NEG with malformed description is kept",
			existingDesc: "created by terraform",
			negType:      negv1beta1.VmIpEndpointType,
			expectDelete: false,
		},
		{
			desc:         "NEG type missing from the reference, inferred from the port label: malformed description is kept",
			existingDesc: "created by terraform",
			expectDelete: false,
		},
		{
			desc:         "custom named NEG in a non-default subnet with malformed description is kept",
			existingDesc: "created by terraform",
			negName:      customNonDefaultSubnetName,
			negType:      negv1beta1.VmIpEndpointType,
			expectDelete: false,
		},
		{
			desc:         "adopted custom named NEG in a non-default subnet with description without port is deleted",
			existingDesc: ownDescWithoutPort,
			negName:      customNonDefaultSubnetName,
			negType:      negv1beta1.VmIpEndpointType,
			expectDelete: true,
		},
		{
			// GC of generated L4 NEGs must not be affected by the custom NEG name handling.
			desc:         "generated L4 NEG in a non-default subnet with empty description is deleted",
			existingDesc: "",
			crName:       generatedName,
			negName:      generatedNonDefaultSubnetName,
			negType:      negv1beta1.VmIpEndpointType,
			expectDelete: true,
		},
		{
			desc:         "generated L4 NEG with empty description is deleted",
			existingDesc: "",
			crName:       generatedName,
			negType:      negv1beta1.VmIpEndpointType,
			expectDelete: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			crName := tc.crName
			if crName == "" {
				crName = customName
			}
			negName := tc.negName
			if negName == "" {
				negName = crName
			}

			manager, _, _, err := NewTestSyncerManager(fake.NewSimpleClientset())
			if err != nil {
				t.Fatalf("failed to create test syncer manager: %v", err)
			}
			if err := manager.cloud.CreateNetworkEndpointGroup(&composite.NetworkEndpointGroup{
				Version:             meta.VersionGA,
				Name:                negName,
				NetworkEndpointType: string(negtypes.VmIpEndpointType),
				Description:         tc.existingDesc,
			}, testZone, klog.TODO()); err != nil {
				t.Fatalf("failed to create NEG: %v", err)
			}

			// The CR of a GCE_VM_IP NEG is named after the base NEG name and has service port 0.
			svcNegCR := &negv1beta1.ServiceNetworkEndpointGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      crName,
					Namespace: namespace,
					Labels: map[string]string{
						negtypes.NegCRServiceNameKey: svcName,
						negtypes.NegCRServicePortKey: port,
					},
				},
			}
			var errList []error
			negType := negTypeFromCR(svcNegCR, tc.negType)
			if deleted := manager.deleteNegOrReportErr(negName, testZone, svcNegCR, negType, &errList); !deleted || len(errList) != 0 {
				t.Fatalf("deleteNegOrReportErr() = %v, errors: %v, want true and no errors", deleted, errList)
			}

			_, err = manager.cloud.GetNetworkEndpointGroup(negName, testZone, meta.VersionGA, klog.TODO())
			deleted := utils.IsNotFoundError(err)
			if err != nil && !deleted {
				t.Fatalf("GetNetworkEndpointGroup() = %v", err)
			}
			if deleted != tc.expectDelete {
				t.Errorf("NEG deleted = %v, want %v", deleted, tc.expectDelete)
			}
		})
	}
}

func TestNegTypeFromCR(t *testing.T) {
	newCR := func(port string) *negv1beta1.ServiceNetworkEndpointGroup {
		return &negv1beta1.ServiceNetworkEndpointGroup{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{negtypes.NegCRServicePortKey: port}},
		}
	}
	testCases := []struct {
		desc    string
		cr      *negv1beta1.ServiceNetworkEndpointGroup
		refType negv1beta1.NetworkEndpointType
		want    negv1beta1.NetworkEndpointType
	}{
		{
			desc:    "type from the NEG reference",
			cr:      newCR("80"),
			refType: negv1beta1.VmIpEndpointType,
			want:    negv1beta1.VmIpEndpointType,
		},
		{
			desc: "no type in the reference, port 0",
			cr:   newCR("0"),
			want: negv1beta1.VmIpEndpointType,
		},
		{
			desc: "no type in the reference, non zero port",
			cr:   newCR("80"),
			want: negv1beta1.VmIpPortEndpointType,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			if got := negTypeFromCR(tc.cr, tc.refType); got != tc.want {
				t.Errorf("negTypeFromCR() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestIsCustomNamedVmIpNEGCR(t *testing.T) {
	manager, _, _, err := NewTestSyncerManager(fake.NewSimpleClientset())
	if err != nil {
		t.Fatalf("failed to create test syncer manager: %v", err)
	}
	const (
		namespace = "test-ns"
		svcName   = "test-svc"
	)
	newCR := func(name string) *negv1beta1.ServiceNetworkEndpointGroup {
		return &negv1beta1.ServiceNetworkEndpointGroup{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
				Labels:    map[string]string{negtypes.NegCRServiceNameKey: svcName},
			},
		}
	}

	testCases := []struct {
		desc    string
		cr      *negv1beta1.ServiceNetworkEndpointGroup
		negType negv1beta1.NetworkEndpointType
		want    bool
	}{
		{
			desc:    "VM_IP NEG with custom name",
			cr:      newCR("my-custom-neg"),
			negType: negv1beta1.VmIpEndpointType,
			want:    true,
		},
		{
			desc:    "VM_IP NEG with generated name",
			cr:      newCR(manager.l4Namer.L4Backend(namespace, svcName)),
			negType: negv1beta1.VmIpEndpointType,
			want:    false,
		},
		{
			desc:    "VM_IP_PORT NEG with custom name",
			cr:      newCR("my-custom-neg"),
			negType: negv1beta1.VmIpPortEndpointType,
			want:    false,
		},
		{
			desc:    "VM_IP_PORT NEG with generated name",
			cr:      newCR(manager.namer.NEG(namespace, svcName, 80)),
			negType: negv1beta1.VmIpPortEndpointType,
			want:    false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			if got := manager.isCustomNamedVmIpNEGCR(tc.cr, tc.negType); got != tc.want {
				t.Errorf("isCustomNamedVmIpNEGCR() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestProcessNEGDeletionCandidateCustomNamedVmIpNEG verifies the GC of custom named GCE_VM_IP NEGs,
// both when the NEGs are referenced in the svcneg CR status and when they are deleted by zone.
// NEGs not owned by the service are kept, adopted NEGs are deleted and the CR is removed.
func TestProcessNEGDeletionCandidateCustomNamedVmIpNEG(t *testing.T) {
	const (
		customName = "my-custom-neg"
		namespace  = "test-ns"
		svcName    = "test-svc"
		zone1      = "zone1"
		zone2      = "zone2"
	)
	foreignDesc := "created by terraform"
	ownDescWithoutPort := fmt.Sprintf(`{"cluster-uid":%q,"namespace":%q,"service-name":%q}`, KubeSystemUID, namespace, svcName)

	type testNEG struct {
		name, zone, desc string
		wantDeleted      bool
	}

	testCases := []struct {
		desc string
		// withRefs sets the NEG references (including the NEG type) in the CR status.
		// Otherwise the NEGs are deleted by zone and the NEG type is inferred from the port label.
		withRefs bool
		negs     func(customNonDefaultSubnetName string) []testNEG
	}{
		{
			desc:     "NEGs referenced in the CR status",
			withRefs: true,
			negs: func(customNonDefaultSubnetName string) []testNEG {
				return []testNEG{
					{name: customName, zone: zone1, desc: foreignDesc, wantDeleted: false},
					{name: customNonDefaultSubnetName, zone: zone1, desc: ownDescWithoutPort, wantDeleted: true},
				}
			},
		},
		{
			desc:     "NEGs deleted by zone",
			withRefs: false,
			negs: func(string) []testNEG {
				return []testNEG{
					{name: customName, zone: zone1, desc: foreignDesc, wantDeleted: false},
					{name: customName, zone: zone2, desc: ownDescWithoutPort, wantDeleted: true},
				}
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			manager, _, _, err := NewTestSyncerManager(fake.NewSimpleClientset())
			if err != nil {
				t.Fatalf("failed to create test syncer manager: %v", err)
			}
			customNonDefaultSubnetName, err := manager.l4Namer.NonDefaultSubnetCustomNEG(customName, "additional-subnet")
			if err != nil {
				t.Fatalf("NonDefaultSubnetCustomNEG() = %v", err)
			}
			negs := tc.negs(customNonDefaultSubnetName)

			svcNegCR := &negv1beta1.ServiceNetworkEndpointGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      customName,
					Namespace: namespace,
					Labels: map[string]string{
						negtypes.NegCRManagedByKey:   negtypes.NegCRControllerValue,
						negtypes.NegCRServiceNameKey: svcName,
						negtypes.NegCRServicePortKey: "0",
					},
					Finalizers: []string{common.NegFinalizerKey},
				},
			}
			for _, neg := range negs {
				if err := manager.cloud.CreateNetworkEndpointGroup(&composite.NetworkEndpointGroup{
					Version:             meta.VersionGA,
					Name:                neg.name,
					NetworkEndpointType: string(negtypes.VmIpEndpointType),
					Description:         neg.desc,
				}, neg.zone, klog.TODO()); err != nil {
					t.Fatalf("failed to create NEG: %v", err)
				}
				if tc.withRefs {
					svcNegCR.Status.NetworkEndpointGroups = append(svcNegCR.Status.NetworkEndpointGroups, negv1beta1.NegObjectReference{
						SelfLink:            cloud.SelfLink(meta.VersionGA, "mock-project", "networkEndpointGroups", meta.ZonalKey(neg.name, neg.zone)),
						NetworkEndpointType: negv1beta1.VmIpEndpointType,
					})
				}
			}
			if _, err := manager.svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(namespace).Create(context2.TODO(), svcNegCR, metav1.CreateOptions{}); err != nil {
				t.Fatalf("failed to create svcneg CR: %v", err)
			}

			if errs := manager.processNEGDeletionCandidate(deletionCandidate{neg: svcNegCR}, []string{zone1, zone2}); len(errs) != 0 {
				t.Fatalf("processNEGDeletionCandidate() = %v, want no errors", errs)
			}

			for _, neg := range negs {
				_, err := manager.cloud.GetNetworkEndpointGroup(neg.name, neg.zone, meta.VersionGA, klog.TODO())
				deleted := utils.IsNotFoundError(err)
				if err != nil && !deleted {
					t.Fatalf("GetNetworkEndpointGroup(%s, %s) = %v", neg.name, neg.zone, err)
				}
				if deleted != neg.wantDeleted {
					t.Errorf("NEG %s in %s deleted = %v, want %v", neg.name, neg.zone, deleted, neg.wantDeleted)
				}
			}
			if crs := getNegCRs(t, manager.svcNegClient, namespace); len(crs) != 0 {
				t.Errorf("got svcneg CRs %v, want the CR to be deleted", crs)
			}
		})
	}
}

func TestEnsureSyncersWithL4StandalonePreprovisioningZonesChange(t *testing.T) {
	oldL4Standalone := flags.F.EnableL4StandaloneNEGs
	oldL4Preprov := flags.F.EnableL4StandaloneNEGPreprovisioning
	oldL7Preprov := flags.F.EnableNEGPreprovisioning
	flags.F.EnableL4StandaloneNEGs = true
	flags.F.EnableL4StandaloneNEGPreprovisioning = true
	flags.F.EnableNEGPreprovisioning = true
	defer func() {
		flags.F.EnableL4StandaloneNEGs = oldL4Standalone
		flags.F.EnableL4StandaloneNEGPreprovisioning = oldL4Preprov
		flags.F.EnableNEGPreprovisioning = oldL7Preprov
	}()

	manager, _, testContext, err := NewTestSyncerManager(fake.NewSimpleClientset())
	if err != nil {
		t.Fatalf("failed to create test syncer manager: %v", err)
	}

	svcNamespace := "ns1"
	svcName := "svc1"
	key := getServiceKey(svcNamespace, svcName)
	standaloneClass := l4annotations.StandalonePassthroughNegLoadBalancerClass

	svc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   svcNamespace,
			Name:        svcName,
			Annotations: map[string]string{},
		},
		Spec: v1.ServiceSpec{
			Type:              v1.ServiceTypeLoadBalancer,
			LoadBalancerClass: &standaloneClass,
		},
	}
	testContext.ServiceInformer.GetIndexer().Add(svc)

	l4PortInfo := negtypes.PortInfo{
		PortTuple:        negtypes.SvcPortTuple{},
		NegName:          manager.l4Namer.L4Backend(svcNamespace, svcName),
		EpCalculatorMode: negtypes.L4ClusterMode,
		L4LBType:         negtypes.L4ExternalLB,
	}
	l4PortKey := negtypes.PortInfoMapKey{ServicePort: 0}
	l4SyncerKey := manager.getSyncerKey(svcNamespace, svcName, l4PortKey, l4PortInfo)

	l7PortInfo := negtypes.PortInfo{
		PortTuple: negtypes.SvcPortTuple{Port: 80, TargetPort: "80"},
		NegName:   "l7-neg",
	}
	l7PortKey := negtypes.PortInfoMapKey{ServicePort: 80}
	l7SyncerKey := manager.getSyncerKey(svcNamespace, svcName, l7PortKey, l7PortInfo)

	l4Syncer := &mockNegSyncer{}
	l7Syncer := &mockNegSyncer{}
	manager.syncerMap[l4SyncerKey] = l4Syncer
	manager.syncerMap[l7SyncerKey] = l7Syncer

	gvk := schema.GroupVersionKind{Version: "v1", Kind: "Service"}
	ownerRef := metav1.NewControllerRef(svc, gvk)
	blockOwnerDeletion := false
	ownerRef.BlockOwnerDeletion = &blockOwnerDeletion
	for _, pi := range []negtypes.PortInfo{l4PortInfo, l7PortInfo} {
		negCR := &negv1beta1.ServiceNetworkEndpointGroup{
			ObjectMeta: metav1.ObjectMeta{
				Name:            pi.NegName,
				Namespace:       svcNamespace,
				OwnerReferences: []metav1.OwnerReference{*ownerRef},
				Labels: map[string]string{
					negtypes.NegCRManagedByKey:   negtypes.NegCRControllerValue,
					negtypes.NegCRServiceNameKey: svcName,
					negtypes.NegCRServicePortKey: fmt.Sprint(pi.PortTuple.Port),
				},
				Finalizers: []string{common.NegFinalizerKey},
			},
		}
		if _, err := manager.svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(svcNamespace).Create(context2.Background(), negCR, metav1.CreateOptions{}); err != nil {
			t.Fatalf("failed to create fake NEG CR %s: %v", pi.NegName, err)
		}
		manager.svcNegLister.Add(negCR)
	}

	portMap := negtypes.PortInfoMap{
		l4PortKey: l4PortInfo,
		l7PortKey: l7PortInfo,
	}
	manager.svcPortMap[key] = portMap

	// 1. No annotation change -> neither syncer synced.
	if _, _, err := manager.EnsureSyncers(svcNamespace, svcName, portMap); err != nil {
		t.Fatalf("EnsureSyncers failed: %v", err)
	}
	if l4Syncer.syncCount != 0 || l7Syncer.syncCount != 0 {
		t.Errorf("step 1: got sync counts (l4=%d, l7=%d), want (0, 0)", l4Syncer.syncCount, l7Syncer.syncCount)
	}

	// 2. Add L4 standalone pre-provisioning zones -> only L4 syncer is synced.
	svc.Annotations[l4annotations.StandalonePassthroughLBNegZonesKey] = "zone1,zone2"
	testContext.ServiceInformer.GetIndexer().Update(svc)
	if _, _, err := manager.EnsureSyncers(svcNamespace, svcName, portMap); err != nil {
		t.Fatalf("EnsureSyncers failed: %v", err)
	}
	if l4Syncer.syncCount != 1 || l7Syncer.syncCount != 0 {
		t.Errorf("step 2: got sync counts (l4=%d, l7=%d), want (1, 0)", l4Syncer.syncCount, l7Syncer.syncCount)
	}

	// 3. Reorder/add whitespace with same zone set -> no extra sync.
	svc.Annotations[l4annotations.StandalonePassthroughLBNegZonesKey] = " zone2 , zone1 "
	testContext.ServiceInformer.GetIndexer().Update(svc)
	if _, _, err := manager.EnsureSyncers(svcNamespace, svcName, portMap); err != nil {
		t.Fatalf("EnsureSyncers failed: %v", err)
	}
	if l4Syncer.syncCount != 1 || l7Syncer.syncCount != 0 {
		t.Errorf("step 3: got sync counts (l4=%d, l7=%d), want (1, 0)", l4Syncer.syncCount, l7Syncer.syncCount)
	}

	// 4. Shrink annotation -> L4 syncer is synced.
	svc.Annotations[l4annotations.StandalonePassthroughLBNegZonesKey] = "zone1"
	testContext.ServiceInformer.GetIndexer().Update(svc)
	if _, _, err := manager.EnsureSyncers(svcNamespace, svcName, portMap); err != nil {
		t.Fatalf("EnsureSyncers failed: %v", err)
	}
	if l4Syncer.syncCount != 2 || l7Syncer.syncCount != 0 {
		t.Errorf("step 4: got sync counts (l4=%d, l7=%d), want (2, 0)", l4Syncer.syncCount, l7Syncer.syncCount)
	}

	// 5. Remove annotation -> L4 syncer is synced.
	delete(svc.Annotations, l4annotations.StandalonePassthroughLBNegZonesKey)
	testContext.ServiceInformer.GetIndexer().Update(svc)
	if _, _, err := manager.EnsureSyncers(svcNamespace, svcName, portMap); err != nil {
		t.Fatalf("EnsureSyncers failed: %v", err)
	}
	if l4Syncer.syncCount != 3 || l7Syncer.syncCount != 0 {
		t.Errorf("step 5: got sync counts (l4=%d, l7=%d), want (3, 0)", l4Syncer.syncCount, l7Syncer.syncCount)
	}

	// 6. Add zones again, then StopSyncer -> cleans up svcPreprovisioningZonesMap.
	svc.Annotations[l4annotations.StandalonePassthroughLBNegZonesKey] = "*"
	testContext.ServiceInformer.GetIndexer().Update(svc)
	if _, _, err := manager.EnsureSyncers(svcNamespace, svcName, portMap); err != nil {
		t.Fatalf("EnsureSyncers failed: %v", err)
	}
	l4MapKey := preprovisioningZonesKey{serviceKey: key, negType: negtypes.VmIpEndpointType}
	if _, ok := manager.svcPreprovisioningZonesMap[l4MapKey]; !ok {
		t.Fatalf("expected key %v to exist in svcPreprovisioningZonesMap", l4MapKey)
	}
	manager.StopSyncer(svcNamespace, svcName)
	if _, ok := manager.svcPreprovisioningZonesMap[l4MapKey]; ok {
		t.Errorf("expected key %v to be deleted from svcPreprovisioningZonesMap on StopSyncer", l4MapKey)
	}
}

func TestUpdateL4PreprovisioningZones(t *testing.T) {
	manager, _, testContext, err := NewTestSyncerManager(fake.NewSimpleClientset())
	if err != nil {
		t.Fatalf("failed to create test syncer manager: %v", err)
	}

	svcNamespace := "ns1"
	svcName := "svc1"
	key := getServiceKey(svcNamespace, svcName)
	l4MapKey := preprovisioningZonesKey{serviceKey: key, negType: negtypes.VmIpEndpointType}
	standaloneClass := l4annotations.StandalonePassthroughNegLoadBalancerClass
	ilbClass := l4annotations.RegionalInternalLoadBalancerClass

	// Missing service -> false
	if manager.updatePreprovisioningZones(key, negtypes.VmIpEndpointType) {
		t.Errorf("expected false for missing service")
	}

	// Non-standalone LB service with annotation -> ignored
	svc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: svcNamespace,
			Name:      svcName,
			Annotations: map[string]string{
				l4annotations.StandalonePassthroughLBNegZonesKey: "zone1,zone2",
			},
		},
		Spec: v1.ServiceSpec{
			Type:              v1.ServiceTypeLoadBalancer,
			LoadBalancerClass: &ilbClass,
		},
	}
	testContext.ServiceInformer.GetIndexer().Add(svc)
	if manager.updatePreprovisioningZones(key, negtypes.VmIpEndpointType) {
		t.Errorf("expected false for non-standalone LB class service")
	}
	if _, ok := manager.svcPreprovisioningZonesMap[l4MapKey]; ok {
		t.Errorf("expected map to remain empty for non-standalone LB class service")
	}

	// Switch to standalone LB class on non-LoadBalancer service -> ignored
	svc.Spec.Type = v1.ServiceTypeClusterIP
	svc.Spec.LoadBalancerClass = &standaloneClass
	testContext.ServiceInformer.GetIndexer().Update(svc)
	if manager.updatePreprovisioningZones(key, negtypes.VmIpEndpointType) {
		t.Errorf("expected false for non-LoadBalancer service with standalone LB class")
	}
	if _, ok := manager.svcPreprovisioningZonesMap[l4MapKey]; ok {
		t.Errorf("expected map to remain empty for non-LoadBalancer service with standalone LB class")
	}

	// Switch to LoadBalancer type -> detects zones
	svc.Spec.Type = v1.ServiceTypeLoadBalancer
	testContext.ServiceInformer.GetIndexer().Update(svc)
	if !manager.updatePreprovisioningZones(key, negtypes.VmIpEndpointType) {
		t.Errorf("expected true when standalone service has zones")
	}
	if !manager.svcPreprovisioningZonesMap[l4MapKey].Equal(sets.New("zone1", "zone2")) {
		t.Errorf("unexpected cached zones: %v", sets.List(manager.svcPreprovisioningZonesMap[l4MapKey]))
	}

	// Malformed annotation after valid zones -> clears map and reports change
	svc.Annotations[l4annotations.StandalonePassthroughLBNegZonesKey] = "zone1,,zone2"
	testContext.ServiceInformer.GetIndexer().Update(svc)
	if !manager.updatePreprovisioningZones(key, negtypes.VmIpEndpointType) {
		t.Errorf("expected true when transitioning from valid to malformed zones")
	}
	if _, ok := manager.svcPreprovisioningZonesMap[l4MapKey]; ok {
		t.Errorf("expected key to be deleted from map on malformed annotation")
	}
}

// TestGCDeletesPreprovisionedL4StandaloneNEGsOnServiceDeletion verifies that deleting a
// standalone passthrough LB service causes GC to delete all zonal GCE_VM_IP NEGs tracked
// in its SvcNEG CR — including ACTIVE node-zone NEGs, ACTIVE empty pre-provisioned NEGs,
// and INACTIVE previously pre-provisioned NEGs — and removes the SvcNEG CR.
func TestGCDeletesPreprovisionedL4StandaloneNEGsOnServiceDeletion(t *testing.T) {
	manager, _, _, err := NewTestSyncerManager(fake.NewSimpleClientset())
	if err != nil {
		t.Fatalf("failed to create test syncer manager: %v", err)
	}

	const (
		ns      = "test-ns"
		svcName = "test-svc"
	)
	negName := manager.l4Namer.L4Backend(ns, svcName)
	desc := utils.StandardNEGDescription{
		ClusterUID:  string(manager.kubeSystemUID),
		Namespace:   ns,
		ServiceName: svcName,
		Port:        negtypes.NegCRServicePortVmIp,
	}.String()

	type zoneNeg struct {
		zone  string
		state negv1beta1.NegState
	}
	zoneNegs := []zoneNeg{
		{zone: negtypes.TestZone1, state: negv1beta1.ActiveState},   // node zone
		{zone: negtypes.TestZone2, state: negv1beta1.ActiveState},   // empty pre-provisioned zone
		{zone: negtypes.TestZone3, state: negv1beta1.InactiveState}, // shrunk/removed pre-provisioned zone
	}

	svcNegCR := &negv1beta1.ServiceNetworkEndpointGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      negName,
			Namespace: ns,
			Labels: map[string]string{
				negtypes.NegCRManagedByKey:   negtypes.NegCRControllerValue,
				negtypes.NegCRServiceNameKey: svcName,
				negtypes.NegCRServicePortKey: negtypes.NegCRServicePortVmIp,
			},
			Finalizers: []string{common.NegFinalizerKey},
		},
	}

	for _, zn := range zoneNegs {
		if err := manager.cloud.CreateNetworkEndpointGroup(&composite.NetworkEndpointGroup{
			Version:             meta.VersionGA,
			Name:                negName,
			NetworkEndpointType: string(negtypes.VmIpEndpointType),
			Description:         desc,
		}, zn.zone, klog.TODO()); err != nil {
			t.Fatalf("failed to create NEG in %s: %v", zn.zone, err)
		}
		svcNegCR.Status.NetworkEndpointGroups = append(svcNegCR.Status.NetworkEndpointGroups, negv1beta1.NegObjectReference{
			SelfLink:            cloud.SelfLink(meta.VersionGA, "mock-project", "networkEndpointGroups", meta.ZonalKey(negName, zn.zone)),
			NetworkEndpointType: negv1beta1.VmIpEndpointType,
			State:               zn.state,
		})
	}

	if _, err := manager.svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(ns).Create(context2.Background(), svcNegCR, metav1.CreateOptions{}); err != nil {
		t.Fatalf("failed to create SvcNEG CR: %v", err)
	}
	manager.svcNegLister.Add(svcNegCR)

	// Simulate Service deletion: syncer stopped and removed from svcPortMap.
	manager.StopSyncer(ns, svcName)

	if err := manager.GC(); err != nil {
		t.Fatalf("manager.GC() failed: %v", err)
	}

	for _, zn := range zoneNegs {
		_, err := manager.cloud.GetNetworkEndpointGroup(negName, zn.zone, meta.VersionGA, klog.TODO())
		if !utils.IsNotFoundError(err) {
			t.Errorf("expected NEG %s in %s (state=%s) to be deleted by GC, got err=%v", negName, zn.zone, zn.state, err)
		}
	}
	if crs := getNegCRs(t, manager.svcNegClient, ns); len(crs) != 0 {
		t.Errorf("expected SvcNEG CR to be deleted by GC, still present: %+v", crs)
	}
}

func newTestPortInfoMap(namer negtypes.NetworkEndpointGroupNamer) negtypes.PortInfoMap {
	return negtypes.NewPortInfoMap(namespace1, name1, types.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: port1, TargetPort: targetPort1}), namer, false, nil, defaultNetwork)
}

func shutdownAndWaitForSyncers(t *testing.T, manager *syncerManager) {
	t.Helper()
	manager.ShutDown()
	if err := wait.PollUntilContextTimeout(context2.Background(), 10*time.Millisecond, 5*time.Second, true, func(context2.Context) (bool, error) {
		manager.mu.Lock()
		defer manager.mu.Unlock()
		for _, s := range manager.syncerMap {
			if !s.IsStopped() || s.IsShuttingDown() {
				return false, nil
			}
		}
		return true, nil
	}); err != nil {
		t.Fatalf("timed out waiting for syncers to stop: %v", err)
	}
}

func setupGCNEGAndCR(t *testing.T, manager *syncerManager, ns, svcName, port, negName string, negType negv1beta1.NetworkEndpointType, zones []string) (*v1.Service, *negv1beta1.ServiceNetworkEndpointGroup) {
	t.Helper()
	svc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      svcName,
		},
	}
	desc := utils.StandardNEGDescription{
		ClusterUID:  string(manager.kubeSystemUID),
		Namespace:   ns,
		ServiceName: svcName,
		Port:        port,
	}.String()
	cr := &negv1beta1.ServiceNetworkEndpointGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      negName,
			Namespace: ns,
			Labels: map[string]string{
				negtypes.NegCRManagedByKey:   negtypes.NegCRControllerValue,
				negtypes.NegCRServiceNameKey: svcName,
				negtypes.NegCRServicePortKey: port,
			},
			Finalizers: []string{common.NegFinalizerKey},
		},
	}
	for _, z := range zones {
		if err := manager.cloud.CreateNetworkEndpointGroup(&composite.NetworkEndpointGroup{
			Version:             meta.VersionGA,
			Name:                negName,
			NetworkEndpointType: string(negType),
			Description:         desc,
		}, z, klog.TODO()); err != nil {
			t.Fatalf("failed to create GCE NEG %s in %s: %v", negName, z, err)
		}
		cr.Status.NetworkEndpointGroups = append(cr.Status.NetworkEndpointGroups, negv1beta1.NegObjectReference{
			SelfLink:            cloud.SelfLink(meta.VersionGA, "mock-project", "networkEndpointGroups", meta.ZonalKey(negName, z)),
			NetworkEndpointType: negType,
			State:               negv1beta1.ActiveState,
		})
	}
	if _, err := manager.svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(ns).Create(context2.Background(), cr, metav1.CreateOptions{}); err != nil {
		t.Fatalf("failed to create SvcNEG CR %s/%s: %v", ns, negName, err)
	}
	manager.svcNegLister.Add(cr)
	return svc, cr
}

func TestInitializeDesiredStateAndEnsureSyncers(t *testing.T) {
	t.Parallel()

	manager, _, _, err := NewTestSyncerManager(fake.NewSimpleClientset())
	if err != nil {
		t.Fatalf("failed to create test syncer manager: %v", err)
	}
	defer shutdownAndWaitForSyncers(t, manager)

	portMap := newTestPortInfoMap(manager.namer)
	portInfo := portMap[negtypes.PortInfoMapKey{ServicePort: port1}]

	svc, _ := setupGCNEGAndCR(t, manager, namespace1, name1, fmt.Sprint(port1), portInfo.NegName, negv1beta1.VmIpPortEndpointType, []string{negtypes.TestZone1})
	manager.serviceLister.Add(svc)

	// Pre-populate desired state before any EnsureSyncers call.
	manager.InitializeDesiredState(map[apitypes.NamespacedName]negtypes.PortInfoMap{
		{Namespace: namespace1, Name: name1}: portMap,
	})

	// GC must not delete the pre-populated NEG or its CR.
	if err := manager.GC(); err != nil {
		t.Fatalf("manager.GC() failed: %v", err)
	}
	if _, err := manager.cloud.GetNetworkEndpointGroup(portInfo.NegName, negtypes.TestZone1, meta.VersionGA, klog.TODO()); err != nil {
		t.Fatalf("expected active GCE NEG to survive GC, got err: %v", err)
	}
	if _, err := manager.svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(namespace1).Get(context2.Background(), portInfo.NegName, metav1.GetOptions{}); err != nil {
		t.Fatalf("expected active SvcNEG CR to survive GC, got err: %v", err)
	}
	if len(manager.syncerMap) != 0 {
		t.Fatalf("expected no syncers before EnsureSyncers, got %d", len(manager.syncerMap))
	}

	// EnsureSyncers must still create and start the syncer even though svcPortMap already has the port.
	if _, _, err := manager.EnsureSyncers(namespace1, name1, portMap); err != nil {
		t.Fatalf("EnsureSyncers() failed: %v", err)
	}
	syncerKey := manager.getSyncerKey(namespace1, name1, negtypes.PortInfoMapKey{ServicePort: port1}, portInfo)
	syncer, ok := manager.syncerMap[syncerKey]
	if !ok {
		t.Fatalf("expected syncer %s to be created after EnsureSyncers", syncerKey)
	}
	if syncer.IsStopped() {
		t.Errorf("expected syncer %s to be started after EnsureSyncers", syncerKey)
	}
}

func TestGCAbortsWhenNegBecomesDesired(t *testing.T) {
	t.Parallel()

	zones := []string{negtypes.TestZone1, negtypes.TestZone2}
	testCases := []struct {
		name               string
		markDesiredMidHook bool
		wantZone1Deleted   bool
	}{
		{
			name:               "after snapshot before any delete",
			markDesiredMidHook: false,
			wantZone1Deleted:   false,
		},
		{
			name:               "mid multi-zone deletion",
			markDesiredMidHook: true,
			wantZone1Deleted:   true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			manager, testCloud, _, err := NewTestSyncerManager(fake.NewSimpleClientset())
			if err != nil {
				t.Fatalf("failed to create test syncer manager: %v", err)
			}
			defer manager.ShutDown()

			portMap := newTestPortInfoMap(manager.namer)
			negName := portMap[negtypes.PortInfoMapKey{ServicePort: port1}].NegName
			_, cr := setupGCNEGAndCR(t, manager, namespace1, name1, fmt.Sprint(port1), negName, negv1beta1.VmIpPortEndpointType, zones)

			markDesired := func() {
				manager.InitializeDesiredState(map[apitypes.NamespacedName]negtypes.PortInfoMap{
					{Namespace: namespace1, Name: name1}: portMap,
				})
			}
			if tc.markDesiredMidHook {
				mockNEG := testCloud.Compute().(*cloud.MockGCE).NetworkEndpointGroups().(*cloud.MockNetworkEndpointGroups)
				mockNEG.DeleteHook = func(_ context2.Context, key *meta.Key, _ *cloud.MockNetworkEndpointGroups, _ ...cloud.Option) (bool, error) {
					if key.Zone == negtypes.TestZone1 {
						markDesired()
					}
					return false, nil
				}
			} else {
				markDesired()
			}

			if errs := manager.processNEGDeletionCandidate(deletionCandidate{neg: cr, tbdOnly: false}, zones); len(errs) != 0 {
				t.Fatalf("processNEGDeletionCandidate() returned unexpected errors: %v", errs)
			}

			_, err = manager.cloud.GetNetworkEndpointGroup(negName, negtypes.TestZone1, meta.VersionGA, klog.TODO())
			if tc.wantZone1Deleted {
				if !utils.IsNotFoundError(err) {
					t.Errorf("expected GCE NEG in %s to be deleted, got err: %v", negtypes.TestZone1, err)
				}
			} else if err != nil {
				t.Errorf("expected GCE NEG in %s to remain after abort, got err: %v", negtypes.TestZone1, err)
			}
			if _, err := manager.cloud.GetNetworkEndpointGroup(negName, negtypes.TestZone2, meta.VersionGA, klog.TODO()); err != nil {
				t.Errorf("expected GCE NEG in %s to remain after abort, got err: %v", negtypes.TestZone2, err)
			}

			// Both patchNegStatus and deleteSvcNegCR must be skipped on abort.
			gotCR, err := manager.svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(namespace1).Get(context2.Background(), negName, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("expected SvcNEG CR %s/%s to remain after abort, got err: %v", namespace1, negName, err)
			}
			if len(gotCR.Status.NetworkEndpointGroups) != len(zones) {
				t.Errorf("expected SvcNEG CR to retain %d refs, got %d", len(zones), len(gotCR.Status.NetworkEndpointGroups))
			}
		})
	}
}

func TestEnsureSyncersDeferredWhileGCInProgress(t *testing.T) {
	t.Parallel()

	manager, testCloud, _, err := NewTestSyncerManager(fake.NewSimpleClientset())
	if err != nil {
		t.Fatalf("failed to create test syncer manager: %v", err)
	}
	defer shutdownAndWaitForSyncers(t, manager)

	portMap := newTestPortInfoMap(manager.namer)
	portInfo := portMap[negtypes.PortInfoMapKey{ServicePort: port1}]
	zones := []string{negtypes.TestZone1, negtypes.TestZone2}
	svc, _ := setupGCNEGAndCR(t, manager, namespace1, name1, fmt.Sprint(port1), portInfo.NegName, negv1beta1.VmIpPortEndpointType, zones)
	manager.serviceLister.Add(svc)

	deleteStarted := make(chan struct{})
	allowDeleteFinish := make(chan struct{})
	var closeOnce sync.Once
	mockNEG := testCloud.Compute().(*cloud.MockGCE).NetworkEndpointGroups().(*cloud.MockNetworkEndpointGroups)
	mockNEG.DeleteHook = func(_ context2.Context, key *meta.Key, _ *cloud.MockNetworkEndpointGroups, _ ...cloud.Option) (bool, error) {
		if key.Name == portInfo.NegName && key.Zone == negtypes.TestZone1 {
			closeOnce.Do(func() { close(deleteStarted) })
			<-allowDeleteFinish
		}
		return false, nil
	}

	gcDone := make(chan error, 1)
	go func() {
		gcDone <- manager.GC()
	}()

	select {
	case <-deleteStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for GC delete to start")
	}

	// EnsureSyncers must not block and must return errNegGCInProgress while GC holds gcInProgress.
	_, _, ensureErr := manager.EnsureSyncers(namespace1, name1, portMap)
	if !errors.Is(ensureErr, errNegGCInProgress) {
		t.Fatalf("EnsureSyncers() err = %v, want errors.Is(_, errNegGCInProgress)", ensureErr)
	}
	syncerKey := manager.getSyncerKey(namespace1, name1, negtypes.PortInfoMapKey{ServicePort: port1}, portInfo)
	getSyncer := func() (negtypes.NegSyncer, bool) {
		manager.mu.Lock()
		defer manager.mu.Unlock()
		s, ok := manager.syncerMap[syncerKey]
		return s, ok
	}
	if _, exists := getSyncer(); exists {
		t.Fatalf("expected syncer not to be created while GC is in progress")
	}

	// Unblock the in-flight zone 1 delete and wait for GC to abort remaining work.
	close(allowDeleteFinish)
	select {
	case gcErr := <-gcDone:
		if gcErr != nil {
			t.Fatalf("manager.GC() returned error: %v", gcErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for GC to finish")
	}

	// Zone 2 NEG and SvcNEG CR must survive because EnsureSyncers recorded desired state.
	if _, err := manager.cloud.GetNetworkEndpointGroup(portInfo.NegName, negtypes.TestZone2, meta.VersionGA, klog.TODO()); err != nil {
		t.Errorf("expected zone 2 GCE NEG to survive after EnsureSyncers marked it desired, got err: %v", err)
	}
	if _, err := manager.svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(namespace1).Get(context2.Background(), portInfo.NegName, metav1.GetOptions{}); err != nil {
		t.Errorf("expected SvcNEG CR to survive after EnsureSyncers marked it desired, got err: %v", err)
	}

	// Retry EnsureSyncers now that the in-flight delete finished: must succeed and start syncer.
	if _, _, err := manager.EnsureSyncers(namespace1, name1, portMap); err != nil {
		t.Fatalf("EnsureSyncers() retry after GC failed: %v", err)
	}
	syncer, ok := getSyncer()
	if !ok || syncer.IsStopped() {
		t.Errorf("expected syncer %s to be running after EnsureSyncers retry", syncerKey)
	}
}

func TestGCSkipsNegWithShuttingDownSyncer(t *testing.T) {
	t.Parallel()

	manager, _, _, err := NewTestSyncerManager(fake.NewSimpleClientset())
	if err != nil {
		t.Fatalf("failed to create test syncer manager: %v", err)
	}
	defer manager.ShutDown()

	portMap := newTestPortInfoMap(manager.namer)
	portInfo := portMap[negtypes.PortInfoMapKey{ServicePort: port1}]
	setupGCNEGAndCR(t, manager, namespace1, name1, fmt.Sprint(port1), portInfo.NegName, negv1beta1.VmIpPortEndpointType, []string{negtypes.TestZone1})

	syncerKey := manager.getSyncerKey(namespace1, name1, negtypes.PortInfoMapKey{ServicePort: port1}, portInfo)
	fs := &fakeSyncer{isStopped: true, isShuttingDown: true}
	manager.syncerMap[syncerKey] = fs

	if err := manager.GC(); err != nil {
		t.Fatalf("manager.GC() failed: %v", err)
	}
	if _, err := manager.cloud.GetNetworkEndpointGroup(portInfo.NegName, negtypes.TestZone1, meta.VersionGA, klog.TODO()); err != nil {
		t.Errorf("expected GCE NEG to remain while syncer is shutting down, got err: %v", err)
	}
	if _, err := manager.svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(namespace1).Get(context2.Background(), portInfo.NegName, metav1.GetOptions{}); err != nil {
		t.Errorf("expected SvcNEG CR to remain while syncer is shutting down, got err: %v", err)
	}

	// Once shutdown completes, GC removes the syncer, GCE NEG, and CR.
	fs.isShuttingDown = false
	if err := manager.GC(); err != nil {
		t.Fatalf("manager.GC() after shutdown failed: %v", err)
	}
	if _, err := manager.cloud.GetNetworkEndpointGroup(portInfo.NegName, negtypes.TestZone1, meta.VersionGA, klog.TODO()); !utils.IsNotFoundError(err) {
		t.Errorf("expected GCE NEG to be deleted once syncer finished shutting down, got err: %v", err)
	}
	if _, err := manager.svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(namespace1).Get(context2.Background(), portInfo.NegName, metav1.GetOptions{}); err == nil {
		t.Errorf("expected SvcNEG CR to be deleted once syncer finished shutting down")
	}
}

func TestGCTBDOnlyDeletesTBDNegsForActiveService(t *testing.T) {
	t.Parallel()

	manager, _, _, err := NewTestSyncerManager(fake.NewSimpleClientset())
	if err != nil {
		t.Fatalf("failed to create test syncer manager: %v", err)
	}
	defer manager.ShutDown()

	portMap := newTestPortInfoMap(manager.namer)
	primaryNegName := portMap[negtypes.PortInfoMapKey{ServicePort: port1}].NegName
	tbdNegName := primaryNegName + "-tbd"
	reactivatedNegName := primaryNegName + "-reactivated"

	_, cr := setupGCNEGAndCR(t, manager, namespace1, name1, fmt.Sprint(port1), primaryNegName, negv1beta1.VmIpPortEndpointType, []string{negtypes.TestZone1})
	desc := utils.StandardNEGDescription{
		ClusterUID:  string(manager.kubeSystemUID),
		Namespace:   namespace1,
		ServiceName: name1,
		Port:        fmt.Sprint(port1),
	}.String()
	addTBDRef := func(negName, zone string) negv1beta1.NegObjectReference {
		if err := manager.cloud.CreateNetworkEndpointGroup(&composite.NetworkEndpointGroup{
			Version:             meta.VersionGA,
			Name:                negName,
			NetworkEndpointType: string(negv1beta1.VmIpPortEndpointType),
			Description:         desc,
		}, zone, klog.TODO()); err != nil {
			t.Fatalf("failed to create GCE NEG %s in %s: %v", negName, zone, err)
		}
		return negv1beta1.NegObjectReference{
			SelfLink:            cloud.SelfLink(meta.VersionGA, "mock-project", "networkEndpointGroups", meta.ZonalKey(negName, zone)),
			NetworkEndpointType: negv1beta1.VmIpPortEndpointType,
			State:               negv1beta1.ToBeDeletedState,
		}
	}
	cr.Status.NetworkEndpointGroups = append(
		cr.Status.NetworkEndpointGroups,
		addTBDRef(tbdNegName, negtypes.TestZone2),
		addTBDRef(reactivatedNegName, negtypes.TestZone3),
	)
	staleSnapshotCR := cr.DeepCopy()

	// Mark the Service active in desired state.
	manager.InitializeDesiredState(map[apitypes.NamespacedName]negtypes.PortInfoMap{
		{Namespace: namespace1, Name: name1}: portMap,
	})

	// Simulate reactivatedNegName flipping back to ACTIVE in both API server and lister after the candidate snapshot.
	latestCR := staleSnapshotCR.DeepCopy()
	latestCR.Status.NetworkEndpointGroups[2].State = negv1beta1.ActiveState
	if _, err := manager.svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(namespace1).Update(context2.Background(), latestCR, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("failed to update SvcNEG CR with reactivated ref: %v", err)
	}
	manager.svcNegLister.Update(latestCR)

	if errs := manager.processNEGDeletionCandidate(deletionCandidate{neg: staleSnapshotCR, tbdOnly: true}, []string{negtypes.TestZone1, negtypes.TestZone2, negtypes.TestZone3}); len(errs) != 0 {
		t.Fatalf("processNEGDeletionCandidate(tbdOnly) returned errors: %v", errs)
	}

	// Still-TBD NEG must be deleted; ACTIVE and reactivated NEGs must remain.
	if _, err := manager.cloud.GetNetworkEndpointGroup(tbdNegName, negtypes.TestZone2, meta.VersionGA, klog.TODO()); !utils.IsNotFoundError(err) {
		t.Errorf("expected TO_BE_DELETED NEG %s to be deleted, got err: %v", tbdNegName, err)
	}
	if _, err := manager.cloud.GetNetworkEndpointGroup(primaryNegName, negtypes.TestZone1, meta.VersionGA, klog.TODO()); err != nil {
		t.Errorf("expected ACTIVE NEG %s to remain, got err: %v", primaryNegName, err)
	}
	if _, err := manager.cloud.GetNetworkEndpointGroup(reactivatedNegName, negtypes.TestZone3, meta.VersionGA, klog.TODO()); err != nil {
		t.Errorf("expected reactivated NEG %s to remain, got err: %v", reactivatedNegName, err)
	}

	// Patched SvcNEG CR must keep primary and reactivated refs in ACTIVE state and remove only the deleted TBD ref.
	gotCR, err := manager.svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(namespace1).Get(context2.Background(), primaryNegName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("expected SvcNEG CR to remain for active Service, got err: %v", err)
	}
	wantRefs := []negv1beta1.NegObjectReference{
		latestCR.Status.NetworkEndpointGroups[0],
		latestCR.Status.NetworkEndpointGroups[2],
	}
	if diff := cmp.Diff(wantRefs, gotCR.Status.NetworkEndpointGroups); diff != "" {
		t.Errorf("patched SvcNEG status refs mismatch (-want +got):\n%s", diff)
	}
}
