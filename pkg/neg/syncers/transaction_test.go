/*
Copyright 2018 The Kubernetes Authors.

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

package syncers

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/gke-enterprise-mt/pkg/mtmetrics"
	nodetopologyv1 "github.com/GoogleCloudPlatform/gke-networking-api/apis/nodetopology/v1"
	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud"
	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud/filter"
	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud/meta"
	"github.com/google/go-cmp/cmp"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
	corev1 "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/cloud-provider-gcp/providers/gce"
	negbindingv1beta1 "k8s.io/ingress-gce/pkg/apis/negbinding/v1beta1"
	negv1beta1 "k8s.io/ingress-gce/pkg/apis/svcneg/v1beta1"
	"k8s.io/ingress-gce/pkg/composite"
	"k8s.io/ingress-gce/pkg/flags"
	l4annotations "k8s.io/ingress-gce/pkg/l4/annotations"
	"k8s.io/ingress-gce/pkg/neg/metrics"
	"k8s.io/ingress-gce/pkg/neg/metrics/metricscollector"
	"k8s.io/ingress-gce/pkg/neg/readiness"
	"k8s.io/ingress-gce/pkg/neg/syncers/labels"
	"k8s.io/ingress-gce/pkg/neg/syncers/negstatushandler"
	negtypes "k8s.io/ingress-gce/pkg/neg/types"
	"k8s.io/ingress-gce/pkg/neg/types/shared"
	"k8s.io/ingress-gce/pkg/negannotation"
	fakenegbinding "k8s.io/ingress-gce/pkg/negbinding/client/clientset/versioned/fake"
	informernegbinding "k8s.io/ingress-gce/pkg/negbinding/client/informers/externalversions/negbinding/v1beta1"
	"k8s.io/ingress-gce/pkg/network"
	"k8s.io/ingress-gce/pkg/nodetopology"
	"k8s.io/ingress-gce/pkg/test"
	"k8s.io/ingress-gce/pkg/utils"
	"k8s.io/ingress-gce/pkg/utils/endpointslices"
	"k8s.io/ingress-gce/pkg/utils/namer"
	"k8s.io/ingress-gce/pkg/utils/zonegetter"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
)

const (
	// test zone and instances in the zones
	// TODO - use negtypes.TestZone consts instead.
	testZone1            = "zone1"
	testInstance1        = "instance1"
	testInstance2        = "instance2"
	testZone2            = "zone2"
	testInstance3        = "instance3"
	testInstance4        = "instance4"
	testInstance5        = "instance5"
	testInstance6        = "instance6"
	testUnreadyInstance1 = "unready-instance1"
	testUnreadyInstance2 = "unready-instance2"

	defaultTestSubnet    = "default"
	additionalTestSubnet = "additional-subnet"
	secondaryTestSubnet1 = "secondary1"
	secondaryTestSubnet2 = "secondary2"
)

type fakeTopologyProvider struct {
	subnets []nodetopologyv1.SubnetConfig
	zones   shared.ZonesPerSubnetMap
	err     error
}

func (f *fakeTopologyProvider) ListSubnetsInDefaultNetwork(logger klog.Logger) []nodetopologyv1.SubnetConfig {
	return f.subnets
}

func (f *fakeTopologyProvider) ListZonesPerSubnet(filter zonegetter.Filter, networkInfo network.NetworkInfo, logger klog.Logger) (shared.ZonesPerSubnetMap, error) {
	return f.zones, f.err
}

type testNegBindingRegistry struct {
	owners map[string]string
}

func (r *testNegBindingRegistry) GetOwner(negName string) string {
	return r.owners[negName]
}

func TestTransactionSyncNetworkEndpoints(t *testing.T) {
	t.Parallel()

	fakeGCE := gce.NewFakeGCECloud(test.DefaultTestClusterValues())
	negtypes.MockNetworkEndpointAPIs(fakeGCE)
	fakeCloud := negtypes.NewAdapter(fakeGCE, negtypes.NewTestContext().NegMetrics)
	testNegTypes := []negtypes.NetworkEndpointType{
		negtypes.VmIpEndpointType,
		negtypes.VmIpPortEndpointType,
	}

	for _, testNegType := range testNegTypes {
		_, transactionSyncer, err := newTestTransactionSyncer(fakeCloud, testNegType, "")
		if err != nil {
			t.Fatalf("failed to initialize transaction syncer: %v", err)
		}

		createAndAddMockSvcNEG(t, transactionSyncer)

		if _, err := transactionSyncer.ensureNetworkEndpointGroups(); err != nil {
			t.Errorf("Expect error == nil, but got %v", err)
		}
		var targetPort string
		if testNegType == negtypes.VmIpPortEndpointType {
			targetPort = "8080"
		}

		// Verify the NEGs are created as expected
		ret, _ := transactionSyncer.cloud.AggregatedListNetworkEndpointGroup(transactionSyncer.NegSyncerKey.GetAPIVersion(), klog.TODO())
		// Though the test cases below only add instances in zone1 and zone2, NEGs will be created in zone3 or zone4 as well since fakeZoneGetter includes those zones.
		var expectZones []string
		if testNegType == negtypes.VmIpEndpointType {
			expectZones = []string{negtypes.TestZone1, negtypes.TestZone2, negtypes.TestZone3}
		} else {
			expectZones = []string{negtypes.TestZone1, negtypes.TestZone2, negtypes.TestZone4}
		}
		retZones := sets.NewString()

		for key := range ret {
			retZones.Insert(key.Zone)
		}
		for _, zone := range expectZones {
			_, ok := retZones[zone]
			if !ok {
				t.Errorf("Failed to find zone %q from ret %v for negType %v", zone, ret, testNegType)
				continue
			}
		}
		for _, neg := range ret {
			if neg.Name != transactionSyncer.NegName {
				t.Errorf("Unexpected neg %q, expected %q", neg.Name, transactionSyncer.NegName)
			}
			if neg.NetworkEndpointType != string(testNegType) {
				t.Errorf("Unexpected neg type %q, expected %q", neg.NetworkEndpointType, testNegType)
			}
			if neg.Description == "" {
				t.Errorf("Neg Description should be populated when NEG CRD is enabled")
			}
		}

		testCases := []struct {
			desc            string
			addEndpoints    map[negtypes.NEGLocation]negtypes.NetworkEndpointSet
			removeEndpoints map[negtypes.NEGLocation]negtypes.NetworkEndpointSet
			expectEndpoints map[negtypes.NEGLocation]negtypes.NetworkEndpointSet
		}{
			{
				desc:            "no endpoints to add or remove",
				addEndpoints:    map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
				removeEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
				expectEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
			},
			{
				desc: "add some endpoints",
				addEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.1"), 10, testInstance1, targetPort)).Union(generateEndpointSet(net.ParseIP("1.1.2.1"), 10, testInstance2, targetPort)),
					{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, targetPort)).Union(generateEndpointSet(net.ParseIP("1.1.4.1"), 10, testInstance4, targetPort)),
				},
				removeEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
				expectEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.1"), 10, testInstance1, targetPort)).Union(generateEndpointSet(net.ParseIP("1.1.2.1"), 10, testInstance2, targetPort)),
					{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, targetPort)).Union(generateEndpointSet(net.ParseIP("1.1.4.1"), 10, testInstance4, targetPort)),
				},
			},
			{
				desc:         "remove some endpoints",
				addEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
				removeEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.1"), 10, testInstance1, targetPort)).Union(generateEndpointSet(net.ParseIP("1.1.2.1"), 10, testInstance2, targetPort)),
				},
				expectEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, targetPort)).Union(generateEndpointSet(net.ParseIP("1.1.4.1"), 10, testInstance4, targetPort)),
				},
			},
			{
				desc: "add duplicate endpoints",
				addEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, targetPort)).Union(generateEndpointSet(net.ParseIP("1.1.4.1"), 10, testInstance4, targetPort)),
				},
				removeEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
				expectEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, targetPort)).Union(generateEndpointSet(net.ParseIP("1.1.4.1"), 10, testInstance4, targetPort)),
				},
			},
			{
				desc: "add and remove endpoints",
				addEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.1"), 10, testInstance1, targetPort)),
				},
				removeEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, targetPort)).Union(generateEndpointSet(net.ParseIP("1.1.4.1"), 10, testInstance4, targetPort)),
				},
				expectEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.1"), 10, testInstance1, targetPort)),
				},
			},
			{
				desc: "add more endpoints",
				addEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, targetPort)),
				},
				removeEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
				expectEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.1"), 10, testInstance1, targetPort)),
					{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, targetPort)),
				},
			},
			{
				desc: "add and remove endpoints in both zones",
				addEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.2.1"), 10, testInstance2, targetPort)),
					{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.4.1"), 10, testInstance4, targetPort)),
				},
				removeEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.1"), 10, testInstance1, targetPort)),
					{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, targetPort)),
				},
				expectEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.2.1"), 10, testInstance2, targetPort)),
					{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.4.1"), 10, testInstance4, targetPort)),
				},
			},
			{
				desc: "add more than MAX_NETWORK_ENDPOINTS_PER_BATCH endpoints in a single sync",
				addEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("10.0.0.1"), MAX_NETWORK_ENDPOINTS_PER_BATCH+1, testInstance1, targetPort)),
				},
				removeEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
				expectEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.2.1"), 10, testInstance2, targetPort)).Union(generateEndpointSet(net.ParseIP("10.0.0.1"), MAX_NETWORK_ENDPOINTS_PER_BATCH+1, testInstance1, targetPort)),
					{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.4.1"), 10, testInstance4, targetPort)),
				},
			},
			{
				desc:         "remove more than MAX_NETWORK_ENDPOINTS_PER_BATCH endpoints in a single sync",
				addEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
				removeEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("10.0.0.1"), MAX_NETWORK_ENDPOINTS_PER_BATCH+1, testInstance1, targetPort)),
				},
				expectEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.2.1"), 10, testInstance2, targetPort)),
					{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.4.1"), 10, testInstance4, targetPort)),
				},
			},
		}

		for _, tc := range testCases {
			// TODO(gauravkghildiyal): When the DualStack Migrator is fully
			// implemented, check if we need to cover scenarios where `migrationZone`
			// is not empty.
			err := transactionSyncer.syncNetworkEndpoints(tc.addEndpoints, tc.removeEndpoints, labels.EndpointPodLabelMap{}, negtypes.NEGLocation{}, false)
			if err != nil {
				t.Errorf("For case %q, syncNetworkEndpoints() got %v, want nil", tc.desc, err)
			}

			if err := waitForTransactions(transactionSyncer); err != nil {
				t.Errorf("For case %q, waitForTransactions() got %v, want nil", tc.desc, err)
			}

			for negLocation, endpoints := range tc.expectEndpoints {
				list, err := fakeCloud.ListNetworkEndpoints(transactionSyncer.NegSyncerKey.NegName, negLocation.Zone, false, transactionSyncer.NegSyncerKey.GetAPIVersion(), klog.TODO())
				if err != nil {
					t.Errorf("For case %q, ListNetworkEndpoints() got %v, want nil", tc.desc, err)
				}

				endpointSet := negtypes.NewNetworkEndpointSet()
				for _, ep := range list {
					tmp := negtypes.NetworkEndpoint{IP: ep.NetworkEndpoint.IpAddress, Node: ep.NetworkEndpoint.Instance}
					if testNegType == negtypes.VmIpPortEndpointType {
						tmp.Port = strconv.FormatInt(ep.NetworkEndpoint.Port, 10)
					}
					endpointSet.Insert(tmp)
				}

				if !endpoints.Equal(endpointSet) {
					t.Errorf("For case %q, in zone %q, negType %q, endpointSets endpoints == %v, but got %v, difference: \n(want - got) = %v\n(got - want) = %v", tc.desc, negLocation.Zone, testNegType, endpoints, endpointSet, endpoints.Difference(endpointSet), endpointSet.Difference(endpoints))
				}
			}
		}
		transactionSyncer.cloud.DeleteNetworkEndpointGroup(transactionSyncer.NegName, negtypes.TestZone1, transactionSyncer.NegSyncerKey.GetAPIVersion(), klog.TODO())
		transactionSyncer.cloud.DeleteNetworkEndpointGroup(transactionSyncer.NegName, negtypes.TestZone2, transactionSyncer.NegSyncerKey.GetAPIVersion(), klog.TODO())
		transactionSyncer.cloud.DeleteNetworkEndpointGroup(transactionSyncer.NegName, negtypes.TestZone3, transactionSyncer.NegSyncerKey.GetAPIVersion(), klog.TODO())
		transactionSyncer.cloud.DeleteNetworkEndpointGroup(transactionSyncer.NegName, negtypes.TestZone4, transactionSyncer.NegSyncerKey.GetAPIVersion(), klog.TODO())
	}
}

func TestTransactionSyncNetworkEndpointsMSC(t *testing.T) {
	vals := gce.DefaultTestClusterValues()
	vals.SubnetworkURL = defaultTestSubnetURL
	fakeGCE := gce.NewFakeGCECloud(vals)
	negtypes.MockNetworkEndpointAPIs(fakeGCE)
	fakeCloud := negtypes.NewAdapter(fakeGCE, negtypes.NewTestContext().NegMetrics)
	testNegTypes := []negtypes.NetworkEndpointType{
		negtypes.VmIpEndpointType,
		negtypes.VmIpPortEndpointType,
	}

	prevFlag := flags.F.EnableMultiSubnetClusterPhase1
	currNodeTopologyCRName := flags.F.NodeTopologyCRName
	defer func() {
		flags.F.EnableMultiSubnetClusterPhase1 = prevFlag
		flags.F.NodeTopologyCRName = currNodeTopologyCRName
	}()
	flags.F.EnableMultiSubnetClusterPhase1 = true
	flags.F.NodeTopologyCRName = "default"

	nodeTopologyCrWithAdditionalSubnets := nodetopologyv1.NodeTopology{
		TypeMeta: metav1.TypeMeta{
			Kind:       "NodeTopology",
			APIVersion: "networking.gke.io/v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: "default",
		},
		Status: nodetopologyv1.NodeTopologyStatus{
			Subnets: []nodetopologyv1.SubnetConfig{
				{Name: defaultTestSubnet, SubnetPath: fmt.Sprintf("projects/mock-project/regions/test-region/subnetworks/%s", defaultTestSubnet)},
				{Name: additionalTestSubnet, SubnetPath: fmt.Sprintf("projects/mock-project/regions/test-region/subnetworks/%s", additionalTestSubnet)},
			},
		},
	}

	for _, testNegType := range testNegTypes {
		_, transactionSyncer, err := newTestTransactionSyncer(fakeCloud, testNegType, "")
		if err != nil {
			t.Fatalf("failed to initialize transaction syncer: %v", err)
		}
		createAndAddMockSvcNEG(t, transactionSyncer)

		if err := zonegetter.AddNodeTopologyCR(transactionSyncer.topologyProvider.(*zonegetter.ZoneGetter), &nodeTopologyCrWithAdditionalSubnets); err != nil {
			t.Fatalf("Failed to add node topology CR: %v", err)
		}
		zonegetter.SetNodeTopologyHasSynced(transactionSyncer.topologyProvider.(*zonegetter.ZoneGetter), func() bool { return true })

		// Though the test cases below only add instances in zone1 and zone2, NEGs will be created in zone3 or zone4 as well since fakeZoneGetter includes those zones.
		expectZones := []string{negtypes.TestZone1, negtypes.TestZone2, negtypes.TestZone4}
		if testNegType == negtypes.VmIpEndpointType {
			expectZones = []string{negtypes.TestZone1, negtypes.TestZone2, negtypes.TestZone3}
		}

		zg := transactionSyncer.topologyProvider.(*zonegetter.ZoneGetter)
		// Add nodes for additionalTestSubnet in expectZones so ListZonesForSubnet finds them
		for _, zone := range expectZones {
			nodeName := fmt.Sprintf("additional-node-%s-%s", zone, additionalTestSubnet)
			if err := addFakeNodeWithSubnet(zg, transactionSyncer.nodeLister, nodeName, zone, additionalTestSubnet); err != nil {
				t.Fatalf("Failed to add fake node for additional subnet: %v", err)
			}
		}

		nonDefaultNegName, err := transactionSyncer.getNonDefaultSubnetNEGName(additionalTestSubnet)
		if err != nil {
			t.Fatalf("Failed to get non-default subnet NEG name: %v", err)
		}

		if _, err := transactionSyncer.ensureNetworkEndpointGroups(); err != nil {
			t.Errorf("Expect error == nil, but got %v", err)
		}
		var targetPort string
		if testNegType == negtypes.VmIpPortEndpointType {
			targetPort = "8080"
		}

		// Verify the NEGs are created as expected
		ret, _ := transactionSyncer.cloud.AggregatedListNetworkEndpointGroup(transactionSyncer.NegSyncerKey.GetAPIVersion(), klog.TODO())

		retZones := sets.NewString()

		for key := range ret {
			retZones.Insert(key.Zone)
		}
		for _, zone := range expectZones {
			_, ok := retZones[zone]
			if !ok {
				t.Errorf("Failed to find zone %q from ret %v for negType %v", zone, ret, testNegType)
				continue
			}
		}
		for _, neg := range ret {
			if neg.NetworkEndpointType != string(testNegType) {
				t.Errorf("Unexpected neg type %q for neg %q, expected %q", neg.NetworkEndpointType, neg.Name, testNegType)
			}
			if neg.Description == "" {
				t.Errorf("Neg Description should be populated when NEG CRD is enabled")
			}
		}

		testCases := []struct {
			desc            string
			addEndpoints    map[negtypes.NEGLocation]negtypes.NetworkEndpointSet
			removeEndpoints map[negtypes.NEGLocation]negtypes.NetworkEndpointSet
			expectEndpoints map[negtypes.NEGLocation]negtypes.NetworkEndpointSet
		}{
			{
				desc:            "no endpoints to add or remove",
				addEndpoints:    map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
				removeEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
				expectEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
			},
			{
				desc: "add some endpoints",
				addEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.1"), 10, testInstance1, targetPort)).Union(generateEndpointSet(net.ParseIP("1.1.2.1"), 10, testInstance2, targetPort)),
					{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, targetPort)).Union(generateEndpointSet(net.ParseIP("1.1.4.1"), 10, testInstance4, targetPort)),
				},
				removeEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
				expectEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.1"), 10, testInstance1, targetPort)).Union(generateEndpointSet(net.ParseIP("1.1.2.1"), 10, testInstance2, targetPort)),
					{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, targetPort)).Union(generateEndpointSet(net.ParseIP("1.1.4.1"), 10, testInstance4, targetPort)),
				},
			},
			{
				desc:         "remove some endpoints",
				addEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
				removeEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.1"), 10, testInstance1, targetPort)).Union(generateEndpointSet(net.ParseIP("1.1.2.1"), 10, testInstance2, targetPort)),
				},
				expectEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, targetPort)).Union(generateEndpointSet(net.ParseIP("1.1.4.1"), 10, testInstance4, targetPort)),
				},
			},
			{
				desc: "add duplicate endpoints",
				addEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, targetPort)).Union(generateEndpointSet(net.ParseIP("1.1.4.1"), 10, testInstance4, targetPort)),
				},
				removeEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
				expectEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, targetPort)).Union(generateEndpointSet(net.ParseIP("1.1.4.1"), 10, testInstance4, targetPort)),
				},
			},
			{
				desc: "add and remove endpoints",
				addEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.1"), 10, testInstance1, targetPort)),
				},
				removeEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, targetPort)).Union(generateEndpointSet(net.ParseIP("1.1.4.1"), 10, testInstance4, targetPort)),
				},
				expectEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.1"), 10, testInstance1, targetPort)),
				},
			},
			{
				desc: "add more endpoints",
				addEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, targetPort)),
				},
				removeEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
				expectEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.1"), 10, testInstance1, targetPort)),
					{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, targetPort)),
				},
			},
			{
				desc: "add and remove endpoints in both zones",
				addEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.2.1"), 10, testInstance2, targetPort)),
					{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.4.1"), 10, testInstance4, targetPort)),
				},
				removeEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.1"), 10, testInstance1, targetPort)),
					{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, targetPort)),
				},
				expectEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.2.1"), 10, testInstance2, targetPort)),
					{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.4.1"), 10, testInstance4, targetPort)),
				},
			},
			{
				desc: "add endpoints in non-default subnets",
				addEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone1, Subnet: additionalTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.2.1.1"), 10, testInstance5, targetPort)),
					{Zone: testZone2, Subnet: additionalTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.2.2.1"), 10, testInstance6, targetPort)),
				},
				removeEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
				expectEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone1, Subnet: defaultTestSubnet}:    negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.2.1"), 10, testInstance2, targetPort)),
					{Zone: testZone2, Subnet: defaultTestSubnet}:    negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.4.1"), 10, testInstance4, targetPort)),
					{Zone: testZone1, Subnet: additionalTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.2.1.1"), 10, testInstance5, targetPort)),
					{Zone: testZone2, Subnet: additionalTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.2.2.1"), 10, testInstance6, targetPort)),
				},
			},
			{
				desc:         "remove endpoints in non-default subnets",
				addEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
				removeEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone1, Subnet: additionalTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.2.1.1"), 10, testInstance5, targetPort)),
					{Zone: testZone2, Subnet: additionalTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.2.2.1"), 10, testInstance6, targetPort)),
				},
				expectEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.2.1"), 10, testInstance2, targetPort)),
					{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.4.1"), 10, testInstance4, targetPort)),
				},
			},
		}

		for _, tc := range testCases {
			// TODO(gauravkghildiyal): When the DualStack Migrator is fully
			// implemented, check if we need to cover scenarios where `migrationZone`
			// is not empty.
			err := transactionSyncer.syncNetworkEndpoints(tc.addEndpoints, tc.removeEndpoints, labels.EndpointPodLabelMap{}, negtypes.NEGLocation{}, false)
			if err != nil {
				t.Errorf("For case %q, syncNetworkEndpoints() got %v, want nil", tc.desc, err)
			}

			if err := waitForTransactions(transactionSyncer); err != nil {
				t.Errorf("For case %q, waitForTransactions() got %v, want nil", tc.desc, err)
			}

			for negLocation, endpoints := range tc.expectEndpoints {
				negName := transactionSyncer.NegSyncerKey.NegName
				if negLocation.Subnet != defaultTestSubnet {
					negName = nonDefaultNegName
				}
				list, err := fakeCloud.ListNetworkEndpoints(negName, negLocation.Zone, false, transactionSyncer.NegSyncerKey.GetAPIVersion(), klog.TODO())
				if err != nil {
					t.Errorf("For case %q, ListNetworkEndpoints() got %v, want nil", tc.desc, err)
				}

				endpointSet := negtypes.NewNetworkEndpointSet()
				for _, ep := range list {
					tmp := negtypes.NetworkEndpoint{IP: ep.NetworkEndpoint.IpAddress, Node: ep.NetworkEndpoint.Instance}
					if testNegType == negtypes.VmIpPortEndpointType {
						tmp.Port = strconv.FormatInt(ep.NetworkEndpoint.Port, 10)
					}
					endpointSet.Insert(tmp)
				}

				if !endpoints.Equal(endpointSet) {
					t.Errorf("For case %q, in zone %q, negType %q, endpointSets endpoints == %v, but got %v, difference: \n(want - got) = %v\n(got - want) = %v", tc.desc, negLocation.Zone, testNegType, endpoints, endpointSet, endpoints.Difference(endpointSet), endpointSet.Difference(endpoints))
				}
			}
		}
		transactionSyncer.cloud.DeleteNetworkEndpointGroup(transactionSyncer.NegName, negtypes.TestZone1, transactionSyncer.NegSyncerKey.GetAPIVersion(), klog.TODO())
		transactionSyncer.cloud.DeleteNetworkEndpointGroup(transactionSyncer.NegName, negtypes.TestZone2, transactionSyncer.NegSyncerKey.GetAPIVersion(), klog.TODO())
		transactionSyncer.cloud.DeleteNetworkEndpointGroup(transactionSyncer.NegName, negtypes.TestZone3, transactionSyncer.NegSyncerKey.GetAPIVersion(), klog.TODO())
		transactionSyncer.cloud.DeleteNetworkEndpointGroup(transactionSyncer.NegName, negtypes.TestZone4, transactionSyncer.NegSyncerKey.GetAPIVersion(), klog.TODO())
		transactionSyncer.cloud.DeleteNetworkEndpointGroup(nonDefaultNegName, negtypes.TestZone1, transactionSyncer.NegSyncerKey.GetAPIVersion(), klog.TODO())
		transactionSyncer.cloud.DeleteNetworkEndpointGroup(nonDefaultNegName, negtypes.TestZone2, transactionSyncer.NegSyncerKey.GetAPIVersion(), klog.TODO())
		transactionSyncer.cloud.DeleteNetworkEndpointGroup(nonDefaultNegName, negtypes.TestZone3, transactionSyncer.NegSyncerKey.GetAPIVersion(), klog.TODO())
		transactionSyncer.cloud.DeleteNetworkEndpointGroup(nonDefaultNegName, negtypes.TestZone4, transactionSyncer.NegSyncerKey.GetAPIVersion(), klog.TODO())
	}
}

func TestNegNameMultiNetworking(t *testing.T) {
	prevFlag := flags.F.EnableMultiSubnetClusterPhase1
	defer func() { flags.F.EnableMultiSubnetClusterPhase1 = prevFlag }()
	flags.F.EnableMultiSubnetClusterPhase1 = true

	fakeGCE := gce.NewFakeGCECloud(test.DefaultTestClusterValues())
	negtypes.MockNetworkEndpointAPIs(fakeGCE)
	fakeCloud := negtypes.NewAdapter(fakeGCE, negtypes.NewTestContext().NegMetrics)
	subnetInDefaultNetwork := fakeCloud.SubnetworkURL()
	secondaryNetwork := "projects/mock-project/global/networks/multi-net-secondary-network"
	subnetInSecondaryNetwork := "projects/mock-project/regions/test-region/subnetworks/multi-net-secondary-subnet"
	netInfo := network.NetworkInfo{IsDefault: false, NetworkURL: secondaryNetwork, SubnetworkURL: subnetInSecondaryNetwork}

	_, transactionSyncer, err := newTestTransactionSyncerWithNetInfo(fakeCloud, negtypes.VmIpEndpointType, "", netInfo)
	if err != nil {
		t.Fatalf("failed to initialize transaction syncer: %v", err)
	}

	subnetName, err := utils.KeyName(subnetInSecondaryNetwork)
	if err != nil {
		t.Fatalf("Failed to parse subnet name: %v", err)
	}

	defaultSubnet, err := utils.KeyName(subnetInDefaultNetwork)
	if err != nil {
		t.Fatalf("Failed to parse default subnet name: %v", err)
	}

	zg := transactionSyncer.topologyProvider.(*zonegetter.ZoneGetter)
	nodeTopologyCR := &nodetopologyv1.NodeTopology{
		ObjectMeta: metav1.ObjectMeta{
			Name: flags.F.NodeTopologyCRName,
		},
		Status: nodetopologyv1.NodeTopologyStatus{
			Subnets: []nodetopologyv1.SubnetConfig{
				{Name: defaultSubnet, SubnetPath: subnetInDefaultNetwork},
				{Name: subnetName, SubnetPath: subnetInSecondaryNetwork},
			},
		},
	}
	if err := zonegetter.AddNodeTopologyCR(zg, nodeTopologyCR); err != nil {
		t.Fatalf("failed to add node topology CR: %v", err)
	}

	zonegetter.SetNodeTopologyHasSynced(zg, func() bool { return true })
	for _, zone := range []string{negtypes.TestZone1, negtypes.TestZone2, negtypes.TestZone3} {
		nodeName := fmt.Sprintf("additional-node-%s-%s", zone, subnetName)
		if err := addFakeNodeWithSubnet(zg, transactionSyncer.nodeLister, nodeName, zone, subnetName); err != nil {
			t.Fatalf("Failed to add fake node for secondary subnet: %v", err)
		}
	}

	createAndAddMockSvcNEG(t, transactionSyncer)

	// Start syncer without starting syncer goroutine
	(transactionSyncer.syncer.(*syncer)).stopped = false
	if _, err := transactionSyncer.ensureNetworkEndpointGroups(); err != nil {
		t.Errorf("Expect error == nil, but got %v", err)
	}

	// Verify the NEGs are created as expected
	ret, _ := transactionSyncer.cloud.AggregatedListNetworkEndpointGroup(transactionSyncer.NegSyncerKey.GetAPIVersion(), klog.TODO())
	// Though the test cases below only add instances in zone1 and zone2, NEGs will be created in zone3 or zone4 as well since fakeZoneGetter includes those zones.
	expectZones := []string{negtypes.TestZone1, negtypes.TestZone2, negtypes.TestZone3}
	retZones := sets.NewString()

	for key := range ret {
		retZones.Insert(key.Zone)
	}
	for _, zone := range expectZones {
		_, ok := retZones[zone]
		if !ok {
			t.Errorf("Failed to find zone %q from ret %v for negType %v", zone, ret, negtypes.VmIpEndpointType)
			continue
		}
	}

	err = transactionSyncer.syncInternal()
	if err != nil {
		t.Errorf("unexpected error when syncing: %s", err)
	}

	for _, neg := range ret {
		if neg.Name != transactionSyncer.NegName {
			t.Errorf("Unexpected neg %q, expected %q", neg.Name, transactionSyncer.NegName)
		}
		if neg.NetworkEndpointType != string(negtypes.VmIpEndpointType) {
			t.Errorf("Unexpected neg type %q, expected %q", neg.NetworkEndpointType, negtypes.VmIpEndpointType)
		}
		if neg.Description == "" {
			t.Errorf("Neg Description should be populated when NEG CRD is enabled")
		}
		if neg.Subnetwork != subnetInSecondaryNetwork {
			t.Errorf("Neg subnetwork URL is incorrect. Got %s, Expected %s", neg.Subnetwork, subnetInSecondaryNetwork)
		}
	}

	// Ensure that endpoints get correctly added to the NEGs in the secondary
	// VPC under multi-networking scenario.
	wantEndpointsCount := 3
	addEndpoints := map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
		{Zone: negtypes.TestZone1, Subnet: subnetInDefaultNetwork}: generateEndpointSet(net.ParseIP("1.1.1.1"), wantEndpointsCount, "instance-name", "8080"),
	}
	err = transactionSyncer.syncNetworkEndpoints(addEndpoints, nil, nil, negtypes.NEGLocation{}, false)
	if err != nil {
		t.Errorf("syncNetworkEndpoints(...) returned unexpected error: %v", err)
	}
	if err := waitForTransactions(transactionSyncer); err != nil {
		t.Fatalf("Errored while waiting for the syncNetworkEndpoint transactions to complete: %v", err)
	}
	gotEndpoints, err := transactionSyncer.cloud.ListNetworkEndpoints(transactionSyncer.NegName, negtypes.TestZone1, false, transactionSyncer.NegSyncerKey.GetAPIVersion(), klog.TODO())
	if err != nil {
		t.Fatalf("transactionSyncer.cloud.ListNetworkEndpoints(%v, %v, ...) returned unexpected error: %v", transactionSyncer.NegName, negtypes.TestZone1, err)
	}
	if len(gotEndpoints) != wantEndpointsCount {
		t.Errorf("NEG %q in zone %q has %v endpoints; want %v endpionts", transactionSyncer.NegName, negtypes.TestZone1, len(gotEndpoints), wantEndpointsCount)
	}
}

func TestSyncNetworkEndpointLabel(t *testing.T) {

	var (
		l7EndpointSet1 = generateEndpointSet(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")
		l7EndpointSet2 = generateEndpointSet(net.ParseIP("1.1.2.1"), 10, testInstance2, "8080")
		l7EndpointSet3 = generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")
		l7EndpointSet4 = generateEndpointSet(net.ParseIP("1.1.4.1"), 10, testInstance4, "8080")
		l4EndpointSet1 = generateEndpointSet(net.ParseIP("1.1.1.1"), 10, testInstance1, "")
		l4EndpointSet2 = generateEndpointSet(net.ParseIP("1.1.2.1"), 10, testInstance2, "")
		l4EndpointSet3 = generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, "")
		l4EndpointSet4 = generateEndpointSet(net.ParseIP("1.1.4.1"), 10, testInstance4, "")
	)

	oldFlag := flags.F.EnableNEGLabelPropagation
	defer func() { flags.F.EnableNEGLabelPropagation = oldFlag }()

	testCases := []struct {
		desc                    string
		labelPropagationEnabled bool
		negType                 negtypes.NetworkEndpointType
		addEndpoints            map[negtypes.NEGLocation]negtypes.NetworkEndpointSet
		endpointPodLabelMap     labels.EndpointPodLabelMap
		expectedNEAnnotation    labels.PodLabelMap
	}{
		{
			"empty input",
			true,
			negtypes.VmIpPortEndpointType,
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
			labels.EndpointPodLabelMap{},
			nil,
		},
		{
			"add L4 endpoints with label map populated",
			true,
			negtypes.VmIpEndpointType,
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: testZone1}: negtypes.NewNetworkEndpointSet().Union(l4EndpointSet1).Union(l4EndpointSet2),
				{Zone: testZone2}: negtypes.NewNetworkEndpointSet().Union(l4EndpointSet3).Union(l4EndpointSet4),
			},
			generateEndpointPodLabelMap(
				map[string]negtypes.NetworkEndpointSet{
					testZone1: negtypes.NewNetworkEndpointSet().Union(l4EndpointSet1).Union(l4EndpointSet2),
					testZone2: negtypes.NewNetworkEndpointSet().Union(l4EndpointSet3).Union(l4EndpointSet4),
				},
				labels.PodLabelMap{
					"label1": "value1",
					"label2": "value2",
				},
			),
			nil,
		},
		{
			"add L4 endpoints with empty label map",
			true,
			negtypes.VmIpEndpointType,
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: testZone1}: negtypes.NewNetworkEndpointSet().Union(l4EndpointSet1).Union(l4EndpointSet2),
				{Zone: testZone2}: negtypes.NewNetworkEndpointSet().Union(l4EndpointSet3).Union(l4EndpointSet4),
			},
			generateEndpointPodLabelMap(
				map[string]negtypes.NetworkEndpointSet{
					testZone1: negtypes.NewNetworkEndpointSet().Union(l4EndpointSet1).Union(l4EndpointSet2),
					testZone2: negtypes.NewNetworkEndpointSet().Union(l4EndpointSet3).Union(l4EndpointSet4),
				},
				labels.PodLabelMap{},
			),
			nil,
		},
		{
			"add L7 endpoints label map populated",
			true,
			negtypes.VmIpPortEndpointType,
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: testZone1}: negtypes.NewNetworkEndpointSet().Union(l7EndpointSet1).Union(l7EndpointSet2),
				{Zone: testZone2}: negtypes.NewNetworkEndpointSet().Union(l7EndpointSet3).Union(l7EndpointSet4),
			},
			generateEndpointPodLabelMap(
				map[string]negtypes.NetworkEndpointSet{
					testZone1: negtypes.NewNetworkEndpointSet().Union(l7EndpointSet1).Union(l7EndpointSet2),
					testZone2: negtypes.NewNetworkEndpointSet().Union(l7EndpointSet3).Union(l7EndpointSet4),
				},
				labels.PodLabelMap{
					"label1": "value1",
					"label2": "value2",
				},
			),
			labels.PodLabelMap{
				"label1": "value1",
				"label2": "value2",
			},
		},
		{
			"add L7 endpoints with empty label map",
			true,
			negtypes.VmIpPortEndpointType,
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: testZone1}: negtypes.NewNetworkEndpointSet().Union(l7EndpointSet1).Union(l7EndpointSet2),
				{Zone: testZone2}: negtypes.NewNetworkEndpointSet().Union(l7EndpointSet3).Union(l7EndpointSet4),
			},
			generateEndpointPodLabelMap(
				map[string]negtypes.NetworkEndpointSet{
					testZone1: negtypes.NewNetworkEndpointSet().Union(l7EndpointSet1).Union(l7EndpointSet2),
					testZone2: negtypes.NewNetworkEndpointSet().Union(l7EndpointSet3).Union(l7EndpointSet4),
				},
				labels.PodLabelMap{},
			),
			nil,
		},
		{
			"add L7 endpoints label map populated, but EnableNEGLabelPropagation flag disabled",
			false,
			negtypes.VmIpPortEndpointType,
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: testZone1}: negtypes.NewNetworkEndpointSet().Union(l7EndpointSet1).Union(l7EndpointSet2),
				{Zone: testZone2}: negtypes.NewNetworkEndpointSet().Union(l7EndpointSet3).Union(l7EndpointSet4),
			},
			generateEndpointPodLabelMap(
				map[string]negtypes.NetworkEndpointSet{
					testZone1: negtypes.NewNetworkEndpointSet().Union(l7EndpointSet1).Union(l7EndpointSet2),
					testZone2: negtypes.NewNetworkEndpointSet().Union(l7EndpointSet3).Union(l7EndpointSet4),
				},
				labels.PodLabelMap{
					"label1": "value1",
					"label2": "value2",
				},
			),
			nil,
		},
	}

	for _, tc := range testCases {
		flags.F.EnableNEGLabelPropagation = tc.labelPropagationEnabled
		vals := gce.DefaultTestClusterValues()
		vals.SubnetworkURL = defaultTestSubnetURL
		fakeGCE := gce.NewFakeGCECloud(vals)
		negtypes.MockNetworkEndpointAPIs(fakeGCE)
		fakeCloud := negtypes.NewAdapter(fakeGCE, negtypes.NewTestContext().NegMetrics)
		_, transactionSyncer, err := newTestTransactionSyncer(fakeCloud, tc.negType, "")
		if err != nil {
			t.Fatalf("failed to initialize transaction syncer: %v", err)
		}

		createAndAddMockSvcNEG(t, transactionSyncer)

		if _, err := transactionSyncer.ensureNetworkEndpointGroups(); err != nil {
			t.Errorf("Expect error == nil, but got %v", err)
		}
		err = transactionSyncer.syncNetworkEndpoints(tc.addEndpoints, map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{}, tc.endpointPodLabelMap, negtypes.NEGLocation{}, false)
		if err != nil {
			t.Errorf("For case %q, syncNetworkEndpoints() got %v, want nil", tc.desc, err)
		}
		if err := waitForTransactions(transactionSyncer); err != nil {
			t.Errorf("For case %q, waitForTransactions() got %v, want nil", tc.desc, err)
		}

		for negLocation := range tc.addEndpoints {
			list, err := fakeCloud.ListNetworkEndpoints(transactionSyncer.NegSyncerKey.NegName, negLocation.Zone, false, transactionSyncer.NegSyncerKey.GetAPIVersion(), klog.TODO())
			if err != nil {
				t.Errorf("For case %q, ListNetworkEndpoints() got %v, want nil", tc.desc, err)
			}
			for _, ep := range list {
				if fmt.Sprint(ep.NetworkEndpoint.Annotations) != fmt.Sprint(tc.expectedNEAnnotation) {
					t.Errorf("For case %s, endpoint annotation got %v, want %v", tc.desc, ep.NetworkEndpoint.Annotations, tc.expectedNEAnnotation)
				}
			}
		}
	}

}

func TestCommitTransaction(t *testing.T) {
	t.Parallel()
	vals := gce.DefaultTestClusterValues()
	vals.SubnetworkURL = defaultTestSubnetURL
	s, transactionSyncer, err := newTestTransactionSyncer(negtypes.NewAdapter(gce.NewFakeGCECloud(vals), negtypes.NewTestContext().NegMetrics), negtypes.VmIpPortEndpointType, "")
	if err != nil {
		t.Fatalf("failed to initialize transaction syncer: %v", err)
	}
	// use testSyncer to track the number of Sync got triggered
	testSyncer := &testSyncer{s.(*syncer), 0}
	testRetryer := &testRetryHandler{ts: testSyncer}
	transactionSyncer.syncer = testSyncer
	// assume NEG is initialized
	transactionSyncer.needInit = false
	transactionSyncer.retry = testRetryer

	testCases := []struct {
		desc             string
		err              error
		endpointMap      map[negtypes.NetworkEndpoint]*composite.NetworkEndpoint
		table            func() networkEndpointTransactionTable
		expect           func() networkEndpointTransactionTable
		expectSyncCount  int
		expectRetryCount int
		expectNeedInit   bool
		operation        transactionOp
	}{
		{
			"empty inputs",
			nil,
			map[negtypes.NetworkEndpoint]*composite.NetworkEndpoint{},
			func() networkEndpointTransactionTable { return NewTransactionTable() },
			func() networkEndpointTransactionTable { return NewTransactionTable() },
			1,
			0,
			false,
			attachOp,
		},
		{
			"attach 10 endpoints on 1 instance successfully",
			nil,
			generateEndpointBatch(generateEndpointSet(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080"), labels.EndpointPodLabelMap{}),
			func() networkEndpointTransactionTable {
				table := NewTransactionTable()
				generateTransaction(table, transactionEntry{Zone: testZone1, Operation: attachOp}, net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")
				return table
			},
			func() networkEndpointTransactionTable { return NewTransactionTable() },
			2,
			0,
			false,
			attachOp,
		},
		{
			"detach 20 endpoints on 2 instances successfully",
			nil,
			generateEndpointBatch(negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")).Union(generateEndpointSet(net.ParseIP("1.1.2.1"), 10, testInstance2, "8080")), labels.EndpointPodLabelMap{}),
			func() networkEndpointTransactionTable {
				table := NewTransactionTable()
				generateTransaction(table, transactionEntry{Zone: testZone1, Operation: detachOp}, net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")
				generateTransaction(table, transactionEntry{Zone: testZone1, Operation: detachOp}, net.ParseIP("1.1.2.1"), 10, testInstance2, "8080")
				return table
			},
			func() networkEndpointTransactionTable { return NewTransactionTable() },
			3,
			0,
			false,
			detachOp,
		},
		{
			"attach 20 endpoints on 2 instances successfully with unrelated 10 entries in the transaction table",
			nil,
			generateEndpointBatch(negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")).Union(generateEndpointSet(net.ParseIP("1.1.2.1"), 10, testInstance2, "8080")), labels.EndpointPodLabelMap{}),
			func() networkEndpointTransactionTable {
				table := NewTransactionTable()
				generateTransaction(table, transactionEntry{Zone: testZone1, Operation: attachOp}, net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")
				generateTransaction(table, transactionEntry{Zone: testZone1, Operation: attachOp}, net.ParseIP("1.1.2.1"), 10, testInstance2, "8080")
				generateTransaction(table, transactionEntry{Zone: testZone2, Operation: attachOp}, net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")
				return table
			},
			func() networkEndpointTransactionTable {
				table := NewTransactionTable()
				generateTransaction(table, transactionEntry{Zone: testZone2, Operation: attachOp}, net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")
				return table
			},
			4,
			0,
			false,
			attachOp,
		},
		{
			"error and retry",
			fmt.Errorf("dummy error"),
			map[negtypes.NetworkEndpoint]*composite.NetworkEndpoint{},
			func() networkEndpointTransactionTable {
				table := NewTransactionTable()
				generateTransaction(table, transactionEntry{Zone: testZone2, Operation: attachOp}, net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")
				return table
			},
			func() networkEndpointTransactionTable {
				table := NewTransactionTable()
				generateTransaction(table, transactionEntry{Zone: testZone2, Operation: attachOp}, net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")
				return table
			},
			5,
			1,
			true,
			attachOp,
		},
		{
			"error and retry #2",
			fmt.Errorf("dummy error"),
			generateEndpointBatch(negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")).Union(generateEndpointSet(net.ParseIP("1.1.2.1"), 10, testInstance2, "8080")), labels.EndpointPodLabelMap{}),
			func() networkEndpointTransactionTable {
				table := NewTransactionTable()
				generateTransaction(table, transactionEntry{Zone: testZone1, Operation: attachOp}, net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")
				generateTransaction(table, transactionEntry{Zone: testZone1, Operation: attachOp}, net.ParseIP("1.1.2.1"), 10, testInstance2, "8080")
				generateTransaction(table, transactionEntry{Zone: testZone2, Operation: attachOp}, net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")
				return table
			},
			func() networkEndpointTransactionTable {
				table := NewTransactionTable()
				generateTransaction(table, transactionEntry{Zone: testZone2, Operation: attachOp}, net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")
				return table
			},
			6,
			2,
			true,
			attachOp,
		},
		{
			"detach 20 endpoints on 2 instance but missing transaction entries on 1 instance",
			nil,
			generateEndpointBatch(negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")).Union(generateEndpointSet(net.ParseIP("1.1.2.1"), 10, testInstance2, "8080")), labels.EndpointPodLabelMap{}),
			func() networkEndpointTransactionTable {
				table := NewTransactionTable()
				generateTransaction(table, transactionEntry{Zone: testZone1, Operation: detachOp}, net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")
				return table
			},
			func() networkEndpointTransactionTable { return NewTransactionTable() },
			7,
			2,
			false,
			detachOp,
		},
		{
			"detach 20 endpoints on 2 instance but 10 endpoints needs reconcile",
			nil,
			generateEndpointBatch(negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")).Union(generateEndpointSet(net.ParseIP("1.1.2.1"), 10, testInstance2, "8080")), labels.EndpointPodLabelMap{}),
			func() networkEndpointTransactionTable {
				table := NewTransactionTable()
				generateTransaction(table, transactionEntry{Zone: testZone1, Operation: detachOp}, net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")
				generateTransaction(table, transactionEntry{Zone: testZone1, Operation: detachOp}, net.ParseIP("1.1.2.1"), 10, testInstance2, "8080")
				generateTransaction(table, transactionEntry{Zone: testZone2, Operation: attachOp}, net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")
				return table
			},
			func() networkEndpointTransactionTable {
				table := NewTransactionTable()
				generateTransaction(table, transactionEntry{Zone: testZone2, Operation: attachOp}, net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")
				return table
			},
			8,
			2,
			false,
			detachOp,
		},
	}

	for _, tc := range testCases {
		transactionSyncer.transactions = tc.table()
		transactionSyncer.commitTransaction(tc.operation, tc.err, tc.endpointMap, &syncWave{pending: 1})
		if transactionSyncer.needInit != tc.expectNeedInit {
			t.Errorf("For case %q, endpointSets needInit == %v, but got %v", tc.desc, tc.expectNeedInit, transactionSyncer.needInit)
		}
		if transactionSyncer.needInit == true {
			transactionSyncer.needInit = false
		}

		validateTransactionTableEquality(t, tc.desc, transactionSyncer.transactions, tc.expect())
		// wait for the sync count to bump
		if err := wait.PollImmediate(time.Microsecond, 5*time.Second, func() (bool, error) {
			if tc.expectSyncCount == testSyncer.SyncCount && tc.expectRetryCount == testRetryer.RetryCount {
				return true, nil
			}
			return false, nil
		}); err != nil {
			t.Errorf("For case %q, endpointSets sync count == %v, but got %v", tc.desc, tc.expectSyncCount, testSyncer.SyncCount)
			t.Errorf("For case %q, endpointSets retry count == %v, but got %v", tc.desc, tc.expectRetryCount, testRetryer.RetryCount)
		}

	}
}

// TestCommitTransactionNeedInit verifies which failed NEG operations make the
// next sync initialize the NEGs again.
func TestCommitTransactionNeedInit(t *testing.T) {
	t.Parallel()
	vals := gce.DefaultTestClusterValues()
	vals.SubnetworkURL = defaultTestSubnetURL
	s, transactionSyncer, err := newTestTransactionSyncer(negtypes.NewAdapter(gce.NewFakeGCECloud(vals), negtypes.NewTestContext().NegMetrics), negtypes.VmIpPortEndpointType, "")
	if err != nil {
		t.Fatalf("failed to initialize transaction syncer: %v", err)
	}
	testSyncer := &testSyncer{syncer: s.(*syncer)}
	transactionSyncer.syncer = testSyncer
	transactionSyncer.retry = &testRetryHandler{ts: testSyncer}

	badRequest := &googleapi.Error{Code: http.StatusBadRequest, Message: "invalid endpoint"}
	testCases := []struct {
		desc                string
		err                 error
		operation           transactionOp
		startedInErrorState bool
		wantNeedInit        bool
	}{
		{
			desc:         "bad request on attach, sync did not start in error state",
			err:          checkEndpointBatchErr(badRequest, attachOp),
			operation:    attachOp,
			wantNeedInit: false,
		},
		{
			desc:                "bad request on attach, sync started in error state",
			err:                 checkEndpointBatchErr(badRequest, attachOp),
			operation:           attachOp,
			startedInErrorState: true,
			wantNeedInit:        true,
		},
		{
			desc:                "bad request on detach, sync started in error state",
			err:                 checkEndpointBatchErr(badRequest, detachOp),
			operation:           detachOp,
			startedInErrorState: true,
			wantNeedInit:        false,
		},
		{
			desc:                "quota exceeded",
			err:                 &googleapi.Error{Code: http.StatusTooManyRequests, Message: "quota exceeded"},
			operation:           attachOp,
			startedInErrorState: true,
			wantNeedInit:        false,
		},
		{
			desc:         "strategy quota error",
			err:          negtypes.StrategyQuotaError{Err: errors.New("quota exceeded")},
			operation:    attachOp,
			wantNeedInit: false,
		},
		{
			desc:         "NEG not found",
			err:          &googleapi.Error{Code: http.StatusNotFound, Message: "NEG not found"},
			operation:    attachOp,
			wantNeedInit: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			transactionSyncer.needInit = false
			transactionSyncer.commitTransaction(tc.operation, tc.err, nil, &syncWave{startedInErrorState: tc.startedInErrorState, pending: 1})
			if transactionSyncer.needInit != tc.wantNeedInit {
				t.Errorf("commitTransaction(%v, %v) in wave with startedInErrorState=%t: needInit = %t, want %t", tc.operation, tc.err, tc.startedInErrorState, transactionSyncer.needInit, tc.wantNeedInit)
			}
		})
	}
}

// TestCommitTransactionRetryBackoff verifies that the retry backoff is reset
// only once the last transaction of a wave is committed and no transaction of
// that wave has failed, whatever order its transactions commit in and also
// when transactions of two waves are committed interleaved.
func TestCommitTransactionRetryBackoff(t *testing.T) {
	t.Parallel()
	quotaErr := &googleapi.Error{Code: http.StatusTooManyRequests, Message: "quota exceeded"}
	type commit struct {
		wave int
		err  error
	}
	testCases := []struct {
		desc           string
		wavePending    []int
		commits        []commit
		wantRetryCount int
		wantResetCount int
	}{
		{
			desc:           "all transactions of a wave succeed",
			wavePending:    []int{2},
			commits:        []commit{{wave: 0}, {wave: 0}},
			wantResetCount: 1,
		},
		{
			desc:           "failure, then success in the same wave",
			wavePending:    []int{2},
			commits:        []commit{{wave: 0, err: quotaErr}, {wave: 0}},
			wantRetryCount: 1,
			wantResetCount: 0,
		},
		{
			desc:           "success, then failure in the same wave",
			wavePending:    []int{2},
			commits:        []commit{{wave: 0}, {wave: 0, err: quotaErr}},
			wantRetryCount: 1,
			wantResetCount: 0,
		},
		{
			desc:           "wave without failures completes while another wave has failed",
			wavePending:    []int{2, 1},
			commits:        []commit{{wave: 0, err: quotaErr}, {wave: 1}, {wave: 0}},
			wantRetryCount: 1,
			wantResetCount: 1,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			vals := gce.DefaultTestClusterValues()
			vals.SubnetworkURL = defaultTestSubnetURL
			s, transactionSyncer, err := newTestTransactionSyncer(negtypes.NewAdapter(gce.NewFakeGCECloud(vals), negtypes.NewTestContext().NegMetrics), negtypes.VmIpPortEndpointType, "")
			if err != nil {
				t.Fatalf("failed to initialize transaction syncer: %v", err)
			}
			testSyncer := &testSyncer{syncer: s.(*syncer)}
			testRetryer := &testRetryHandler{ts: testSyncer}
			transactionSyncer.syncer = testSyncer
			transactionSyncer.retry = testRetryer

			var waves []*syncWave
			for _, pending := range tc.wavePending {
				waves = append(waves, &syncWave{pending: pending})
			}
			for i, c := range tc.commits {
				ip := net.ParseIP(fmt.Sprintf("1.1.%d.1", i+1))
				generateTransaction(transactionSyncer.transactions, transactionEntry{Zone: testZone1, Operation: attachOp}, ip, 5, testInstance1, "8080")
				endpoints := generateEndpointBatch(generateEndpointSet(ip, 5, testInstance1, "8080"), labels.EndpointPodLabelMap{})
				transactionSyncer.commitTransaction(attachOp, c.err, endpoints, waves[c.wave])
			}
			if testRetryer.RetryCount != tc.wantRetryCount || testRetryer.ResetCount != tc.wantResetCount {
				t.Errorf("RetryCount = %d, ResetCount = %d, want RetryCount = %d, ResetCount = %d", testRetryer.RetryCount, testRetryer.ResetCount, tc.wantRetryCount, tc.wantResetCount)
			}
		})
	}
}

// TestApplyEndpointBatchesSkipsCancelledDetaches verifies that, with detach
// cancellation in L4 Local mode, an endpoint that a later sync re-attaches
// while the first detach batch is in flight is not sent in a later detach
// batch and stays in the NEG, whether the re-attach is still in flight or has
// already committed.
func TestApplyEndpointBatchesSkipsCancelledDetaches(t *testing.T) {
	t.Parallel()
	detachEntry := transactionEntry{Zone: testZone1, Subnet: defaultTestSubnet, Operation: detachOp}
	attachEntry := transactionEntry{Zone: testZone1, Subnet: defaultTestSubnet, Operation: attachOp}
	ep21 := negtypes.NetworkEndpoint{IP: "10.0.1.1", Node: testInstance1}
	ep22 := negtypes.NetworkEndpoint{IP: "10.0.1.2", Node: testInstance1}

	testCases := []struct {
		desc             string
		onFirstBatch     func(s *transactionSyncer)
		wantRequests     [][]string
		wantPendingIPs   []string
		wantRemainingIPs []string
		wantTransactions func() networkEndpointTransactionTable
	}{
		{
			desc: "re-attach still in flight",
			onFirstBatch: func(s *transactionSyncer) {
				s.transactions.Put(ep21, attachEntry)
			},
			wantRequests:     [][]string{{"10.0.0.1", "10.0.0.2"}, {"10.0.1.2"}},
			wantPendingIPs:   []string{"10.0.1.2"},
			wantRemainingIPs: []string{"10.0.1.1"},
			wantTransactions: func() networkEndpointTransactionTable {
				table := NewTransactionTable()
				table.Put(ep21, attachEntry)
				return table
			},
		},
		{
			desc: "re-attach already committed",
			onFirstBatch: func(s *transactionSyncer) {
				s.transactions.Put(ep21, attachEntry)
				s.clearTransactions(attachOp, map[negtypes.NetworkEndpoint]*composite.NetworkEndpoint{ep21: nil})
			},
			wantRequests:     [][]string{{"10.0.0.1", "10.0.0.2"}, {"10.0.1.2"}},
			wantPendingIPs:   []string{"10.0.1.2"},
			wantRemainingIPs: []string{"10.0.1.1"},
			wantTransactions: NewTransactionTable,
		},
		{
			desc: "all endpoints of second batch re-attached and committed",
			onFirstBatch: func(s *transactionSyncer) {
				s.transactions.Put(ep21, attachEntry)
				s.transactions.Put(ep22, attachEntry)
				s.clearTransactions(attachOp, map[negtypes.NetworkEndpoint]*composite.NetworkEndpoint{ep21: nil, ep22: nil})
			},
			wantRequests:     [][]string{{"10.0.0.1", "10.0.0.2"}},
			wantPendingIPs:   nil,
			wantRemainingIPs: []string{"10.0.1.1", "10.0.1.2"},
			wantTransactions: NewTransactionTable,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			fakeGCE := gce.NewFakeGCECloud(test.DefaultTestClusterValues())
			negtypes.MockNetworkEndpointAPIs(fakeGCE)
			fakeCloud := negtypes.NewAdapter(fakeGCE, negtypes.NewTestContext().NegMetrics)
			_, transactionSyncer, err := newTestTransactionSyncer(fakeCloud, negtypes.VmIpEndpointType, "")
			if err != nil {
				t.Fatalf("failed to initialize transaction syncer: %v", err)
			}
			transactionSyncer.enableL4NEGDetachCancel = true
			createAndAddMockSvcNEG(t, transactionSyncer)
			if _, err := transactionSyncer.ensureNetworkEndpointGroups(); err != nil {
				t.Fatalf("ensureNetworkEndpointGroups() = %v, want nil", err)
			}

			// Seed the NEG and two detach batches (10.0.0.1-2 and 10.0.1.1-2).
			var batches []map[negtypes.NetworkEndpoint]*composite.NetworkEndpoint
			var seeded []*composite.NetworkEndpoint
			for _, beforeFirstIP := range []string{"10.0.0.0", "10.0.1.0"} {
				endpointSet := generateEndpointSet(net.ParseIP(beforeFirstIP), 2, testInstance1, "")
				for _, ep := range endpointSet.List() {
					transactionSyncer.transactions.Put(ep, detachEntry)
				}
				batch, err := makeEndpointBatch(endpointSet, negtypes.VmIpEndpointType, labels.EndpointPodLabelMap{}, klog.TODO())
				if err != nil {
					t.Fatalf("makeEndpointBatch() = %v, want nil", err)
				}
				for _, ne := range batch {
					seeded = append(seeded, ne)
				}
				batches = append(batches, batch)
			}
			if err := fakeCloud.AttachNetworkEndpoints(transactionSyncer.NegSyncerKey.NegName, testZone1, seeded, transactionSyncer.NegSyncerKey.GetAPIVersion(), klog.TODO()); err != nil {
				t.Fatalf("AttachNetworkEndpoints() = %v, want nil", err)
			}

			var gotRequests [][]string
			mockGCE := fakeGCE.Compute().(*cloud.MockGCE)
			mockGCE.MockNetworkEndpointGroups.DetachNetworkEndpointsHook = func(ctx context.Context, key *meta.Key, obj *compute.NetworkEndpointGroupsDetachEndpointsRequest, m *cloud.MockNetworkEndpointGroups, options ...cloud.Option) error {
				var ips []string
				for _, ne := range obj.NetworkEndpoints {
					ips = append(ips, ne.IpAddress)
				}
				sort.Strings(ips)
				gotRequests = append(gotRequests, ips)
				if len(gotRequests) == 1 {
					transactionSyncer.syncLock.Lock()
					tc.onFirstBatch(transactionSyncer)
					transactionSyncer.syncLock.Unlock()
				}
				return negtypes.MockDetachNetworkEndpointsHook(ctx, key, obj, m)
			}

			loc := negtypes.NEGLocation{Zone: testZone1, Subnet: defaultTestSubnet}
			pending, err := transactionSyncer.applyEndpointBatches(detachOp, loc, batches)
			if err != nil {
				t.Fatalf("applyEndpointBatches() err = %v, want nil", err)
			}
			var gotPendingIPs []string
			for ep := range pending {
				gotPendingIPs = append(gotPendingIPs, ep.IP)
			}
			sort.Strings(gotPendingIPs)
			if diff := cmp.Diff(tc.wantPendingIPs, gotPendingIPs); diff != "" {
				t.Errorf("applyEndpointBatches() pending endpoints mismatch (-want +got):\n%s", diff)
			}
			if len(tc.wantPendingIPs) == 0 && pending != nil {
				t.Errorf("applyEndpointBatches() pending = %v, want nil when last batch is empty", pending)
			}
			// Verify intermediate batch 0 was cleared early while the last batch
			// remains in transactions for the caller to clear.
			transactionSyncer.syncLock.Lock()
			for ep := range batches[0] {
				if tr, ok := transactionSyncer.transactions.Get(ep); ok {
					t.Errorf("applyEndpointBatches() left intermediate batch endpoint %v in transactions (%v)", ep, tr)
				}
			}
			for ep := range pending {
				if _, ok := transactionSyncer.transactions.Get(ep); !ok {
					t.Errorf("applyEndpointBatches() cleared last-batch endpoint %v before caller commit", ep)
				}
			}
			transactionSyncer.clearTransactions(detachOp, pending)
			transactionSyncer.syncLock.Unlock()

			if diff := cmp.Diff(tc.wantRequests, gotRequests); diff != "" {
				t.Errorf("detach requests mismatch (-want +got):\n%s", diff)
			}
			gotList, err := fakeCloud.ListNetworkEndpoints(transactionSyncer.NegSyncerKey.NegName, testZone1, false, transactionSyncer.NegSyncerKey.GetAPIVersion(), klog.TODO())
			if err != nil {
				t.Fatalf("ListNetworkEndpoints() = %v, want nil", err)
			}
			var gotRemainingIPs []string
			for _, ep := range gotList {
				gotRemainingIPs = append(gotRemainingIPs, ep.NetworkEndpoint.IpAddress)
			}
			sort.Strings(gotRemainingIPs)
			if diff := cmp.Diff(tc.wantRemainingIPs, gotRemainingIPs); diff != "" {
				t.Errorf("remaining NEG endpoints mismatch (-want +got):\n%s", diff)
			}
			validateTransactionTableEquality(t, tc.desc, transactionSyncer.transactions, tc.wantTransactions())
		})
	}
}

func TestApplyEndpointBatchesEmpty(t *testing.T) {
	t.Parallel()
	s := &transactionSyncer{}
	loc := negtypes.NEGLocation{Zone: testZone1, Subnet: defaultTestSubnet}
	if pending, err := s.applyEndpointBatches(attachOp, loc, nil); err != nil || pending != nil {
		t.Fatalf("applyEndpointBatches(nil) = %v, %v, want nil, nil", pending, err)
	}
}

func newTestTransactionSyncerWithMetrics(t *testing.T) (*prometheus.Registry, *cloud.MockGCE, *transactionSyncer) {
	t.Helper()
	reg := prometheus.NewRegistry()
	negMetrics, err := metrics.NewNegMetricsWithFactory(mtmetrics.NewStdMetricFactory(reg))
	if err != nil {
		t.Fatalf("NewNegMetricsWithFactory() = %v, want nil", err)
	}
	testCtx := negtypes.NewTestContext()
	testCtx.NegMetrics = negMetrics

	fakeGCE := gce.NewFakeGCECloud(test.DefaultTestClusterValues())
	fakeCloud := negtypes.NewAdapter(fakeGCE, negMetrics)
	_, transactionSyncer, err := newTestTransactionSyncerWithCustomContext(fakeCloud, negtypes.VmIpPortEndpointType, "", testCtx)
	if err != nil {
		t.Fatalf("newTestTransactionSyncerWithCustomContext() = %v, want nil", err)
	}
	return reg, fakeGCE.Compute().(*cloud.MockGCE), transactionSyncer
}

func hasOperationDurationSample(reg *prometheus.Registry, operation, result string) (bool, error) {
	mfs, err := reg.Gather()
	if err != nil {
		return false, err
	}
	for _, mf := range mfs {
		if mf.GetName() != "neg_controller_neg_operation_duration_seconds" {
			continue
		}
		for _, m := range mf.GetMetric() {
			if m.GetHistogram().GetSampleCount() != 1 {
				continue
			}
			metricLabels := map[string]string{}
			for _, lp := range m.GetLabel() {
				metricLabels[lp.GetName()] = lp.GetValue()
			}
			if metricLabels["operation"] == operation && metricLabels["result"] == result {
				return true, nil
			}
		}
	}
	return false, nil
}

// TestApplyEndpointBatchesSingleBatchDoesNotAcquireSyncLock verifies that on
// single-batch attach/detach success and non-error-state failures, neither
// operationInternal nor applyEndpointBatches acquires syncLock, concurrent
// errorState writes stay race-free, operation latency is published, and the
// batch is returned uncleared.
func TestApplyEndpointBatchesSingleBatchDoesNotAcquireSyncLock(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		desc       string
		op         transactionOp
		opErr      error
		wantResult string
	}{
		{desc: "single-batch attach succeeds", op: attachOp, wantResult: "success"},
		{desc: "single-batch detach succeeds", op: detachOp, wantResult: "success"},
		{
			desc:       "single-batch attach non-error-state failure",
			op:         attachOp,
			opErr:      &googleapi.Error{Code: http.StatusInternalServerError, Message: "backend error"},
			wantResult: "error",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			reg, mockGCE, transactionSyncer := newTestTransactionSyncerWithMetrics(t)

			endpointSet := generateEndpointSet(net.ParseIP("10.0.0.0"), 2, testInstance1, "80")
			batch, err := makeEndpointBatch(endpointSet, negtypes.VmIpPortEndpointType, labels.EndpointPodLabelMap{}, klog.TODO())
			if err != nil {
				t.Fatalf("makeEndpointBatch() = %v, want nil", err)
			}
			wantPending := maps.Clone(batch)
			entry := transactionEntry{Zone: testZone1, Subnet: defaultTestSubnet, Operation: tc.op}
			for ep := range wantPending {
				transactionSyncer.transactions.Put(ep, entry)
			}

			inOp := make(chan struct{})
			releaseOp := make(chan struct{})
			release := sync.OnceFunc(func() { close(releaseOp) })
			mockGCE.MockNetworkEndpointGroups.AttachNetworkEndpointsHook = func(_ context.Context, _ *meta.Key, _ *compute.NetworkEndpointGroupsAttachEndpointsRequest, _ *cloud.MockNetworkEndpointGroups, _ ...cloud.Option) error {
				close(inOp)
				<-releaseOp
				return tc.opErr
			}
			mockGCE.MockNetworkEndpointGroups.DetachNetworkEndpointsHook = func(_ context.Context, _ *meta.Key, _ *compute.NetworkEndpointGroupsDetachEndpointsRequest, _ *cloud.MockNetworkEndpointGroups, _ ...cloud.Option) error {
				close(inOp)
				<-releaseOp
				return tc.opErr
			}

			var wg sync.WaitGroup
			defer wg.Wait()
			defer release()
			transactionSyncer.syncLock.Lock()
			defer transactionSyncer.syncLock.Unlock()

			type result struct {
				pending map[negtypes.NetworkEndpoint]*composite.NetworkEndpoint
				err     error
			}
			done := make(chan result, 1)
			loc := negtypes.NEGLocation{Zone: testZone1, Subnet: defaultTestSubnet}
			batches := []map[negtypes.NetworkEndpoint]*composite.NetworkEndpoint{batch}
			wg.Go(func() {
				pending, err := transactionSyncer.applyEndpointBatches(tc.op, loc, batches)
				done <- result{pending: pending, err: err}
			})

			timer := time.NewTimer(5 * time.Second)
			defer timer.Stop()
			select {
			case <-inOp:
			case res := <-done:
				t.Fatalf("applyEndpointBatches(%v) returned before GCE call: pending=%v, err=%v", tc.op, res.pending, res.err)
			case <-timer.C:
				t.Fatalf("applyEndpointBatches(%v) blocked before GCE call while syncLock was held", tc.op)
			}

			// Release the GCE call and toggle errorState concurrently while
			// holding syncLock so -race exercises atomic.Bool reads in operationInternal.
			release()
			transactionSyncer.setErrorState()
			transactionSyncer.resetErrorState()

			var res result
			select {
			case res = <-done:
			case <-timer.C:
				t.Fatalf("applyEndpointBatches(%v) blocked while syncLock was held", tc.op)
			}

			if !errors.Is(res.err, tc.opErr) {
				t.Fatalf("applyEndpointBatches(%v) err = %v, want %v", tc.op, res.err, tc.opErr)
			}
			if diff := cmp.Diff(wantPending, res.pending); diff != "" {
				t.Errorf("applyEndpointBatches(%v) pending endpoints mismatch (-want +got):\n%s", tc.op, diff)
			}
			for ep := range wantPending {
				if _, ok := transactionSyncer.transactions.Get(ep); !ok {
					t.Errorf("applyEndpointBatches(%v) cleared transaction for %v before caller commit", tc.op, ep)
				}
			}
			if ok, err := hasOperationDurationSample(reg, tc.op.String(), tc.wantResult); err != nil || !ok {
				t.Errorf("hasOperationDurationSample(%q, %q) = %v, %v, want true, nil", tc.op.String(), tc.wantResult, ok, err)
			}
			if transactionSyncer.inErrorState() {
				t.Errorf("applyEndpointBatches(%v) set errorState = true, want false", tc.op)
			}
		})
	}
}

// TestOperationInternalPublishesMetricsBeforeSyncLockOnErrorState verifies that
// operationInternal publishes neg_controller_neg_operation_duration_seconds
// with result="error" before blocking on syncLock to set errorState on HTTP 400.
func TestOperationInternalPublishesMetricsBeforeSyncLockOnErrorState(t *testing.T) {
	t.Parallel()
	reg, mockGCE, transactionSyncer := newTestTransactionSyncerWithMetrics(t)

	batch, err := makeEndpointBatch(generateEndpointSet(net.ParseIP("10.0.0.0"), 1, testInstance1, "80"), negtypes.VmIpPortEndpointType, labels.EndpointPodLabelMap{}, klog.TODO())
	if err != nil {
		t.Fatalf("makeEndpointBatch() = %v, want nil", err)
	}
	mockGCE.MockNetworkEndpointGroups.AttachNetworkEndpointsHook = func(_ context.Context, _ *meta.Key, _ *compute.NetworkEndpointGroupsAttachEndpointsRequest, _ *cloud.MockNetworkEndpointGroups, _ ...cloud.Option) error {
		return &googleapi.Error{Code: http.StatusBadRequest, Message: "invalid endpoint"}
	}

	var wg sync.WaitGroup
	defer wg.Wait()
	transactionSyncer.syncLock.Lock()
	unlock := sync.OnceFunc(transactionSyncer.syncLock.Unlock)
	defer unlock()

	errCh := make(chan error, 1)
	loc := negtypes.NEGLocation{Zone: testZone1, Subnet: defaultTestSubnet}
	wg.Go(func() {
		errCh <- transactionSyncer.operationInternal(attachOp, loc, batch, klog.TODO())
	})

	pollErr := wait.PollUntilContextTimeout(t.Context(), 5*time.Millisecond, 5*time.Second, true, func(_ context.Context) (bool, error) {
		return hasOperationDurationSample(reg, transactionOp(attachOp).String(), "error")
	})
	if pollErr != nil {
		t.Fatalf("operationInternal() did not publish neg_controller_neg_operation_duration_seconds before acquiring syncLock: %v", pollErr)
	}
	if transactionSyncer.inErrorState() {
		t.Errorf("operationInternal() set errorState while syncLock was held")
	}
	select {
	case err := <-errCh:
		t.Fatalf("operationInternal() returned %v while syncLock was held", err)
	default:
	}

	unlock()

	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case err := <-errCh:
		if !errors.Is(err, negtypes.ErrInvalidEPAttach) {
			t.Errorf("operationInternal() err = %v, want %v", err, negtypes.ErrInvalidEPAttach)
		}
	case <-timer.C:
		t.Fatal("operationInternal() did not return after syncLock was released")
	}
	if !transactionSyncer.inErrorState() {
		t.Errorf("operationInternal() left inErrorState() = false after HTTP 400, want true")
	}
	if ok, err := hasOperationDurationSample(reg, transactionOp(attachOp).String(), "error"); err != nil || !ok {
		t.Errorf("hasOperationDurationSample(%q, %q) after return = %v, %v, want true, nil", transactionOp(attachOp).String(), "error", ok, err)
	}
}

// TestSyncNetworkEndpointsRetryBackoff verifies that syncNetworkEndpoints
// counts only non-empty endpoint sets in the wave: the backoff is reset when
// all non-empty operations succeed (ignoring empty sets), and is not reset when
// an earlier zone commits before a later zone of the same wave fails.
func TestSyncNetworkEndpointsRetryBackoff(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		desc           string
		failZone       string
		wantRetryCount int
		wantResetCount int
	}{
		{
			desc:           "all non-empty zones succeed and empty zone is ignored",
			wantRetryCount: 0,
			wantResetCount: 1,
		},
		{
			desc:           "first zone commits before second zone fails",
			failZone:       testZone2,
			wantRetryCount: 1,
			wantResetCount: 0,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			fakeGCE := gce.NewFakeGCECloud(test.DefaultTestClusterValues())
			negtypes.MockNetworkEndpointAPIs(fakeGCE)
			s, transactionSyncer, err := newTestTransactionSyncer(negtypes.NewAdapter(fakeGCE, negtypes.NewTestContext().NegMetrics), negtypes.VmIpPortEndpointType, "")
			if err != nil {
				t.Fatalf("failed to initialize transaction syncer: %v", err)
			}
			testSyncer := &testSyncer{syncer: s.(*syncer)}
			testRetryer := &testRetryHandler{ts: testSyncer}
			transactionSyncer.syncer = testSyncer
			transactionSyncer.retry = testRetryer
			createAndAddMockSvcNEG(t, transactionSyncer)
			if _, err := transactionSyncer.ensureNetworkEndpointGroups(); err != nil {
				t.Fatalf("ensureNetworkEndpointGroups() = %v, want nil", err)
			}

			mockGCE := fakeGCE.Compute().(*cloud.MockGCE)
			mockGCE.MockNetworkEndpointGroups.AttachNetworkEndpointsHook = func(ctx context.Context, key *meta.Key, obj *compute.NetworkEndpointGroupsAttachEndpointsRequest, m *cloud.MockNetworkEndpointGroups, options ...cloud.Option) error {
				if key.Zone == tc.failZone {
					if err := wait.PollImmediate(time.Millisecond, 5*time.Second, func() (bool, error) {
						transactionSyncer.syncLock.Lock()
						defer transactionSyncer.syncLock.Unlock()
						return testSyncer.SyncCount >= 1, nil
					}); err != nil {
						return err
					}
					return &googleapi.Error{Code: http.StatusTooManyRequests, Message: "quota exceeded"}
				}
				return negtypes.MockAttachNetworkEndpointsHook(ctx, key, obj, m)
			}

			addEndpoints := map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: testZone1, Subnet: defaultTestSubnet}: generateEndpointSet(net.ParseIP("10.0.0.0"), 2, testInstance1, "8080"),
				{Zone: testZone2, Subnet: defaultTestSubnet}: generateEndpointSet(net.ParseIP("10.0.1.0"), 2, testInstance3, "8080"),
			}
			removeEndpoints := map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: negtypes.TestZone4, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(),
			}
			transactionSyncer.syncLock.Lock()
			err = transactionSyncer.syncNetworkEndpoints(addEndpoints, removeEndpoints, labels.EndpointPodLabelMap{}, negtypes.NEGLocation{}, false)
			transactionSyncer.syncLock.Unlock()
			if err != nil {
				t.Fatalf("syncNetworkEndpoints() = %v, want nil", err)
			}
			if err := wait.PollImmediate(time.Millisecond, 5*time.Second, func() (bool, error) {
				transactionSyncer.syncLock.Lock()
				defer transactionSyncer.syncLock.Unlock()
				return testSyncer.SyncCount == 2 && len(transactionSyncer.transactions.Keys()) == 0, nil
			}); err != nil {
				t.Fatalf("transactions did not commit: %v", err)
			}

			transactionSyncer.syncLock.Lock()
			defer transactionSyncer.syncLock.Unlock()
			if testRetryer.RetryCount != tc.wantRetryCount || testRetryer.ResetCount != tc.wantResetCount {
				t.Errorf("RetryCount = %d, ResetCount = %d, want RetryCount = %d, ResetCount = %d", testRetryer.RetryCount, testRetryer.ResetCount, tc.wantRetryCount, tc.wantResetCount)
			}
		})
	}
}

// TestSyncNeedInit verifies that sync() sets needInit when syncInternal fails,
// except on quota errors.
func TestSyncNeedInit(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		desc         string
		listErr      error
		wantNeedInit bool
	}{
		{
			desc:         "quota exceeded",
			listErr:      &googleapi.Error{Code: http.StatusTooManyRequests, Message: "quota exceeded"},
			wantNeedInit: false,
		},
		{
			desc:         "strategy quota error",
			listErr:      negtypes.StrategyQuotaError{Err: errors.New("quota exceeded")},
			wantNeedInit: false,
		},
		{
			desc:         "backend error",
			listErr:      &googleapi.Error{Code: http.StatusInternalServerError, Message: "backend error"},
			wantNeedInit: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			fakeGCE := gce.NewFakeGCECloud(test.DefaultTestClusterValues())
			negtypes.MockNetworkEndpointAPIs(fakeGCE)
			fakeCloud := negtypes.NewAdapter(fakeGCE, negtypes.NewTestContext().NegMetrics)
			mockGCE := fakeGCE.Compute().(*cloud.MockGCE)
			mockGCE.MockNetworkEndpointGroups.ListNetworkEndpointsHook = func(context.Context, *meta.Key, *compute.NetworkEndpointGroupsListEndpointsRequest, *filter.F, *cloud.MockNetworkEndpointGroups, ...cloud.Option) ([]*compute.NetworkEndpointWithHealthStatus, error) {
				return nil, tc.listErr
			}

			_, s, err := newTestTransactionSyncer(fakeCloud, negtypes.VmIpPortEndpointType, "neg-sync-need-init")
			if err != nil {
				t.Fatalf("failed to initialize transaction syncer: %v", err)
			}
			seedInitializedSvcNEG(t, fakeCloud, s)

			if err := s.sync(); err == nil {
				t.Fatal("sync() = nil, want error")
			}
			if s.needInit != tc.wantNeedInit {
				t.Errorf("needInit = %t, want %t", s.needInit, tc.wantNeedInit)
			}
		})
	}
}

// TestSyncNetworkEndpointsBatches verifies that the endpoints of one NEG are
// sent in batches of at most MAX_NETWORK_ENDPOINTS_PER_BATCH endpoints, one
// request at a time, that intermediate batches are cleared as soon as their
// request succeeds, and that a failed request stops the remaining batches.
func TestSyncNetworkEndpointsBatches(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		desc string
		// failRequest is the 1-based attach request that fails, 0 for none.
		failRequest      int
		wantRequestSizes []int
		// wantPendingTransactions is the size of the transaction table when
		// each request is sent.
		wantPendingTransactions []int
		wantRetryCount          int
	}{
		{
			desc:                    "all requests succeed",
			wantRequestSizes:        []int{500, 500, 200},
			wantPendingTransactions: []int{1200, 700, 200},
			wantRetryCount:          0,
		},
		{
			desc:                    "second request fails",
			failRequest:             2,
			wantRequestSizes:        []int{500, 500},
			wantPendingTransactions: []int{1200, 700},
			wantRetryCount:          1,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			fakeGCE := gce.NewFakeGCECloud(test.DefaultTestClusterValues())
			negtypes.MockNetworkEndpointAPIs(fakeGCE)
			s, transactionSyncer, err := newTestTransactionSyncer(negtypes.NewAdapter(fakeGCE, negtypes.NewTestContext().NegMetrics), negtypes.VmIpPortEndpointType, "")
			if err != nil {
				t.Fatalf("failed to initialize transaction syncer: %v", err)
			}
			testSyncer := &testSyncer{syncer: s.(*syncer)}
			testRetryer := &testRetryHandler{ts: testSyncer}
			transactionSyncer.syncer = testSyncer
			transactionSyncer.retry = testRetryer
			createAndAddMockSvcNEG(t, transactionSyncer)
			if _, err := transactionSyncer.ensureNetworkEndpointGroups(); err != nil {
				t.Fatalf("ensureNetworkEndpointGroups() = %v, want nil", err)
			}

			// The requests of one NEG are sent by a single go routine and are
			// read below only after its transactions are committed.
			var gotRequestSizes, gotPendingTransactions []int
			mockGCE := fakeGCE.Compute().(*cloud.MockGCE)
			mockGCE.MockNetworkEndpointGroups.AttachNetworkEndpointsHook = func(ctx context.Context, key *meta.Key, obj *compute.NetworkEndpointGroupsAttachEndpointsRequest, m *cloud.MockNetworkEndpointGroups, options ...cloud.Option) error {
				gotRequestSizes = append(gotRequestSizes, len(obj.NetworkEndpoints))
				gotPendingTransactions = append(gotPendingTransactions, len(transactionSyncer.transactions.Keys()))
				if len(gotRequestSizes) == tc.failRequest {
					return &googleapi.Error{Code: http.StatusInternalServerError, Message: "backend error"}
				}
				return negtypes.MockAttachNetworkEndpointsHook(ctx, key, obj, m)
			}

			addEndpoints := map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: testZone1, Subnet: defaultTestSubnet}: generateEndpointSet(net.ParseIP("10.0.0.1"), 1200, testInstance1, "8080"),
			}
			if err := transactionSyncer.syncNetworkEndpoints(addEndpoints, nil, labels.EndpointPodLabelMap{}, negtypes.NEGLocation{}, false); err != nil {
				t.Fatalf("syncNetworkEndpoints() = %v, want nil", err)
			}
			if err := waitForTransactions(transactionSyncer); err != nil {
				t.Fatalf("waitForTransactions() = %v, want nil", err)
			}

			// Wait for commitTransaction to return before reading what it wrote.
			transactionSyncer.syncLock.Lock()
			defer transactionSyncer.syncLock.Unlock()
			if diff := cmp.Diff(tc.wantRequestSizes, gotRequestSizes); diff != "" {
				t.Errorf("attach request sizes mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantPendingTransactions, gotPendingTransactions); diff != "" {
				t.Errorf("pending transactions at each attach request mismatch (-want +got):\n%s", diff)
			}
			if testRetryer.RetryCount != tc.wantRetryCount {
				t.Errorf("RetryCount = %d, want %d", testRetryer.RetryCount, tc.wantRetryCount)
			}
		})
	}
}

func TestMergeTransactionIntoZoneEndpointMap(t *testing.T) {
	testCases := []struct {
		desc              string
		endpointMap       map[negtypes.NEGLocation]negtypes.NetworkEndpointSet
		table             func() networkEndpointTransactionTable
		expectEndpointMap map[negtypes.NEGLocation]negtypes.NetworkEndpointSet
	}{
		{
			"empty map and transactions",
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
			func() networkEndpointTransactionTable { return NewTransactionTable() },
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
		},
		{
			"empty transactions",
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: testZone1}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")).Union(generateEndpointSet(net.ParseIP("1.1.2.1"), 10, testInstance2, "8080")),
				{Zone: testZone2}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")),
			},
			func() networkEndpointTransactionTable { return NewTransactionTable() },
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: testZone1}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")).Union(generateEndpointSet(net.ParseIP("1.1.2.1"), 10, testInstance2, "8080")),
				{Zone: testZone2}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")),
			},
		},
		{
			"empty map",
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
			func() networkEndpointTransactionTable {
				table := NewTransactionTable()
				generateTransaction(table, transactionEntry{
					Operation: attachOp,

					Zone: testZone1,
				}, net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")
				generateTransaction(table, transactionEntry{
					Operation: attachOp,

					Zone: testZone2,
				}, net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")
				generateTransaction(table, transactionEntry{
					Operation: detachOp,

					Zone: testZone1,
				}, net.ParseIP("1.1.2.1"), 10, testInstance2, "8080")
				return table
			},
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: testZone1}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")),
				{Zone: testZone2}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")),
			},
		},
		{
			"add existing endpoints",
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: testZone1}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")),
				{Zone: testZone2}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")),
			},
			func() networkEndpointTransactionTable {
				table := NewTransactionTable()
				generateTransaction(table, transactionEntry{
					Operation: attachOp,

					Zone: testZone1,
				}, net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")
				generateTransaction(table, transactionEntry{
					Operation: attachOp,

					Zone: testZone2,
				}, net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")
				generateTransaction(table, transactionEntry{
					Operation: detachOp,

					Zone: testZone1,
				}, net.ParseIP("1.1.2.1"), 10, testInstance2, "8080")
				return table
			},
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: testZone1}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")),
				{Zone: testZone2}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")),
			},
		},
		{
			"add non-existing endpoints",
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: testZone1}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")),
				{Zone: testZone2}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")),
			},
			func() networkEndpointTransactionTable {
				table := NewTransactionTable()
				generateTransaction(table, transactionEntry{
					Operation: attachOp,

					Zone: testZone1,
				}, net.ParseIP("1.1.1.1"), 20, testInstance1, "8080")
				generateTransaction(table, transactionEntry{
					Operation: attachOp,

					Zone: testZone2,
				}, net.ParseIP("1.1.3.1"), 20, testInstance3, "8080")
				generateTransaction(table, transactionEntry{
					Operation: detachOp,

					Zone: testZone1,
				}, net.ParseIP("1.1.2.1"), 10, testInstance2, "8080")
				return table
			},
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: testZone1}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.1"), 20, testInstance1, "8080")),
				{Zone: testZone2}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 20, testInstance3, "8080")),
			},
		},
		{
			"remove existing endpoints",
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: testZone1}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")),
				{Zone: testZone2}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")),
			},
			func() networkEndpointTransactionTable {
				table := NewTransactionTable()
				generateTransaction(table, transactionEntry{
					Operation: detachOp,

					Zone: testZone1,
				}, net.ParseIP("1.1.1.1"), 5, testInstance1, "8080")
				return table
			},
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: testZone1}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.6"), 5, testInstance1, "8080")),
				{Zone: testZone2}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")),
			},
		},
		{
			"add non-existing endpoints and remove existing endpoints",
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: testZone1}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")),
				{Zone: testZone2}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")),
			},
			func() networkEndpointTransactionTable {
				table := NewTransactionTable()
				generateTransaction(table, transactionEntry{
					Operation: detachOp,

					Zone: testZone1,
				}, net.ParseIP("1.1.1.1"), 5, testInstance1, "8080")
				generateTransaction(table, transactionEntry{
					Operation: attachOp,

					Zone: testZone1,
				}, net.ParseIP("1.1.2.1"), 10, testInstance2, "8080")
				return table
			},
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: testZone1}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.6"), 5, testInstance1, "8080")).Union(generateEndpointSet(net.ParseIP("1.1.2.1"), 10, testInstance2, "8080")),
				{Zone: testZone2}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")),
			},
		},
	}

	for _, tc := range testCases {
		mergeTransactionIntoZoneEndpointMap(tc.endpointMap, tc.table(), klog.TODO())
		if !reflect.DeepEqual(tc.endpointMap, tc.expectEndpointMap) {
			t.Errorf("For test case %q, endpointSets endpoint map to be %+v, but got %+v", tc.desc, tc.expectEndpointMap, tc.endpointMap)
		}
	}
}

func TestFilterEndpointByTransaction(t *testing.T) {
	testCases := []struct {
		desc              string
		endpointMap       map[negtypes.NEGLocation]negtypes.NetworkEndpointSet
		table             func() networkEndpointTransactionTable
		expectEndpointMap map[negtypes.NEGLocation]negtypes.NetworkEndpointSet
	}{
		{
			"both empty",
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
			func() networkEndpointTransactionTable { return NewTransactionTable() },
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
		},
		{
			"empty map",
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
			func() networkEndpointTransactionTable {
				table := NewTransactionTable()
				generateTransaction(table, transactionEntry{
					Operation: detachOp,

					Zone: testZone1,
				}, net.ParseIP("1.1.1.1"), 5, testInstance1, "8080")
				generateTransaction(table, transactionEntry{
					Operation: attachOp,

					Zone: testZone1,
				}, net.ParseIP("1.1.2.1"), 10, testInstance2, "8080")
				return table
			},
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
		},
		{
			"empty transaction",
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")),
				{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")),
			},
			func() networkEndpointTransactionTable { return NewTransactionTable() },
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")),
				{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")),
			},
		},
		{
			"empty transaction",
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.6"), 5, testInstance1, "8080")),
				{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")),
			},
			func() networkEndpointTransactionTable { return NewTransactionTable() },
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.6"), 5, testInstance1, "8080")),
				{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")),
			},
		},
	}

	for _, tc := range testCases {
		input := tc.endpointMap
		filterEndpointByTransaction(input, tc.table(), klog.TODO())
		if !reflect.DeepEqual(tc.endpointMap, tc.expectEndpointMap) {
			t.Errorf("For test case %q, endpointSets endpoint map to be %+v, but got %+v", tc.desc, tc.expectEndpointMap, tc.endpointMap)
		}
	}
}

func TestFilterEndpointByTransactionExclDetach(t *testing.T) {
	testCases := []struct {
		desc              string
		endpointMap       map[negtypes.NEGLocation]negtypes.NetworkEndpointSet
		table             func() networkEndpointTransactionTable
		expectEndpointMap map[negtypes.NEGLocation]negtypes.NetworkEndpointSet
	}{
		{
			"both empty",
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
			func() networkEndpointTransactionTable { return NewTransactionTable() },
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
		},
		{
			"empty map",
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
			func() networkEndpointTransactionTable {
				table := NewTransactionTable()
				generateTransaction(table, transactionEntry{
					Operation: detachOp,

					Zone: testZone1,
				}, net.ParseIP("1.1.1.1"), 5, testInstance1, "8080")
				generateTransaction(table, transactionEntry{
					Operation: attachOp,

					Zone: testZone1,
				}, net.ParseIP("1.1.2.1"), 10, testInstance2, "8080")
				return table
			},
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
		},
		{
			"empty transaction",
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")),
				{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")),
			},
			func() networkEndpointTransactionTable { return NewTransactionTable() },
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")),
				{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")),
			},
		},
		{
			"do not filter detaches",
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.1"), 2, testInstance1, "8080")),
				{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.3.1"), 2, testInstance2, "8080")),
			},
			func() networkEndpointTransactionTable {
				table := NewTransactionTable()
				generateTransaction(table, transactionEntry{
					Operation: detachOp,
					Zone:      testZone1,
				}, net.ParseIP("1.1.1.1"), 2, testInstance1, "8080")
				generateTransaction(table, transactionEntry{
					Operation: attachOp,
					Zone:      testZone2,
				}, net.ParseIP("1.1.3.1"), 2, testInstance2, "8080")
				return table
			},
			map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet().Union(generateEndpointSet(net.ParseIP("1.1.1.1"), 2, testInstance1, "8080")),
			},
		},
	}

	for _, tc := range testCases {
		input := tc.endpointMap
		filterEndpointByTransactionExclDetach(input, tc.table(), klog.TODO())
		if !reflect.DeepEqual(tc.endpointMap, tc.expectEndpointMap) {
			t.Errorf("For test case %q, endpointSets endpoint map to be %+v, but got %+v", tc.desc, tc.expectEndpointMap, tc.endpointMap)
		}
	}
}

func TestCommitPods(t *testing.T) {
	vals := gce.DefaultTestClusterValues()
	vals.SubnetworkURL = defaultTestSubnetURL
	_, transactionSyncer, err := newTestTransactionSyncer(negtypes.NewAdapter(gce.NewFakeGCECloud(vals), negtypes.NewTestContext().NegMetrics), negtypes.VmIpPortEndpointType, "")
	if err != nil {
		t.Fatalf("failed to initialize transaction syncer: %v", err)
	}
	reflector := &testReflector{}
	transactionSyncer.reflector = reflector

	syncerKey := transactionSyncer.NegSyncerKey
	negName := transactionSyncer.NegName
	prevFlag := flags.F.EnableMultiSubnetClusterPhase1
	defer func() { flags.F.EnableMultiSubnetClusterPhase1 = prevFlag }()

	for _, enableMultiSubnetPhase1 := range []bool{true, false} {
		flags.F.EnableMultiSubnetClusterPhase1 = enableMultiSubnetPhase1
		for _, tc := range []struct {
			desc         string
			input        func() (map[negtypes.NEGLocation]negtypes.NetworkEndpointSet, negtypes.EndpointPodMap)
			expectOutput func() map[negMeta]negtypes.EndpointPodMap
		}{
			{
				desc: "empty input",
				input: func() (map[negtypes.NEGLocation]negtypes.NetworkEndpointSet, negtypes.EndpointPodMap) {
					return nil, nil
				},
				expectOutput: func() map[negMeta]negtypes.EndpointPodMap {
					return map[negMeta]negtypes.EndpointPodMap{}
				},
			},
			{
				desc: "10 endpoints from 1 instance in 1 zone",
				input: func() (map[negtypes.NEGLocation]negtypes.NetworkEndpointSet, negtypes.EndpointPodMap) {
					endpointSet, endpointMap := generateEndpointSetAndMap(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")
					return map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{{Zone: testZone1, Subnet: defaultTestSubnet}: endpointSet}, endpointMap
				},
				expectOutput: func() map[negMeta]negtypes.EndpointPodMap {
					_, endpointMap := generateEndpointSetAndMap(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")
					return map[negMeta]negtypes.EndpointPodMap{
						{SyncerKey: syncerKey, Name: negName, Zone: testZone1}: endpointMap,
					}
				},
			},
			{
				desc: "40 endpoints from 4 instances in 2 zone",
				input: func() (map[negtypes.NEGLocation]negtypes.NetworkEndpointSet, negtypes.EndpointPodMap) {
					retSet := map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
						{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(),
						{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(),
					}
					retMap := negtypes.EndpointPodMap{}
					endpointSet, endpointMap := generateEndpointSetAndMap(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")
					retSet[negtypes.NEGLocation{Zone: testZone1, Subnet: defaultTestSubnet}] = retSet[negtypes.NEGLocation{Zone: testZone1, Subnet: defaultTestSubnet}].Union(endpointSet)
					retMap = unionEndpointMap(retMap, endpointMap)
					endpointSet, endpointMap = generateEndpointSetAndMap(net.ParseIP("1.1.2.1"), 10, testInstance2, "8080")
					retSet[negtypes.NEGLocation{Zone: testZone1, Subnet: defaultTestSubnet}] = retSet[negtypes.NEGLocation{Zone: testZone1, Subnet: defaultTestSubnet}].Union(endpointSet)
					retMap = unionEndpointMap(retMap, endpointMap)
					endpointSet, endpointMap = generateEndpointSetAndMap(net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")
					retSet[negtypes.NEGLocation{Zone: testZone2, Subnet: defaultTestSubnet}] = retSet[negtypes.NEGLocation{Zone: testZone2, Subnet: defaultTestSubnet}].Union(endpointSet)
					retMap = unionEndpointMap(retMap, endpointMap)
					endpointSet, endpointMap = generateEndpointSetAndMap(net.ParseIP("1.1.4.1"), 10, testInstance4, "8080")
					retSet[negtypes.NEGLocation{Zone: testZone2, Subnet: defaultTestSubnet}] = retSet[negtypes.NEGLocation{Zone: testZone2, Subnet: defaultTestSubnet}].Union(endpointSet)
					retMap = unionEndpointMap(retMap, endpointMap)
					return retSet, retMap
				},
				expectOutput: func() map[negMeta]negtypes.EndpointPodMap {
					retMap := map[negMeta]negtypes.EndpointPodMap{
						{SyncerKey: syncerKey, Name: negName, Zone: testZone1}: {},
						{SyncerKey: syncerKey, Name: negName, Zone: testZone2}: {},
					}
					_, endpointMap := generateEndpointSetAndMap(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")
					retMap[negMeta{SyncerKey: syncerKey, Name: negName, Zone: testZone1}] = unionEndpointMap(retMap[negMeta{SyncerKey: syncerKey, Name: negName, Zone: testZone1}], endpointMap)
					_, endpointMap = generateEndpointSetAndMap(net.ParseIP("1.1.2.1"), 10, testInstance2, "8080")
					retMap[negMeta{SyncerKey: syncerKey, Name: negName, Zone: testZone1}] = unionEndpointMap(retMap[negMeta{SyncerKey: syncerKey, Name: negName, Zone: testZone1}], endpointMap)
					_, endpointMap = generateEndpointSetAndMap(net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")
					retMap[negMeta{SyncerKey: syncerKey, Name: negName, Zone: testZone2}] = unionEndpointMap(retMap[negMeta{SyncerKey: syncerKey, Name: negName, Zone: testZone2}], endpointMap)
					_, endpointMap = generateEndpointSetAndMap(net.ParseIP("1.1.4.1"), 10, testInstance4, "8080")
					retMap[negMeta{SyncerKey: syncerKey, Name: negName, Zone: testZone2}] = unionEndpointMap(retMap[negMeta{SyncerKey: syncerKey, Name: negName, Zone: testZone2}], endpointMap)
					return retMap
				},
			},
			{
				desc: "40 endpoints from 4 instances in 2 zone, but half of the endpoints does not have corresponding pod mapping",
				input: func() (map[negtypes.NEGLocation]negtypes.NetworkEndpointSet, negtypes.EndpointPodMap) {
					retSet := map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
						{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(),
						{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(),
					}
					retMap := negtypes.EndpointPodMap{}

					endpointSet, _ := generateEndpointSetAndMap(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")
					retSet[negtypes.NEGLocation{Zone: testZone1, Subnet: defaultTestSubnet}] = retSet[negtypes.NEGLocation{Zone: testZone1, Subnet: defaultTestSubnet}].Union(endpointSet)
					_, endpointMap := generateEndpointSetAndMap(net.ParseIP("1.1.1.1"), 5, testInstance1, "8080")
					retMap = unionEndpointMap(retMap, endpointMap)

					endpointSet, _ = generateEndpointSetAndMap(net.ParseIP("1.1.2.1"), 10, testInstance2, "8080")
					retSet[negtypes.NEGLocation{Zone: testZone1, Subnet: defaultTestSubnet}] = retSet[negtypes.NEGLocation{Zone: testZone1, Subnet: defaultTestSubnet}].Union(endpointSet)
					_, endpointMap = generateEndpointSetAndMap(net.ParseIP("1.1.2.1"), 5, testInstance2, "8080")
					retMap = unionEndpointMap(retMap, endpointMap)

					endpointSet, _ = generateEndpointSetAndMap(net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")
					retSet[negtypes.NEGLocation{Zone: testZone2, Subnet: defaultTestSubnet}] = retSet[negtypes.NEGLocation{Zone: testZone2, Subnet: defaultTestSubnet}].Union(endpointSet)
					_, endpointMap = generateEndpointSetAndMap(net.ParseIP("1.1.3.1"), 5, testInstance3, "8080")
					retMap = unionEndpointMap(retMap, endpointMap)

					endpointSet, _ = generateEndpointSetAndMap(net.ParseIP("1.1.4.1"), 10, testInstance4, "8080")
					retSet[negtypes.NEGLocation{Zone: testZone2, Subnet: defaultTestSubnet}] = retSet[negtypes.NEGLocation{Zone: testZone2, Subnet: defaultTestSubnet}].Union(endpointSet)
					_, endpointMap = generateEndpointSetAndMap(net.ParseIP("1.1.4.1"), 5, testInstance4, "8080")
					retMap = unionEndpointMap(retMap, endpointMap)
					return retSet, retMap
				},
				expectOutput: func() map[negMeta]negtypes.EndpointPodMap {
					retMap := map[negMeta]negtypes.EndpointPodMap{
						{SyncerKey: syncerKey, Name: negName, Zone: testZone1}: {},
						{SyncerKey: syncerKey, Name: negName, Zone: testZone2}: {},
					}
					_, endpointMap := generateEndpointSetAndMap(net.ParseIP("1.1.1.1"), 5, testInstance1, "8080")
					retMap[negMeta{SyncerKey: syncerKey, Name: negName, Zone: testZone1}] = unionEndpointMap(retMap[negMeta{SyncerKey: syncerKey, Name: negName, Zone: testZone1}], endpointMap)
					_, endpointMap = generateEndpointSetAndMap(net.ParseIP("1.1.2.1"), 5, testInstance2, "8080")
					retMap[negMeta{SyncerKey: syncerKey, Name: negName, Zone: testZone1}] = unionEndpointMap(retMap[negMeta{SyncerKey: syncerKey, Name: negName, Zone: testZone1}], endpointMap)
					_, endpointMap = generateEndpointSetAndMap(net.ParseIP("1.1.3.1"), 5, testInstance3, "8080")
					retMap[negMeta{SyncerKey: syncerKey, Name: negName, Zone: testZone2}] = unionEndpointMap(retMap[negMeta{SyncerKey: syncerKey, Name: negName, Zone: testZone2}], endpointMap)
					_, endpointMap = generateEndpointSetAndMap(net.ParseIP("1.1.4.1"), 5, testInstance4, "8080")
					retMap[negMeta{SyncerKey: syncerKey, Name: negName, Zone: testZone2}] = unionEndpointMap(retMap[negMeta{SyncerKey: syncerKey, Name: negName, Zone: testZone2}], endpointMap)
					return retMap
				},
			},
			{
				desc: "40 endpoints from 4 instances in 2 zone, and more endpoints are in pod mapping",
				input: func() (map[negtypes.NEGLocation]negtypes.NetworkEndpointSet, negtypes.EndpointPodMap) {
					retSet := map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
						{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(),
						{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(),
					}
					retMap := negtypes.EndpointPodMap{}

					endpointSet, _ := generateEndpointSetAndMap(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")
					retSet[negtypes.NEGLocation{Zone: testZone1, Subnet: defaultTestSubnet}] = retSet[negtypes.NEGLocation{Zone: testZone1, Subnet: defaultTestSubnet}].Union(endpointSet)
					_, endpointMap := generateEndpointSetAndMap(net.ParseIP("1.1.1.1"), 15, testInstance1, "8080")
					retMap = unionEndpointMap(retMap, endpointMap)

					endpointSet, _ = generateEndpointSetAndMap(net.ParseIP("1.1.2.1"), 10, testInstance2, "8080")
					retSet[negtypes.NEGLocation{Zone: testZone1, Subnet: defaultTestSubnet}] = retSet[negtypes.NEGLocation{Zone: testZone1, Subnet: defaultTestSubnet}].Union(endpointSet)
					_, endpointMap = generateEndpointSetAndMap(net.ParseIP("1.1.2.1"), 15, testInstance2, "8080")
					retMap = unionEndpointMap(retMap, endpointMap)

					endpointSet, _ = generateEndpointSetAndMap(net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")
					retSet[negtypes.NEGLocation{Zone: testZone2, Subnet: defaultTestSubnet}] = retSet[negtypes.NEGLocation{Zone: testZone2, Subnet: defaultTestSubnet}].Union(endpointSet)
					_, endpointMap = generateEndpointSetAndMap(net.ParseIP("1.1.3.1"), 15, testInstance3, "8080")
					retMap = unionEndpointMap(retMap, endpointMap)

					endpointSet, _ = generateEndpointSetAndMap(net.ParseIP("1.1.4.1"), 10, testInstance4, "8080")
					retSet[negtypes.NEGLocation{Zone: testZone2, Subnet: defaultTestSubnet}] = retSet[negtypes.NEGLocation{Zone: testZone2, Subnet: defaultTestSubnet}].Union(endpointSet)
					_, endpointMap = generateEndpointSetAndMap(net.ParseIP("1.1.4.1"), 15, testInstance4, "8080")
					retMap = unionEndpointMap(retMap, endpointMap)
					return retSet, retMap
				},
				expectOutput: func() map[negMeta]negtypes.EndpointPodMap {
					retMap := map[negMeta]negtypes.EndpointPodMap{
						{SyncerKey: syncerKey, Name: negName, Zone: testZone1}: {},
						{SyncerKey: syncerKey, Name: negName, Zone: testZone2}: {},
					}
					_, endpointMap := generateEndpointSetAndMap(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")
					retMap[negMeta{SyncerKey: syncerKey, Name: negName, Zone: testZone1}] = unionEndpointMap(retMap[negMeta{SyncerKey: syncerKey, Name: negName, Zone: testZone1}], endpointMap)
					_, endpointMap = generateEndpointSetAndMap(net.ParseIP("1.1.2.1"), 10, testInstance2, "8080")
					retMap[negMeta{SyncerKey: syncerKey, Name: negName, Zone: testZone1}] = unionEndpointMap(retMap[negMeta{SyncerKey: syncerKey, Name: negName, Zone: testZone1}], endpointMap)
					_, endpointMap = generateEndpointSetAndMap(net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")
					retMap[negMeta{SyncerKey: syncerKey, Name: negName, Zone: testZone2}] = unionEndpointMap(retMap[negMeta{SyncerKey: syncerKey, Name: negName, Zone: testZone2}], endpointMap)
					_, endpointMap = generateEndpointSetAndMap(net.ParseIP("1.1.4.1"), 10, testInstance4, "8080")
					retMap[negMeta{SyncerKey: syncerKey, Name: negName, Zone: testZone2}] = unionEndpointMap(retMap[negMeta{SyncerKey: syncerKey, Name: negName, Zone: testZone2}], endpointMap)
					return retMap
				},
			},
			{
				desc: "40 endpoints from 4 instances in 2 zone, but some nodes do not have endpoint pod mapping",
				input: func() (map[negtypes.NEGLocation]negtypes.NetworkEndpointSet, negtypes.EndpointPodMap) {
					retSet := map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
						{Zone: testZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(),
						{Zone: testZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(),
					}
					retMap := negtypes.EndpointPodMap{}
					endpointSet, endpointMap := generateEndpointSetAndMap(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")
					retSet[negtypes.NEGLocation{Zone: testZone1, Subnet: defaultTestSubnet}] = retSet[negtypes.NEGLocation{Zone: testZone1, Subnet: defaultTestSubnet}].Union(endpointSet)
					retMap = unionEndpointMap(retMap, endpointMap)
					endpointSet, _ = generateEndpointSetAndMap(net.ParseIP("1.1.2.1"), 10, testInstance2, "8080")
					retSet[negtypes.NEGLocation{Zone: testZone1, Subnet: defaultTestSubnet}] = retSet[negtypes.NEGLocation{Zone: testZone1, Subnet: defaultTestSubnet}].Union(endpointSet)
					endpointSet, endpointMap = generateEndpointSetAndMap(net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")
					retSet[negtypes.NEGLocation{Zone: testZone2, Subnet: defaultTestSubnet}] = retSet[negtypes.NEGLocation{Zone: testZone2, Subnet: defaultTestSubnet}].Union(endpointSet)
					retMap = unionEndpointMap(retMap, endpointMap)
					endpointSet, _ = generateEndpointSetAndMap(net.ParseIP("1.1.4.1"), 10, testInstance4, "8080")
					retSet[negtypes.NEGLocation{Zone: testZone2, Subnet: defaultTestSubnet}] = retSet[negtypes.NEGLocation{Zone: testZone2, Subnet: defaultTestSubnet}].Union(endpointSet)
					return retSet, retMap
				},
				expectOutput: func() map[negMeta]negtypes.EndpointPodMap {
					retMap := map[negMeta]negtypes.EndpointPodMap{
						{SyncerKey: syncerKey, Name: negName, Zone: testZone1}: {},
						{SyncerKey: syncerKey, Name: negName, Zone: testZone2}: {},
					}
					_, endpointMap := generateEndpointSetAndMap(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")
					retMap[negMeta{SyncerKey: syncerKey, Name: negName, Zone: testZone1}] = unionEndpointMap(retMap[negMeta{SyncerKey: syncerKey, Name: negName, Zone: testZone1}], endpointMap)
					_, endpointMap = generateEndpointSetAndMap(net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")
					retMap[negMeta{SyncerKey: syncerKey, Name: negName, Zone: testZone2}] = unionEndpointMap(retMap[negMeta{SyncerKey: syncerKey, Name: negName, Zone: testZone2}], endpointMap)
					return retMap
				},
			},
		} {
			reflector.Flush()
			endpointMap, endpointPodMap := tc.input()
			expectOutput := tc.expectOutput()
			transactionSyncer.commitPods(endpointMap, endpointPodMap)
			negNameSet := sets.NewString(reflector.negNames...)
			if len(expectOutput) != 0 && !(negNameSet.Len() == 1 && negNameSet.Has(transactionSyncer.NegSyncerKey.NegName)) {
				t.Errorf("For test case %q, expect neg name to be %v, but got %v", tc.desc, transactionSyncer.NegSyncerKey.NegName, negNameSet.List())
			}

			if !reflect.DeepEqual(expectOutput, reflector.pollMap) {
				t.Errorf("For test case %q, expect endpoint map to be %v, but got %v", tc.desc, expectOutput, reflector.pollMap)
			}
		}
	}
}

func TestCommitPodsMSC(t *testing.T) {
	vals := gce.DefaultTestClusterValues()
	vals.SubnetworkURL = defaultTestSubnetURL
	_, transactionSyncer, err := newTestTransactionSyncer(negtypes.NewAdapter(gce.NewFakeGCECloud(vals), negtypes.NewTestContext().NegMetrics), negtypes.VmIpPortEndpointType, "")
	if err != nil {
		t.Fatalf("failed to initialize transaction syncer: %v", err)
	}
	reflector := &testReflector{}
	transactionSyncer.reflector = reflector

	prevFlag := flags.F.EnableMultiSubnetClusterPhase1
	defer func() { flags.F.EnableMultiSubnetClusterPhase1 = prevFlag }()
	flags.F.EnableMultiSubnetClusterPhase1 = true

	defaultSubnetNegName := transactionSyncer.NegName
	defaultSubnetSyncerKey := transactionSyncer.NegSyncerKey

	nonDefaultSubnetNegName, err := transactionSyncer.namer.NonDefaultSubnetNEG(transactionSyncer.NegSyncerKey.Namespace, transactionSyncer.NegSyncerKey.Name, additionalTestSubnet, transactionSyncer.NegSyncerKey.PortTuple.Port)
	if err != nil {
		t.Fatalf("Failed to get non-default subnet NEG name: %v", err)
	}
	nonDefaultSubnetSyncerKey := transactionSyncer.NegSyncerKey
	nonDefaultSubnetSyncerKey.NegName = nonDefaultSubnetNegName

	for _, tc := range []struct {
		desc         string
		input        func() (map[negtypes.NEGLocation]negtypes.NetworkEndpointSet, negtypes.EndpointPodMap)
		expectOutput func() map[negMeta]negtypes.EndpointPodMap
	}{
		{
			desc: "20 endpoints from 2 instance in different subnets, in 1 zone",
			input: func() (map[negtypes.NEGLocation]negtypes.NetworkEndpointSet, negtypes.EndpointPodMap) {
				retSet := map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone1, Subnet: defaultTestSubnet}:    negtypes.NewNetworkEndpointSet(),
					{Zone: testZone1, Subnet: additionalTestSubnet}: negtypes.NewNetworkEndpointSet(),
				}
				retMap := negtypes.EndpointPodMap{}
				endpointSet, endpointMap := generateEndpointSetAndMap(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")
				retSet[negtypes.NEGLocation{Zone: testZone1, Subnet: defaultTestSubnet}] = retSet[negtypes.NEGLocation{Zone: testZone1, Subnet: defaultTestSubnet}].Union(endpointSet)
				retMap = unionEndpointMap(retMap, endpointMap)
				endpointSet, endpointMap = generateEndpointSetAndMap(net.ParseIP("1.1.2.1"), 10, testInstance2, "8080")
				retSet[negtypes.NEGLocation{Zone: testZone1, Subnet: additionalTestSubnet}] = retSet[negtypes.NEGLocation{Zone: testZone1, Subnet: additionalTestSubnet}].Union(endpointSet)
				retMap = unionEndpointMap(retMap, endpointMap)
				return retSet, retMap
			},
			expectOutput: func() map[negMeta]negtypes.EndpointPodMap {
				retMap := map[negMeta]negtypes.EndpointPodMap{
					{SyncerKey: defaultSubnetSyncerKey, Name: defaultSubnetNegName, Zone: testZone1}:       {},
					{SyncerKey: nonDefaultSubnetSyncerKey, Name: nonDefaultSubnetNegName, Zone: testZone1}: {},
				}
				_, endpointMap := generateEndpointSetAndMap(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")
				retMap[negMeta{SyncerKey: defaultSubnetSyncerKey, Name: defaultSubnetNegName, Zone: testZone1}] = unionEndpointMap(retMap[negMeta{SyncerKey: defaultSubnetSyncerKey, Name: defaultSubnetNegName, Zone: testZone1}], endpointMap)
				_, endpointMap = generateEndpointSetAndMap(net.ParseIP("1.1.2.1"), 10, testInstance2, "8080")
				retMap[negMeta{SyncerKey: nonDefaultSubnetSyncerKey, Name: nonDefaultSubnetNegName, Zone: testZone1}] = unionEndpointMap(retMap[negMeta{SyncerKey: nonDefaultSubnetSyncerKey, Name: nonDefaultSubnetNegName, Zone: testZone1}], endpointMap)
				return retMap
			},
		},
		{
			desc: "40 endpoints from 4 instance in different subnets, in 2 zones",
			input: func() (map[negtypes.NEGLocation]negtypes.NetworkEndpointSet, negtypes.EndpointPodMap) {
				retSet := map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone1, Subnet: defaultTestSubnet}:    negtypes.NewNetworkEndpointSet(),
					{Zone: testZone1, Subnet: additionalTestSubnet}: negtypes.NewNetworkEndpointSet(),
					{Zone: testZone2, Subnet: defaultTestSubnet}:    negtypes.NewNetworkEndpointSet(),
					{Zone: testZone2, Subnet: additionalTestSubnet}: negtypes.NewNetworkEndpointSet(),
				}
				retMap := negtypes.EndpointPodMap{}
				endpointSet, endpointMap := generateEndpointSetAndMap(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")
				retSet[negtypes.NEGLocation{Zone: testZone1, Subnet: defaultTestSubnet}] = retSet[negtypes.NEGLocation{Zone: testZone1, Subnet: defaultTestSubnet}].Union(endpointSet)
				retMap = unionEndpointMap(retMap, endpointMap)
				endpointSet, endpointMap = generateEndpointSetAndMap(net.ParseIP("1.1.2.1"), 10, testInstance2, "8080")
				retSet[negtypes.NEGLocation{Zone: testZone1, Subnet: additionalTestSubnet}] = retSet[negtypes.NEGLocation{Zone: testZone1, Subnet: additionalTestSubnet}].Union(endpointSet)
				retMap = unionEndpointMap(retMap, endpointMap)
				endpointSet, endpointMap = generateEndpointSetAndMap(net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")
				retSet[negtypes.NEGLocation{Zone: testZone2, Subnet: defaultTestSubnet}] = retSet[negtypes.NEGLocation{Zone: testZone2, Subnet: defaultTestSubnet}].Union(endpointSet)
				retMap = unionEndpointMap(retMap, endpointMap)
				endpointSet, endpointMap = generateEndpointSetAndMap(net.ParseIP("1.1.4.1"), 10, testInstance4, "8080")
				retSet[negtypes.NEGLocation{Zone: testZone2, Subnet: additionalTestSubnet}] = retSet[negtypes.NEGLocation{Zone: testZone2, Subnet: additionalTestSubnet}].Union(endpointSet)
				retMap = unionEndpointMap(retMap, endpointMap)
				return retSet, retMap
			},
			expectOutput: func() map[negMeta]negtypes.EndpointPodMap {
				retMap := map[negMeta]negtypes.EndpointPodMap{
					{SyncerKey: defaultSubnetSyncerKey, Name: defaultSubnetNegName, Zone: testZone1}:       {},
					{SyncerKey: nonDefaultSubnetSyncerKey, Name: nonDefaultSubnetNegName, Zone: testZone1}: {},
					{SyncerKey: defaultSubnetSyncerKey, Name: defaultSubnetNegName, Zone: testZone2}:       {},
					{SyncerKey: nonDefaultSubnetSyncerKey, Name: nonDefaultSubnetNegName, Zone: testZone2}: {},
				}
				_, endpointMap := generateEndpointSetAndMap(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")
				retMap[negMeta{SyncerKey: defaultSubnetSyncerKey, Name: defaultSubnetNegName, Zone: testZone1}] = unionEndpointMap(retMap[negMeta{SyncerKey: defaultSubnetSyncerKey, Name: defaultSubnetNegName, Zone: testZone1}], endpointMap)
				_, endpointMap = generateEndpointSetAndMap(net.ParseIP("1.1.2.1"), 10, testInstance2, "8080")
				retMap[negMeta{SyncerKey: nonDefaultSubnetSyncerKey, Name: nonDefaultSubnetNegName, Zone: testZone1}] = unionEndpointMap(retMap[negMeta{SyncerKey: nonDefaultSubnetSyncerKey, Name: nonDefaultSubnetNegName, Zone: testZone1}], endpointMap)
				_, endpointMap = generateEndpointSetAndMap(net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")
				retMap[negMeta{SyncerKey: defaultSubnetSyncerKey, Name: defaultSubnetNegName, Zone: testZone2}] = unionEndpointMap(retMap[negMeta{SyncerKey: defaultSubnetSyncerKey, Name: defaultSubnetNegName, Zone: testZone2}], endpointMap)
				_, endpointMap = generateEndpointSetAndMap(net.ParseIP("1.1.4.1"), 10, testInstance4, "8080")
				retMap[negMeta{SyncerKey: nonDefaultSubnetSyncerKey, Name: nonDefaultSubnetNegName, Zone: testZone2}] = unionEndpointMap(retMap[negMeta{SyncerKey: nonDefaultSubnetSyncerKey, Name: nonDefaultSubnetNegName, Zone: testZone2}], endpointMap)
				return retMap
			},
		},
		{
			desc: "40 endpoints from 4 instance in different subnets, in 2 zones",
			input: func() (map[negtypes.NEGLocation]negtypes.NetworkEndpointSet, negtypes.EndpointPodMap) {
				retSet := map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone1, Subnet: defaultTestSubnet}:    negtypes.NewNetworkEndpointSet(),
					{Zone: testZone1, Subnet: additionalTestSubnet}: negtypes.NewNetworkEndpointSet(),
					{Zone: testZone2, Subnet: defaultTestSubnet}:    negtypes.NewNetworkEndpointSet(),
					{Zone: testZone2, Subnet: additionalTestSubnet}: negtypes.NewNetworkEndpointSet(),
				}
				retMap := negtypes.EndpointPodMap{}
				endpointSet, endpointMap := generateEndpointSetAndMap(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")
				retSet[negtypes.NEGLocation{Zone: testZone1, Subnet: defaultTestSubnet}] = retSet[negtypes.NEGLocation{Zone: testZone1, Subnet: defaultTestSubnet}].Union(endpointSet)
				retMap = unionEndpointMap(retMap, endpointMap)
				endpointSet, endpointMap = generateEndpointSetAndMap(net.ParseIP("1.1.2.1"), 10, testInstance2, "8080")
				retSet[negtypes.NEGLocation{Zone: testZone1, Subnet: additionalTestSubnet}] = retSet[negtypes.NEGLocation{Zone: testZone1, Subnet: additionalTestSubnet}].Union(endpointSet)
				retMap = unionEndpointMap(retMap, endpointMap)
				endpointSet, endpointMap = generateEndpointSetAndMap(net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")
				retSet[negtypes.NEGLocation{Zone: testZone2, Subnet: defaultTestSubnet}] = retSet[negtypes.NEGLocation{Zone: testZone2, Subnet: defaultTestSubnet}].Union(endpointSet)
				retMap = unionEndpointMap(retMap, endpointMap)
				endpointSet, endpointMap = generateEndpointSetAndMap(net.ParseIP("1.1.4.1"), 10, testInstance4, "8080")
				retSet[negtypes.NEGLocation{Zone: testZone2, Subnet: additionalTestSubnet}] = retSet[negtypes.NEGLocation{Zone: testZone2, Subnet: additionalTestSubnet}].Union(endpointSet)
				retMap = unionEndpointMap(retMap, endpointMap)
				return retSet, retMap
			},
			expectOutput: func() map[negMeta]negtypes.EndpointPodMap {
				retMap := map[negMeta]negtypes.EndpointPodMap{
					{SyncerKey: defaultSubnetSyncerKey, Name: defaultSubnetNegName, Zone: testZone1}:       {},
					{SyncerKey: nonDefaultSubnetSyncerKey, Name: nonDefaultSubnetNegName, Zone: testZone1}: {},
					{SyncerKey: defaultSubnetSyncerKey, Name: defaultSubnetNegName, Zone: testZone2}:       {},
					{SyncerKey: nonDefaultSubnetSyncerKey, Name: nonDefaultSubnetNegName, Zone: testZone2}: {},
				}
				_, endpointMap := generateEndpointSetAndMap(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")
				retMap[negMeta{SyncerKey: defaultSubnetSyncerKey, Name: defaultSubnetNegName, Zone: testZone1}] = unionEndpointMap(retMap[negMeta{SyncerKey: defaultSubnetSyncerKey, Name: defaultSubnetNegName, Zone: testZone1}], endpointMap)
				_, endpointMap = generateEndpointSetAndMap(net.ParseIP("1.1.2.1"), 10, testInstance2, "8080")
				retMap[negMeta{SyncerKey: nonDefaultSubnetSyncerKey, Name: nonDefaultSubnetNegName, Zone: testZone1}] = unionEndpointMap(retMap[negMeta{SyncerKey: nonDefaultSubnetSyncerKey, Name: nonDefaultSubnetNegName, Zone: testZone1}], endpointMap)
				_, endpointMap = generateEndpointSetAndMap(net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")
				retMap[negMeta{SyncerKey: defaultSubnetSyncerKey, Name: defaultSubnetNegName, Zone: testZone2}] = unionEndpointMap(retMap[negMeta{SyncerKey: defaultSubnetSyncerKey, Name: defaultSubnetNegName, Zone: testZone2}], endpointMap)
				_, endpointMap = generateEndpointSetAndMap(net.ParseIP("1.1.4.1"), 10, testInstance4, "8080")
				retMap[negMeta{SyncerKey: nonDefaultSubnetSyncerKey, Name: nonDefaultSubnetNegName, Zone: testZone2}] = unionEndpointMap(retMap[negMeta{SyncerKey: nonDefaultSubnetSyncerKey, Name: nonDefaultSubnetNegName, Zone: testZone2}], endpointMap)
				return retMap
			},
		},
	} {
		reflector.Flush()
		endpointMap, endpointPodMap := tc.input()
		expectOutput := tc.expectOutput()
		transactionSyncer.commitPods(endpointMap, endpointPodMap)
		negNameSet := sets.NewString(reflector.negNames...)
		if len(expectOutput) != 0 && negNameSet.Len() != 2 {
			t.Errorf("For test case %q, expect two negs, but got %v", tc.desc, negNameSet.List())
		}

		if diff := cmp.Diff(expectOutput, reflector.pollMap); diff != "" {
			t.Errorf("For test case %q, expect endpoint map to be %v, but got %v, diff = %q", tc.desc, expectOutput, reflector.pollMap, diff)
		}
	}
}

func TestTransactionSyncerWithNegCR(t *testing.T) {
	testNetwork := cloud.ResourcePath("network", &meta.Key{Name: "test-network"})
	testSubnetwork := defaultTestSubnetURL

	fakeCloud := negtypes.NewFakeNetworkEndpointGroupCloud(testSubnetwork, testNetwork)
	testNegType := negtypes.VmIpPortEndpointType

	testCases := []struct {
		desc      string
		negExists bool
		negDesc   string
		// crStatusPopulated indicates if the NEG CR in this cluster has NEG
		// status populated before we call ensureNetworkEndpointGroups().
		// This is part of the test setup instead of an expectation on the test
		// result.
		// The fields populated are NEG Initialized and Sync condition, and
		// the list of NEG references.
		crStatusPopulated bool
		customName        bool
		expectErr         bool

		// expectNoopOnNegStatus indicates if the NEG controller should do
		// no-op on NEG CR Status.
		// This occurs when the NEG controller/syncer doesn't own this NEG.
		// Current, there are two kinds of situation:
		// 1. When we detect a conflict on NEG description within the same
		//    cluster in the same namespace. This implies the CR is owned by a
		//    different syncer.
		// 2. Custom named NEG without NEG description. In this case, customers
		//    may have created this NEG outside of the controller or through
		//    some other integration. GKE managed custom named NEG would never
		//    have no description, so this is another case where our Controller
		//    might not be the one owning this NEG.
		//
		// In term of test, we should expect the NEG Status stays the same.
		// There should be no change in the NEG status condition and the number
		// of NEG references in NegObjRef.
		expectNoopOnNegStatus bool
	}{
		{
			desc:              "Neg does not exist",
			negExists:         false,
			negDesc:           "",
			crStatusPopulated: false,
			expectErr:         false,
		},
		{
			desc:              "Neg exists, cr has populated status, without neg description",
			negExists:         true,
			negDesc:           "",
			crStatusPopulated: true,
			expectErr:         false,
		},
		{
			desc:                  "Neg exists, custom name, without neg description",
			negExists:             true,
			negDesc:               "",
			crStatusPopulated:     false,
			customName:            true,
			expectErr:             true,
			expectNoopOnNegStatus: false,
		},
		{
			desc:      "Neg exists, cr has with populated status, with correct neg description",
			negExists: true,
			negDesc: utils.StandardNEGDescription{
				ClusterUID:  kubeSystemUID,
				Namespace:   testServiceNamespace,
				ServiceName: testServiceName,
				Port:        "80",
			}.String(),
			crStatusPopulated: true,
			expectErr:         false,
		},
		{
			desc:              "Neg exists, without neg description",
			negExists:         true,
			negDesc:           "",
			crStatusPopulated: false,
			expectErr:         false,
		},
		{
			desc:      "Neg exists, with correct neg description",
			negExists: true,
			negDesc: utils.StandardNEGDescription{
				ClusterUID:  kubeSystemUID,
				Namespace:   testServiceNamespace,
				ServiceName: testServiceName,
				Port:        "80",
			}.String(),
			crStatusPopulated: false,
			expectErr:         false,
		},
		{
			desc:      "Neg exists, with mismatched cluster id in neg description",
			negExists: true,
			negDesc: utils.StandardNEGDescription{
				ClusterUID:  "cluster-2",
				Namespace:   testServiceNamespace,
				ServiceName: testServiceName,
				Port:        "80",
			}.String(),
			crStatusPopulated: false,
			expectErr:         true,
		},
		{
			desc:      "Neg exists, with mismatched namespace in neg description",
			negExists: true,
			negDesc: utils.StandardNEGDescription{
				ClusterUID:  kubeSystemUID,
				Namespace:   "namespace-2",
				ServiceName: testServiceName,
				Port:        "80",
			}.String(),
			crStatusPopulated: false,
			expectErr:         true,
		},
		{
			desc:      "Neg exists, with mismatched service in neg description",
			negExists: true,
			negDesc: utils.StandardNEGDescription{
				ClusterUID:  kubeSystemUID,
				Namespace:   testServiceNamespace,
				ServiceName: "service-2",
				Port:        "80",
			}.String(),
			// This indicate a different syncer is owning the CR, and has already populated NEG CR Status with valid content.
			crStatusPopulated:     true,
			expectErr:             true,
			expectNoopOnNegStatus: true,
		},
		{
			desc:      "Neg exists, with mismatched port in neg description",
			negExists: true,
			negDesc: utils.StandardNEGDescription{
				ClusterUID:  kubeSystemUID,
				Namespace:   testServiceNamespace,
				ServiceName: testServiceName,
				Port:        "81",
			}.String(),
			// This indicate a different syncer is owning the CR, and has already populated NEG CR Status with valid content.
			crStatusPopulated:     true,
			expectErr:             true,
			expectNoopOnNegStatus: true,
		},
		{
			desc:      "Neg exists, cr has populated status, but error during initialization",
			negExists: true,
			// Cause error by having a conflicting neg description
			negDesc: utils.StandardNEGDescription{
				ClusterUID:  kubeSystemUID,
				Namespace:   testServiceNamespace,
				ServiceName: testServiceName,
				Port:        "81", // Expected port to be 80
			}.String(),
			crStatusPopulated:     true,
			expectErr:             true,
			expectNoopOnNegStatus: true,
		},
	}

	for _, tc := range testCases {
		var customNEGName string
		if tc.customName {
			customNEGName = testNegName
		}
		_, syncer, err := newTestTransactionSyncer(fakeCloud, testNegType, customNEGName)
		if err != nil {
			t.Fatalf("failed to initialize transaction syncer: %v", err)
		}
		negClient := syncer.statusHandler.(*negstatushandler.TestSvcNegStatusHandler).SvcNEGClient()
		t.Run(tc.desc, func(t *testing.T) {
			// fakeZoneGetter will list 3 zones for VM_IP_PORT NEGs.
			expectZones := sets.NewString(negtypes.TestZone1, negtypes.TestZone2, negtypes.TestZone4)

			var expectedNegRefs map[string]negv1beta1.NegObjectReference
			var err error
			if tc.negExists {
				for zone := range expectZones {
					fakeCloud.CreateNetworkEndpointGroup(&composite.NetworkEndpointGroup{
						Version:             syncer.NegSyncerKey.GetAPIVersion(),
						Name:                testNegName,
						NetworkEndpointType: string(syncer.NegSyncerKey.NegType),
						Network:             fakeCloud.NetworkURL(),
						Subnetwork:          fakeCloud.SubnetworkURL(),
						Description:         tc.negDesc,
					}, zone, klog.TODO())
				}
				expectedNegRefs, err = negObjectReferences(fakeCloud, negv1beta1.ActiveState, expectZones, syncer.NegSyncerKey.NegName)
				if err != nil {
					t.Errorf("Failed to get negObjRef from NEG CR: %v", err)
				}
			}
			var refs []negv1beta1.NegObjectReference
			if tc.crStatusPopulated {
				for _, neg := range expectedNegRefs {
					refs = append(refs, neg)
				}
			}

			// Since timestamp gets truncated to the second, there is a chance that the timestamps will be the same as LastTransitionTime or LastSyncTime so use creation TS from an earlier date.
			creationTS := metav1.Date(2020, time.July, 23, 0, 0, 0, 0, time.UTC)
			//Create NEG CR for Syncer to update status on
			origCR := createNegCR(testNegName, creationTS, tc.crStatusPopulated, tc.crStatusPopulated, refs)
			neg, err := negClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(testServiceNamespace).Create(context.Background(), origCR, metav1.CreateOptions{})
			if err != nil {
				t.Errorf("Failed to create test NEG CR: %s", err)
			}
			syncer.statusHandler.(*negstatushandler.TestSvcNegStatusHandler).SvcNEGLister().Add(neg)

			_, err = syncer.ensureNetworkEndpointGroups()
			if !tc.expectErr && err != nil {
				t.Errorf("Expected no error, but got: %v", err)
			}
			if tc.expectErr && err == nil {
				t.Errorf("Expected error, but got none")
			}

			negCR, err := negClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(testServiceNamespace).Get(context.Background(), testNegName, metav1.GetOptions{})
			if err != nil {
				t.Errorf("Failed to get NEG from neg client: %s", err)
			}
			if !tc.expectErr {
				expectedNegRefs, err = negObjectReferences(fakeCloud, negv1beta1.ActiveState, expectZones, syncer.NegSyncerKey.NegName)
				if err != nil {
					t.Errorf("Failed to get negObjRef from NEG CR: %v", err)
				}
			}
			// if error occurs, expect that neg object references are not populated
			if tc.expectErr && !tc.crStatusPopulated {
				expectedNegRefs = nil
			}

			// NEG Object References should exist if:
			//  1. ensureNetworkEndpointGroups() doesn't result in errors, which
			//     should populate the NEG Object Reference for NEGs that have
			//     been successfully ensured.
			//  2. NEG CR is owned by a differ syncer, and the NEG object refs
			//     have been populated.
			expectPopulatedNegRefs := !tc.expectErr || (tc.crStatusPopulated && tc.expectNoopOnNegStatus)
			checkNegCR(t, negCR, creationTS, expectZones, nil, expectPopulatedNegRefs, false, fakeCloud)
			if tc.expectErr && tc.expectNoopOnNegStatus {
				// If CR is populated, we should have initialized and synced condition
				var expectedConditionLen int
				if tc.crStatusPopulated {
					expectedConditionLen = 2
				}

				if len(negCR.Status.Conditions) != expectedConditionLen {
					t.Errorf("Expected no change in NEG CR, but got len(negCR.Status.Conditions) = %d", len(negCR.Status.Conditions))
				}
				if len(negCR.Status.NetworkEndpointGroups) != len(expectedNegRefs) {
					t.Errorf("Expected no change in NEG CR, but got len(negCR.Status.NetworkEndpointGroups) = %d", len(negCR.Status.NetworkEndpointGroups))
				}
			}
			if tc.expectErr && !tc.expectNoopOnNegStatus {
				checkCondition(t, negCR.Status.Conditions, negv1beta1.Initialized, creationTS, corev1.ConditionFalse, true)
			}
			if tc.expectErr && tc.expectNoopOnNegStatus {
				checkCondition(t, negCR.Status.Conditions, negv1beta1.Initialized, creationTS, corev1.ConditionTrue, false)
			}
			if !tc.expectErr && tc.crStatusPopulated {
				checkCondition(t, negCR.Status.Conditions, negv1beta1.Initialized, creationTS, corev1.ConditionTrue, false)
			}
			if !tc.expectErr && !tc.crStatusPopulated {
				checkCondition(t, negCR.Status.Conditions, negv1beta1.Initialized, creationTS, corev1.ConditionTrue, true)
			}

			if tc.expectErr || tc.negExists {
				// Errored, so no expectation on created negs or negs were created beforehand
				return
			}

			// Verify the NEGs are created as expected
			retZones := sets.NewString()

			ret, _ := fakeCloud.AggregatedListNetworkEndpointGroup(syncer.NegSyncerKey.GetAPIVersion(), klog.TODO())
			for key, neg := range ret {
				retZones.Insert(key.Zone)
				if neg.Name != testNegName {
					t.Errorf("Unexpected neg %q, expected %q", neg.Name, testNegName)
				}

				checkNegDescription(t, syncer, neg.Description)
			}

			if !expectZones.Equal(retZones) {
				t.Errorf("Expected to find these zones: %+v, instead found: %+v", expectZones, retZones)
			}
		})

		negClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(testServiceNamespace).Delete(context.TODO(), testNegName, metav1.DeleteOptions{})

		syncer.cloud.DeleteNetworkEndpointGroup(testNegName, negtypes.TestZone1, syncer.NegSyncerKey.GetAPIVersion(), klog.TODO())
		syncer.cloud.DeleteNetworkEndpointGroup(testNegName, negtypes.TestZone2, syncer.NegSyncerKey.GetAPIVersion(), klog.TODO())
		syncer.cloud.DeleteNetworkEndpointGroup(testNegName, negtypes.TestZone3, syncer.NegSyncerKey.GetAPIVersion(), klog.TODO())
		syncer.cloud.DeleteNetworkEndpointGroup(testNegName, negtypes.TestZone4, syncer.NegSyncerKey.GetAPIVersion(), klog.TODO())

	}
}

func TestEnsureNetworkEndpointGroupsMSC(t *testing.T) {
	zones := []string{negtypes.TestZone1, negtypes.TestZone2, negtypes.TestZone3}
	testNetworkURL := cloud.SelfLink(meta.VersionGA, "mock-project", "networks", meta.GlobalKey(defaultTestSubnet))
	testSubnetworkURL := cloud.SelfLink(meta.VersionGA, "mock-project", "subnetworks", meta.RegionalKey(defaultTestSubnet, "test-region"))
	testNegType := negtypes.VmIpPortEndpointType
	additionalTestSubnetworkURL := cloud.SelfLink(meta.VersionGA, "mock-project", "subnetworks", meta.RegionalKey(additionalTestSubnet, "test-region"))

	nodeTopologyCrWithDefaultSubnetOnly := nodetopologyv1.NodeTopology{
		TypeMeta: metav1.TypeMeta{
			Kind:       "NodeTopology",
			APIVersion: "networking.gke.io/v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: "default",
		},
		Status: nodetopologyv1.NodeTopologyStatus{
			Subnets: []nodetopologyv1.SubnetConfig{
				{Name: defaultTestSubnet, SubnetPath: fmt.Sprintf("projects/mock-project/regions/test-region/subnetworks/%s", defaultTestSubnet)},
			},
		},
	}
	nodeTopologyCrWithAdditionalSubnets := nodeTopologyCrWithDefaultSubnetOnly
	nodeTopologyCrWithAdditionalSubnets.Status.Subnets = append(nodeTopologyCrWithAdditionalSubnets.Status.Subnets,
		nodetopologyv1.SubnetConfig{
			Name:       additionalTestSubnet,
			SubnetPath: fmt.Sprintf("projects/mock-project/regions/test-region/subnetworks/%s", additionalTestSubnet),
		},
	)

	currNodeTopologyCRName := flags.F.NodeTopologyCRName
	prevFlag := flags.F.EnableMultiSubnetClusterPhase1
	defer func() {
		flags.F.NodeTopologyCRName = currNodeTopologyCRName
		flags.F.EnableMultiSubnetClusterPhase1 = prevFlag
	}()
	flags.F.NodeTopologyCRName = "default"
	flags.F.EnableMultiSubnetClusterPhase1 = true

	negDesc := utils.StandardNEGDescription{
		ClusterUID:  kubeSystemUID,
		Namespace:   testServiceNamespace,
		ServiceName: testServiceName,
		Port:        "80",
	}.String()
	testCases := []struct {
		desc           string
		customNEGName  string
		nodeTopologyCr *nodetopologyv1.NodeTopology
		negDesc        string
		expectError    bool
		// expectNeedToUpdate indicates whether there is any conflicting NEG description.
		// When there is conflict, we do not update NEG Object Ref.
		expectNeedToUpdate bool
	}{
		{
			desc:               "NodeTopology CR doesn't exist",
			expectError:        false,
			negDesc:            negDesc,
			expectNeedToUpdate: true,
		},
		{
			desc:               "NodeTopology CR only contains default subnet",
			nodeTopologyCr:     &nodeTopologyCrWithDefaultSubnetOnly,
			negDesc:            negDesc,
			expectNeedToUpdate: true,
		},
		{
			desc:               "NodeTopology CR contains additional subnets, auto-generated NEG name",
			nodeTopologyCr:     &nodeTopologyCrWithAdditionalSubnets,
			negDesc:            negDesc,
			expectNeedToUpdate: true,
		},
		{
			desc:               "NodeTopology CR contains additional subnets, custom NEG name not exceeding character limit",
			customNEGName:      "custom-neg",
			nodeTopologyCr:     &nodeTopologyCrWithAdditionalSubnets,
			negDesc:            negDesc,
			expectError:        false,
			expectNeedToUpdate: true,
		},
		{
			desc:               "NodeTopology CR contains additional subnets, custom NEG name exceeding character limit",
			customNEGName:      "012345678901234567890123456789012345678901234567890123456", // 57 characters
			nodeTopologyCr:     &nodeTopologyCrWithAdditionalSubnets,
			negDesc:            negDesc,
			expectError:        true,
			expectNeedToUpdate: true,
		},
		{
			desc:           "NodeTopology CR contains additional subnets, conflicting NEG description",
			nodeTopologyCr: &nodeTopologyCrWithAdditionalSubnets,
			negDesc: utils.StandardNEGDescription{
				ClusterUID:  kubeSystemUID,
				Namespace:   testServiceNamespace,
				ServiceName: testServiceName,
				Port:        "81", // Expected port to be 80
			}.String(),
			expectError:        true,
			expectNeedToUpdate: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			fakeCloud := negtypes.NewFakeNetworkEndpointGroupCloud(testSubnetworkURL, testNetworkURL)

			_, syncer, err := newTestTransactionSyncer(fakeCloud, testNegType, tc.customNEGName)
			if err != nil {
				t.Fatalf("failed to initialize transaction syncer: %v", err)
			}
			zonegetter.SetNodeTopologyHasSynced(syncer.topologyProvider.(*zonegetter.ZoneGetter), func() bool { return true })

			negName := syncer.NegSyncerKey.NegName

			for _, zone := range zones {
				err := fakeCloud.CreateNetworkEndpointGroup(&composite.NetworkEndpointGroup{
					Version:             syncer.NegSyncerKey.GetAPIVersion(),
					Name:                negName,
					NetworkEndpointType: string(syncer.NegSyncerKey.NegType),
					Network:             fakeCloud.NetworkURL(),
					Subnetwork:          fakeCloud.SubnetworkURL(),
					Description:         tc.negDesc,
				}, zone, klog.TODO())
				if err != nil {
					t.Fatalf("Failed to create NEG: %v", err)
				}
			}

			negClient := syncer.statusHandler.(*negstatushandler.TestSvcNegStatusHandler).SvcNEGClient()
			negRefByZone, err := negObjectReferences(fakeCloud, negv1beta1.ActiveState, sets.NewString(zones...), syncer.NegSyncerKey.NegName)
			if err != nil {
				t.Errorf("Failed to get negObjRef from NEG CR: %v", err)
			}
			var refs []negv1beta1.NegObjectReference
			for _, neg := range negRefByZone {
				refs = append(refs, neg)
			}
			origCR := createNegCR(negName, metav1.Now(), true, true, refs)
			initialNegCr, err := negClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(testServiceNamespace).Create(context.Background(), origCR, metav1.CreateOptions{})
			if err != nil {
				t.Fatalf("Failed to create test NEG CR: %s", err)
			}
			syncer.statusHandler.(*negstatushandler.TestSvcNegStatusHandler).SvcNEGLister().Add(initialNegCr)

			if tc.nodeTopologyCr != nil {
				if err := zonegetter.AddNodeTopologyCR(syncer.topologyProvider.(*zonegetter.ZoneGetter), tc.nodeTopologyCr); err != nil {
					t.Fatalf("Failed to create Node Topology CR: %v", err)
				}
				zg := syncer.topologyProvider.(*zonegetter.ZoneGetter)
				for _, subnetConfig := range tc.nodeTopologyCr.Status.Subnets {
					if subnetConfig.Name != defaultTestSubnet {
						for _, zone := range zones {
							nodeName := fmt.Sprintf("node-%s-%s", zone, subnetConfig.Name)
							if err := addFakeNodeWithSubnet(zg, syncer.nodeLister, nodeName, zone, subnetConfig.Name); err != nil {
								t.Fatalf("Failed to add fake node for subnet %s: %v", subnetConfig.Name, err)
							}
						}
					}
				}
			}

			_, err = syncer.ensureNetworkEndpointGroups()

			if tc.expectError && err == nil {
				t.Errorf("Got no errors after ensureNetworkEndpointGroupsFromNodeTopology(), expected errors")
			}
			if !tc.expectError && err != nil {
				t.Errorf("Got errors %v after ensureNetworkEndpointGroupsFromNodeTopology(), expected no errors", err)
			}

			syncedNegCR, err := negClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(testServiceNamespace).Get(context.Background(), negName, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("Failed to get NEG from neg client: %s", err)
			}
			if tc.expectNeedToUpdate {
				if reflect.DeepEqual(initialNegCr.Status, syncedNegCR.Status) {
					t.Errorf("Detected no updates on NEG CR status after ensureNetworkEndpointGroups(), expected updates:\nNEG CR Status: %v", syncedNegCR.Status)
				}

				for _, neg := range syncedNegCR.Status.NetworkEndpointGroups {
					expectedNegSubnetUrl := testSubnetworkURL
					// If this NEG is not in the default subnets
					resourceID, err := cloud.ParseResourceURL(neg.SelfLink)
					if err != nil {
						t.Fatalf("Failed to parse NEG SelfLink %q: %v", neg.SelfLink, err)
					}
					if resourceID.Key.Name != negName {
						expectedNegSubnetUrl = additionalTestSubnetworkURL
					}
					if neg.SubnetURL != expectedNegSubnetUrl {
						t.Errorf("For neg %q, got subnet URL = %q, expected %q", neg.SelfLink, neg.SubnetURL, expectedNegSubnetUrl)
					}
				}

			} else {
				if !reflect.DeepEqual(initialNegCr.Status, syncedNegCR.Status) {
					t.Errorf("Detected updates on NEG CR status after ensureNetworkEndpointGroups(), expected no updates:\nbefore %+v,\n after %+v", initialNegCr.Status, syncedNegCR.Status)
				}
			}
		})
	}
}

// TestReportStatusWithMultiSubnetCluster iterates over different zone
// transition situation, and checks if NEG Object Reference in the corresponding
// zone has the expected State.
func TestReportStatusWithMultiSubnetCluster(t *testing.T) {
	testNetwork := cloud.ResourcePath("network", &meta.Key{Name: "test-network"})
	testNegType := negtypes.VmIpPortEndpointType
	prevEnableMultiSubnetClusterPhase1 := flags.F.EnableMultiSubnetClusterPhase1
	prevNodeTopologyCRName := flags.F.NodeTopologyCRName
	defer func() {
		flags.F.EnableMultiSubnetClusterPhase1 = prevEnableMultiSubnetClusterPhase1
		flags.F.NodeTopologyCRName = prevNodeTopologyCRName
	}()
	flags.F.EnableMultiSubnetClusterPhase1 = true
	flags.F.NodeTopologyCRName = "default"

	// Active zones: zone1, zone2.
	// Inactive zones: zone3
	oldActiveZones := sets.NewString(negtypes.TestZone1, negtypes.TestZone2)
	oldInactiveZones := sets.NewString(negtypes.TestZone3)

	defaultSubnetConfig := nodetopologyv1.SubnetConfig{Name: defaultTestSubnet, SubnetPath: fmt.Sprintf("projects/mock-project/regions/test-region/subnetworks/%s", defaultTestSubnet)}
	secondarySubnetConfig1 := nodetopologyv1.SubnetConfig{Name: secondaryTestSubnet1, SubnetPath: fmt.Sprintf("projects/mock-project/regions/test-region/subnetworks/%s", secondaryTestSubnet1)}
	secondarySubnetConfig2 := nodetopologyv1.SubnetConfig{Name: secondaryTestSubnet2, SubnetPath: fmt.Sprintf("projects/mock-project/regions/test-region/subnetworks/%s", secondaryTestSubnet2)}

	originalNonDefaultSubnets := []nodetopologyv1.SubnetConfig{secondarySubnetConfig1}

	testCases := []struct {
		desc              string
		newActiveZones    sets.String
		newInactiveZones  sets.String
		nonDefaultSubnets []nodetopologyv1.SubnetConfig
	}{
		{
			desc:              "Add a new zone zone4, an additional NEG ref should be added to NEG CR with ACTIVE status",
			newActiveZones:    sets.NewString(negtypes.TestZone1, negtypes.TestZone2, negtypes.TestZone4),
			newInactiveZones:  sets.NewString(negtypes.TestZone3),
			nonDefaultSubnets: originalNonDefaultSubnets,
		},
		{
			desc:              "Removed an ACTIVE zone zone2, corresponding NEG ref should still in NEG CR but with INACTIVE status",
			newActiveZones:    sets.NewString(negtypes.TestZone1),
			newInactiveZones:  sets.NewString(negtypes.TestZone2, negtypes.TestZone3),
			nonDefaultSubnets: originalNonDefaultSubnets,
		},
		{
			desc:              "Add back an INACTIVE zone zone3, the NEG ref in this zone should become ACTIVE in NEG CR",
			newActiveZones:    sets.NewString(negtypes.TestZone1, negtypes.TestZone2, negtypes.TestZone3),
			nonDefaultSubnets: originalNonDefaultSubnets,
		},
		{
			desc:              "Add secondarySubnet2 and remove secondarySubnet1, the NEG Refs in secondarySubnet1 should become TO_BE_DELETED in NEG CR, NEGs in secondarySubnet1 should be ACTIVE",
			newActiveZones:    oldActiveZones,
			newInactiveZones:  oldInactiveZones,
			nonDefaultSubnets: []nodetopologyv1.SubnetConfig{secondarySubnetConfig2},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			fakeCloud := negtypes.NewFakeNetworkEndpointGroupCloud(defaultTestSubnetURL, testNetwork)
			nodeTopologyInformer := zonegetter.FakeNodeTopologyInformer()
			_, syncer, err := newTestTransactionSyncerWithTopologyInformer(fakeCloud, testNegType, "", nodeTopologyInformer)
			zonegetter.SetNodeTopologyHasSynced(syncer.topologyProvider.(*zonegetter.ZoneGetter), func() bool { return true })
			if err != nil {
				t.Fatalf("failed to initialize transaction syncer: %v", err)
			}
			svcNegClient := syncer.statusHandler.(*negstatushandler.TestSvcNegStatusHandler).SvcNEGClient()

			// Add topology to relect new state (default + non default subnets)
			nodeTopologyInformer.GetIndexer().Add(&nodetopologyv1.NodeTopology{
				TypeMeta: metav1.TypeMeta{
					Kind:       "NodeTopology",
					APIVersion: "networking.gke.io/v1",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name: flags.F.NodeTopologyCRName,
				},

				Status: nodetopologyv1.NodeTopologyStatus{
					Subnets: append(tc.nonDefaultSubnets, defaultSubnetConfig),
				},
			})

			// Generate maps and lists to aid in test setup and verification
			// Generate map of Subnet to Neg Names to be used
			allSubnets := append(tc.nonDefaultSubnets, originalNonDefaultSubnets...)
			subnetToNameMap := generateNonDefaultSubnetNegNameMap(t, syncer, allSubnets)

			// add default subnet to list and maps
			allSubnets = append(allSubnets, defaultSubnetConfig)
			subnetToNameMap[defaultSubnetConfig] = testNegName

			// these are the original subnets that was the state at the last sync
			originalSubnets := append(originalNonDefaultSubnets, defaultSubnetConfig)
			// currentSubnets is the current state of subnets
			currentSubnets := append(tc.nonDefaultSubnets, defaultSubnetConfig)

			var initialNegRefs []negv1beta1.NegObjectReference
			for _, subnetConfig := range originalSubnets {
				// Create initial NEGs, and get their Object Ref to be used in NEG CR.
				negName := subnetToNameMap[subnetConfig]
				initialNegRefs = append(initialNegRefs, getNegObjectReferences(createNEGs(t, syncer, fakeCloud, negName, subnetConfig.SubnetPath, oldInactiveZones), negv1beta1.InactiveState)...)
				initialNegRefs = append(initialNegRefs, getNegObjectReferences(createNEGs(t, syncer, fakeCloud, negName, subnetConfig.SubnetPath, oldActiveZones), negv1beta1.ActiveState)...)
			}

			// Create NEG CR.
			creationTS := metav1.Now()
			origCR := createNegCR(testNegName, creationTS, true, true, initialNegRefs)
			svcNeg, err := svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(testServiceNamespace).Create(context.Background(), origCR, metav1.CreateOptions{})
			if err != nil {
				t.Errorf("Failed to create test NEG CR: %s", err)
			}
			syncer.statusHandler.(*negstatushandler.TestSvcNegStatusHandler).SvcNEGLister().Add(svcNeg)

			previousZones := oldActiveZones.Union(oldInactiveZones)
			// Create a NEG in a new zone if zone expanded.
			// This is the input list to ReportStatus().
			// It should only include NEGs in the new active zones current subnets.
			var activeNegs []*composite.NetworkEndpointGroup
			for _, subnetConfig := range currentSubnets {
				negName := subnetToNameMap[subnetConfig]
				negs := createNEGs(t, syncer, fakeCloud, negName, subnetConfig.SubnetPath, tc.newActiveZones)
				activeNegs = append(activeNegs, negs...)
			}

			// Inactive NEG refs should be added if there is any.
			err = syncer.statusHandler.ReportStatus(activeNegs, nil)
			if err != nil {
				t.Fatalf("Failed to report status: %v", err)
			}

			// gather negCR to validate the updates
			negCR, err := svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(testServiceNamespace).Get(context.Background(), testNegName, metav1.GetOptions{})
			if err != nil {
				t.Errorf("Failed to create test NEG CR: %s", err)
			}

			params := checkCRParams{
				negCR:                  negCR,
				previousLastSyncTime:   creationTS,
				activeZones:            tc.newActiveZones,
				inactiveZones:          tc.newInactiveZones,
				expectPopulatedNegRefs: true,
				expectSyncTimeUpdate:   false,
				subnetToNegName:        subnetToNameMap,
				previousSubnets:        originalSubnets,
				currentSubnets:         currentSubnets,
				previousZones:          previousZones,
			}

			checkNegCRWithParams(t, fakeCloud, params)
		})
	}
}

// Test transition from only having the default subnet to multiple subnets
func TestReportStatusTransitions(t *testing.T) {
	testNetwork := cloud.ResourcePath("network", &meta.Key{Name: "test-network"})
	testNegType := negtypes.VmIpPortEndpointType
	prevEnableMultiSubnetClusterPhase1 := flags.F.EnableMultiSubnetClusterPhase1
	prevNodeTopologyCRName := flags.F.NodeTopologyCRName
	defer func() {
		flags.F.EnableMultiSubnetClusterPhase1 = prevEnableMultiSubnetClusterPhase1
		flags.F.NodeTopologyCRName = prevNodeTopologyCRName
	}()
	flags.F.EnableMultiSubnetClusterPhase1 = true
	flags.F.NodeTopologyCRName = "default"

	originalZones := sets.NewString(negtypes.TestZone2, negtypes.TestZone3)
	allZones := sets.NewString(negtypes.TestZone3)

	defaultSubnetConfig := nodetopologyv1.SubnetConfig{Name: defaultTestSubnet, SubnetPath: fmt.Sprintf("projects/mock-project/regions/test-region/subnetworks/%s", defaultTestSubnet)}
	secondarySubnetConfig1 := nodetopologyv1.SubnetConfig{Name: secondaryTestSubnet1, SubnetPath: fmt.Sprintf("projects/mock-project/regions/test-region/subnetworks/%s", secondaryTestSubnet1)}

	fakeCloud := negtypes.NewFakeNetworkEndpointGroupCloud(defaultTestSubnetURL, testNetwork)
	nodeTopologyInformer := zonegetter.FakeNodeTopologyInformer()
	_, syncer, err := newTestTransactionSyncerWithTopologyInformer(fakeCloud, testNegType, "", nodeTopologyInformer)
	zonegetter.SetNodeTopologyHasSynced(syncer.topologyProvider.(*zonegetter.ZoneGetter), func() bool { return true })
	if err != nil {
		t.Fatalf("failed to initialize transaction syncer: %v", err)
	}
	svcNegClient := syncer.statusHandler.(*negstatushandler.TestSvcNegStatusHandler).SvcNEGClient()
	currentSubnets := []nodetopologyv1.SubnetConfig{defaultSubnetConfig, secondarySubnetConfig1}

	subnetToNameMap := generateNonDefaultSubnetNegNameMap(t, syncer, []nodetopologyv1.SubnetConfig{secondarySubnetConfig1})
	subnetToNameMap[defaultSubnetConfig] = testNegName

	// Add topology to relect new state (default + non default subnets)
	nodeTopologyInformer.GetIndexer().Add(&nodetopologyv1.NodeTopology{
		TypeMeta: metav1.TypeMeta{
			Kind:       "NodeTopology",
			APIVersion: "networking.gke.io/v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: flags.F.NodeTopologyCRName,
		},

		Status: nodetopologyv1.NodeTopologyStatus{
			Subnets: currentSubnets,
		},
	})

	// Initial refs are only default subnet but in the originalZones
	initialNegs := createNEGs(t, syncer, fakeCloud, testNegName, defaultTestSubnetURL, originalZones)
	refs := getNegObjectReferences(initialNegs, negv1beta1.ActiveState)
	var initialNegRefs []negv1beta1.NegObjectReference
	for _, ref := range refs {
		refCopy := ref.DeepCopy()

		// empty the subnetwork to represent refs generated before subnetworks were added to refs
		refCopy.SubnetURL = ""
		initialNegRefs = append(initialNegRefs, *refCopy)
	}

	var negs []*composite.NetworkEndpointGroup
	defaultNegs := createNEGs(t, syncer, fakeCloud, testNegName, defaultTestSubnetURL, allZones)
	negs = append(negs, defaultNegs...)

	// Create NEG CR.
	creationTS := metav1.Now()
	origCR := createNegCR(testNegName, creationTS, true, true, initialNegRefs)
	svcNeg, err := svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(testServiceNamespace).Create(context.Background(), origCR, metav1.CreateOptions{})
	if err != nil {
		t.Errorf("Failed to create test NEG CR: %s", err)
	}
	syncer.statusHandler.(*negstatushandler.TestSvcNegStatusHandler).SvcNEGLister().Add(svcNeg)

	// create new negs in the new subnet only in the current zones
	secondaryNegs := createNEGs(t, syncer, fakeCloud, subnetToNameMap[secondarySubnetConfig1], secondarySubnetConfig1.SubnetPath, allZones)
	negs = append(negs, secondaryNegs...)

	// Inactive NEG refs should be added if there is any.
	err = syncer.statusHandler.ReportStatus(negs, nil)
	if err != nil {
		t.Fatalf("Failed to report status: %v", err)
	}

	// gather negCR to validate the updates
	negCR, err := svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(testServiceNamespace).Get(context.Background(), testNegName, metav1.GetOptions{})
	if err != nil {
		t.Errorf("Failed to create test NEG CR: %s", err)
	}

	params := checkCRParams{
		negCR:                  negCR,
		previousLastSyncTime:   creationTS,
		activeZones:            allZones,
		inactiveZones:          sets.NewString(negtypes.TestZone2),
		expectPopulatedNegRefs: true,
		expectSyncTimeUpdate:   false,
		subnetToNegName:        subnetToNameMap,
		previousSubnets:        []nodetopologyv1.SubnetConfig{defaultSubnetConfig},
		currentSubnets:         currentSubnets,
		previousZones:          originalZones,
	}

	checkNegCRWithParams(t, fakeCloud, params)
}

// Test transition from only having the default subnet to multiple subnets
func TestSubnetChanges(t *testing.T) {
	testNetwork := cloud.ResourcePath("network", &meta.Key{Name: "test-network"})
	testNegType := negtypes.VmIpPortEndpointType
	prevEnableMultiSubnetClusterPhase1 := flags.F.EnableMultiSubnetClusterPhase1
	prevNodeTopologyCRName := flags.F.NodeTopologyCRName
	defer func() {
		flags.F.EnableMultiSubnetClusterPhase1 = prevEnableMultiSubnetClusterPhase1
		flags.F.NodeTopologyCRName = prevNodeTopologyCRName
	}()
	flags.F.EnableMultiSubnetClusterPhase1 = true
	flags.F.NodeTopologyCRName = "default"

	// to match the nodes populated into zoneGetter
	allZones := sets.NewString(negtypes.TestZone1, negtypes.TestZone2, negtypes.TestZone4)

	defaultSubnetConfig := nodetopologyv1.SubnetConfig{Name: defaultTestSubnet, SubnetPath: fmt.Sprintf("projects/mock-project/regions/test-region/subnetworks/%s", defaultTestSubnet)}
	secondarySubnetConfig1 := nodetopologyv1.SubnetConfig{Name: secondaryTestSubnet1, SubnetPath: fmt.Sprintf("projects/mock-project/regions/test-region/subnetworks/%s", secondaryTestSubnet1)}

	fakeCloud := negtypes.NewFakeNetworkEndpointGroupCloud(defaultTestSubnetURL, testNetwork)
	nodeTopologyInformer := zonegetter.FakeNodeTopologyInformer()
	_, ts, err := newTestTransactionSyncerWithTopologyInformer(fakeCloud, testNegType, "", nodeTopologyInformer)
	if err != nil {
		t.Fatalf("failed to initialize transaction syncer: %v", err)
	}

	// mark syncer as started without starting the syncer routine
	(ts.syncer.(*syncer)).stopped = false
	ts.needInit = false
	zonegetter.SetNodeTopologyHasSynced(ts.topologyProvider.(*zonegetter.ZoneGetter), func() bool { return true })

	svcNegClient := ts.statusHandler.(*negstatushandler.TestSvcNegStatusHandler).SvcNEGClient()
	currentSubnets := []nodetopologyv1.SubnetConfig{defaultSubnetConfig}

	subnetToNameMap := make(map[nodetopologyv1.SubnetConfig]string)
	subnetToNameMap[defaultSubnetConfig] = testNegName

	// Add topology to relect new state (default + non default subnets)
	nodeTopologyInformer.GetIndexer().Add(&nodetopologyv1.NodeTopology{
		TypeMeta: metav1.TypeMeta{
			Kind:       "NodeTopology",
			APIVersion: "networking.gke.io/v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: flags.F.NodeTopologyCRName,
		},

		Status: nodetopologyv1.NodeTopologyStatus{
			Subnets: currentSubnets,
		},
	})

	negs := createNEGs(t, ts, fakeCloud, testNegName, defaultTestSubnetURL, allZones)
	// create negs in the removed subnet in the current zones
	secondaryNegs := createNEGs(t, ts, fakeCloud, subnetToNameMap[secondarySubnetConfig1], secondarySubnetConfig1.SubnetPath, allZones)
	negs = append(negs, secondaryNegs...)

	allRefs := getNegObjectReferences(negs, negv1beta1.ActiveState)

	// Create NEG CR.
	creationTS := metav1.Date(2020, time.July, 23, 0, 0, 0, 0, time.UTC)
	origCR := createNegCR(testNegName, creationTS, true, true, allRefs)
	svcNeg, err := svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(testServiceNamespace).Create(context.Background(), origCR, metav1.CreateOptions{})
	if err != nil {
		t.Errorf("Failed to create test NEG CR: %s", err)
	}
	ts.statusHandler.(*negstatushandler.TestSvcNegStatusHandler).SvcNEGLister().Add(svcNeg)

	// Inactive NEG refs should be added if there is any.
	ts.sync()

	// gather negCR to validate the updates
	negCR, err := svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(testServiceNamespace).Get(context.Background(), testNegName, metav1.GetOptions{})
	if err != nil {
		t.Errorf("Failed to create test NEG CR: %s", err)
	}

	params := checkCRParams{
		negCR:                  negCR,
		previousLastSyncTime:   creationTS,
		activeZones:            allZones,
		expectPopulatedNegRefs: true,
		expectSyncTimeUpdate:   true,
		subnetToNegName:        subnetToNameMap,
		previousSubnets:        []nodetopologyv1.SubnetConfig{defaultSubnetConfig, secondarySubnetConfig1},
		currentSubnets:         currentSubnets,
		previousZones:          allZones,
	}

	checkNegCRWithParams(t, fakeCloud, params)
}

func generateNonDefaultSubnetNegNameMap(t *testing.T, ts *transactionSyncer, subnetConfigs []nodetopologyv1.SubnetConfig) map[nodetopologyv1.SubnetConfig]string {
	t.Helper()
	negNameSubnetMap := make(map[nodetopologyv1.SubnetConfig]string)

	for _, subnet := range subnetConfigs {

		negName, err := ts.getNonDefaultSubnetNEGName(subnet.Name)
		if err != nil {
			t.Fatalf("failed to generate non default subnet name: %v", err)
		}
		negNameSubnetMap[subnet] = negName
	}
	return negNameSubnetMap
}

// createNEGs creates NEG in the specified zones and creates relevant NegRefs with the provided Neg state
func createNEGs(t *testing.T, ts *transactionSyncer, cloud negtypes.NetworkEndpointGroupCloud, negName, subnetURL string, zones sets.String) []*composite.NetworkEndpointGroup {
	t.Helper()

	var negs []*composite.NetworkEndpointGroup

	for zone := range zones {
		err := cloud.CreateNetworkEndpointGroup(&composite.NetworkEndpointGroup{
			Version:             ts.NegSyncerKey.GetAPIVersion(),
			Name:                negName,
			NetworkEndpointType: string(ts.NegSyncerKey.NegType),
			Network:             cloud.NetworkURL(),
			Subnetwork:          subnetURL,
			Zone:                zone,
		}, zone, klog.TODO())
		if err != nil {
			t.Fatalf("Failed to create NEG %s in zone %s: %v", negName, zone, err)
		}
		neg, err := cloud.GetNetworkEndpointGroup(negName, zone, meta.VersionGA, klog.TODO())
		if err != nil {
			t.Fatalf("Failed to get NEG %s in zone %s: %v", negName, zone, err)
		}
		negs = append(negs, neg)
	}
	return negs
}

func TestUpdateStatus(t *testing.T) {
	testNetwork := cloud.ResourcePath("network", &meta.Key{Name: "test-network"})
	testNegType := negtypes.VmIpPortEndpointType
	testNegRefs := []negv1beta1.NegObjectReference{
		{
			Id:                  "0",
			SelfLink:            "self-link-0",
			NetworkEndpointType: "neg-type-0",
		},
		{
			Id:                  "1",
			SelfLink:            "self-link-1",
			NetworkEndpointType: "neg-type-1",
		},
	}

	testCases := []struct {
		desc               string
		populateConditions map[string]bool
		negRefs            []negv1beta1.NegObjectReference
		expectedNeedInit   bool
	}{
		{desc: "conditions don't exist, neg refs don't exist",
			populateConditions: map[string]bool{
				negv1beta1.Initialized: false,
				negv1beta1.Synced:      false,
			},
			expectedNeedInit: true,
		},
		{desc: "both conditions exist, neg refs exist",
			populateConditions: map[string]bool{
				negv1beta1.Initialized: true,
				negv1beta1.Synced:      true,
			},
			negRefs:          testNegRefs,
			expectedNeedInit: false,
		},
		{desc: "both conditions exist, neg refs don't exist",
			populateConditions: map[string]bool{
				negv1beta1.Initialized: true,
				negv1beta1.Synced:      true,
			},
			expectedNeedInit: true,
		},
		{desc: "initialized exists, neg refs exist",
			populateConditions: map[string]bool{
				negv1beta1.Initialized: true,
				negv1beta1.Synced:      false,
			},
			negRefs:          testNegRefs,
			expectedNeedInit: false,
		},
		{desc: "synced exists, neg refs exist",
			populateConditions: map[string]bool{
				negv1beta1.Initialized: false,
				negv1beta1.Synced:      true,
			},
			negRefs:          testNegRefs,
			expectedNeedInit: true,
		},
		{desc: "conditions don't exist, negRefs exist",
			populateConditions: map[string]bool{
				negv1beta1.Initialized: false,
				negv1beta1.Synced:      false,
			},
			negRefs:          testNegRefs,
			expectedNeedInit: true,
		},
	}
	for _, syncErr := range []error{nil, fmt.Errorf("error")} {
		for _, tc := range testCases {
			t.Run(tc.desc, func(t *testing.T) {
				fakeCloud := negtypes.NewFakeNetworkEndpointGroupCloud(defaultTestSubnetURL, testNetwork)
				_, syncer, err := newTestTransactionSyncer(fakeCloud, testNegType, "")
				if err != nil {
					t.Fatalf("failed to initialize transaction syncer: %v", err)
				}
				svcNegClient := syncer.statusHandler.(*negstatushandler.TestSvcNegStatusHandler).SvcNEGClient()
				syncer.needInit = false
				if len(tc.negRefs) == 0 {
					err := fakeCloud.CreateNetworkEndpointGroup(&composite.NetworkEndpointGroup{
						Version:             syncer.NegSyncerKey.GetAPIVersion(),
						Name:                testNegName,
						NetworkEndpointType: string(syncer.NegSyncerKey.NegType),
						Network:             fakeCloud.NetworkURL(),
						Subnetwork:          fakeCloud.SubnetworkURL(),
						Description:         "",
					}, testZone1, klog.TODO())
					if err != nil {
						t.Errorf("failed to create test NEG: %s", err)
					}

					_, err = fakeCloud.GetNetworkEndpointGroup(testNegName, testZone1, syncer.NegSyncerKey.GetAPIVersion(), klog.TODO())
					if err != nil {
						t.Errorf("failed to get neg from cloud: %s ", err)
					}
				}

				// Since timestamp gets truncated to the second, there is a chance that the timestamps will be the same as LastTransitionTime or LastSyncTime so use creation TS from an earlier date
				creationTS := metav1.Date(2020, time.July, 23, 0, 0, 0, 0, time.UTC)
				origCR := createNegCR(testNegName, creationTS, tc.populateConditions[negv1beta1.Initialized], tc.populateConditions[negv1beta1.Synced], tc.negRefs)
				origCR, err = svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(testServiceNamespace).Create(context.Background(), origCR, metav1.CreateOptions{})
				if err != nil {
					t.Errorf("Failed to create test NEG CR: %s", err)
				}
				syncer.statusHandler.(*negstatushandler.TestSvcNegStatusHandler).SvcNEGLister().Add(origCR)

				// Call ReportSyncStatus
				needInit, reportErr := syncer.statusHandler.ReportSyncStatus(syncErr)
				if reportErr != nil {
					t.Fatalf("Failed to report sync status: %v", reportErr)
				}

				negCR, err := svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(testServiceNamespace).Get(context.Background(), testNegName, metav1.GetOptions{})
				if err != nil {
					t.Errorf("Failed to create test NEG CR: %s", err)
				}

				if syncErr != nil {
					checkCondition(t, negCR.Status.Conditions, negv1beta1.Synced, creationTS, corev1.ConditionFalse, true)
				} else if tc.populateConditions[negv1beta1.Synced] {
					checkCondition(t, negCR.Status.Conditions, negv1beta1.Synced, creationTS, corev1.ConditionTrue, false)
				} else {
					checkCondition(t, negCR.Status.Conditions, negv1beta1.Synced, creationTS, corev1.ConditionTrue, true)
				}

				if needInit != tc.expectedNeedInit {
					t.Errorf("expected needInit to be %t, but was %t", tc.expectedNeedInit, needInit)
				}

				if !creationTS.Before(&negCR.Status.LastSyncTime) {
					t.Errorf("neg cr should have an updated LastSyncTime")
				}
			})
		}
	}
}

func TestIsTopologyChange(t *testing.T) {
	testNetwork := cloud.ResourcePath("network", &meta.Key{Name: "test-network"})
	testSubnetwork := defaultTestSubnetURL
	testNegType := negtypes.VmIpPortEndpointType

	testCases := []struct {
		desc                         string
		initialTopology              shared.ZonesPerSubnetMap
		finalTopology                shared.ZonesPerSubnetMap
		enableMSC                    bool
		emptySubnetURL               bool
		addNodeWithInvalidProviderID bool
		addNodeWithNoProviderID      bool
		expectedResult               bool
	}{
		{
			desc: "zone was added",
			initialTopology: shared.ZonesPerSubnetMap{
				defaultTestSubnet: sets.New("zone1", "zone2"),
			},
			finalTopology: shared.ZonesPerSubnetMap{
				defaultTestSubnet: sets.New("zone1", "zone2", "zone3"),
			},
			enableMSC:      true,
			expectedResult: true,
		},
		{
			desc: "zone was deleted",
			initialTopology: shared.ZonesPerSubnetMap{
				defaultTestSubnet: sets.New("zone1", "zone2"),
			},
			finalTopology: shared.ZonesPerSubnetMap{
				defaultTestSubnet: sets.New("zone2"),
			},
			enableMSC:      true,
			expectedResult: true,
		},
		{
			desc: "node with invalid providerID was added",
			initialTopology: shared.ZonesPerSubnetMap{
				defaultTestSubnet: sets.New("zone1", "zone2"),
			},
			finalTopology: shared.ZonesPerSubnetMap{
				defaultTestSubnet: sets.New("zone1", "zone2"),
			},
			enableMSC:                    true,
			addNodeWithInvalidProviderID: true,
			expectedResult:               false,
		},
		{
			desc: "node with no providerID was added",
			initialTopology: shared.ZonesPerSubnetMap{
				defaultTestSubnet: sets.New("zone1", "zone2"),
			},
			finalTopology: shared.ZonesPerSubnetMap{
				defaultTestSubnet: sets.New("zone1", "zone2"),
			},
			enableMSC:               true,
			addNodeWithNoProviderID: true,
			expectedResult:          false,
		},
		{
			desc: "node with no providerID was added and normal nodes added",
			initialTopology: shared.ZonesPerSubnetMap{
				defaultTestSubnet: sets.New("zone1", "zone2"),
			},
			finalTopology: shared.ZonesPerSubnetMap{
				defaultTestSubnet: sets.New("zone1", "zone2", "zone3"),
			},
			enableMSC:               true,
			addNodeWithNoProviderID: true,
			expectedResult:          true,
		},
		{
			desc: "no zone change occurred",
			initialTopology: shared.ZonesPerSubnetMap{
				defaultTestSubnet: sets.New("zone1", "zone2"),
			},
			finalTopology: shared.ZonesPerSubnetMap{
				defaultTestSubnet: sets.New("zone1", "zone2"),
			},
			enableMSC:      true,
			expectedResult: false,
		},
		{
			desc: "subnet was added",
			initialTopology: shared.ZonesPerSubnetMap{
				defaultTestSubnet: sets.New("zone1"),
			},
			finalTopology: shared.ZonesPerSubnetMap{
				defaultTestSubnet:    sets.New("zone1"),
				secondaryTestSubnet1: sets.New("zone1"),
			},
			enableMSC:      true,
			expectedResult: true,
		},
		{
			desc: "subnet was deleted",
			initialTopology: shared.ZonesPerSubnetMap{
				defaultTestSubnet:    sets.New("zone1"),
				secondaryTestSubnet1: sets.New("zone1"),
			},
			finalTopology: shared.ZonesPerSubnetMap{
				defaultTestSubnet: sets.New("zone1"),
			},
			enableMSC:      true,
			expectedResult: true,
		},
		{
			desc: "no subnet change occurred",
			initialTopology: shared.ZonesPerSubnetMap{
				defaultTestSubnet:    sets.New("zone1"),
				secondaryTestSubnet1: sets.New("zone1"),
			},
			finalTopology: shared.ZonesPerSubnetMap{
				defaultTestSubnet:    sets.New("zone1"),
				secondaryTestSubnet1: sets.New("zone1"),
			},
			enableMSC:      true,
			expectedResult: false,
		},
		{
			desc: "no subnet change occurred, origRefs have empty URLs",
			initialTopology: shared.ZonesPerSubnetMap{
				defaultTestSubnet: sets.New("zone1"),
			},
			finalTopology: shared.ZonesPerSubnetMap{
				defaultTestSubnet: sets.New("zone1"),
			},
			enableMSC:      true,
			emptySubnetURL: true,
			expectedResult: false,
		},
		{
			desc: "subnet was added and MSC is disabled",
			initialTopology: shared.ZonesPerSubnetMap{
				defaultTestSubnet: sets.New("zone1"),
			},
			finalTopology: shared.ZonesPerSubnetMap{
				defaultTestSubnet:    sets.New("zone1"),
				secondaryTestSubnet1: sets.New("zone1"),
			},
			enableMSC:      false,
			expectedResult: false,
		},
		{
			desc: "subnet was deleted and MSC is disabled",
			initialTopology: shared.ZonesPerSubnetMap{
				defaultTestSubnet:    sets.New("zone1"),
				secondaryTestSubnet1: sets.New("zone1"),
			},
			finalTopology: shared.ZonesPerSubnetMap{
				defaultTestSubnet: sets.New("zone1"),
			},
			enableMSC:      false,
			expectedResult: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			// Save old flags to reset at end of test
			prevNodeTopologyCRName := flags.F.NodeTopologyCRName
			prevEnableMultiSubnetClusterPhase1 := flags.F.EnableMultiSubnetClusterPhase1
			defer func() {
				flags.F.NodeTopologyCRName = prevNodeTopologyCRName
				flags.F.EnableMultiSubnetClusterPhase1 = prevEnableMultiSubnetClusterPhase1
			}()
			flags.F.NodeTopologyCRName = "default"
			flags.F.EnableMultiSubnetClusterPhase1 = tc.enableMSC

			nodeTopologyInformer := zonegetter.FakeNodeTopologyInformer()
			initialZg, _ := createZoneGetterFromTopology(t, tc.initialTopology, nodeTopologyInformer, !tc.enableMSC)

			fakeCloud := negtypes.NewFakeNetworkEndpointGroupCloud(testSubnetwork, testNetwork)
			_, syncer, err := newTestTransactionSyncerWithTopologyInformer(fakeCloud, testNegType, "", nodeTopologyInformer)
			if err != nil {
				t.Fatalf("failed to initialize transaction syncer: %v", err)
			}
			syncer.topologyProvider = initialZg
			zonegetter.SetNodeTopologyHasSynced(initialZg, func() bool { return true })

			// Temporarily enable MSC to generate refs with SubnetURL for initial CR
			flags.F.EnableMultiSubnetClusterPhase1 = true
			var allRefs []negv1beta1.NegObjectReference
			for subnet, zones := range tc.initialTopology {
				negName := testNegName
				if subnet != defaultTestSubnet {
					negName, err = syncer.getNonDefaultSubnetNEGName(subnet)
					if err != nil {
						t.Fatalf("failed to get non-default subnet NEG name: %v", err)
					}
				}
				negs := createNEGs(t, syncer, fakeCloud, negName, fmt.Sprintf("projects/mock-project/regions/test-region/subnetworks/%s", subnet), sets.String(zones))
				refs := getNegObjectReferences(negs, negv1beta1.ActiveState)
				if tc.emptySubnetURL {
					for i := range refs {
						refs[i].SubnetURL = ""
					}
				}
				allRefs = append(allRefs, refs...)
			}
			flags.F.EnableMultiSubnetClusterPhase1 = tc.enableMSC

			negCR := createNegCR(syncer.NegName, metav1.Now(), true, true, allRefs)
			if err = syncer.statusHandler.(*negstatushandler.TestSvcNegStatusHandler).SvcNEGLister().Add(negCR); err != nil {
				t.Errorf("failed to add neg to store:%s", err)
			}

			finalZg, _ := createZoneGetterFromTopology(t, tc.finalTopology, nodeTopologyInformer, !tc.enableMSC)
			syncer.topologyProvider = finalZg
			zonegetter.SetNodeTopologyHasSynced(finalZg, func() bool { return true })

			if tc.addNodeWithInvalidProviderID {
				if err := zonegetter.AddFakeNode(finalZg, &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node-with-invalid-providerID",
					},
					Spec: corev1.NodeSpec{
						ProviderID: "gce://foo-project/instance",
					},
					Status: corev1.NodeStatus{
						Conditions: []corev1.NodeCondition{
							{
								Type:   corev1.NodeReady,
								Status: corev1.ConditionTrue,
							},
						},
					},
				}); err != nil {
					t.Errorf("failed to add node with invalid providerID:%s", err)
				}
			}
			if tc.addNodeWithNoProviderID {
				if err := zonegetter.AddFakeNode(finalZg, &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node-without-providerID",
					},
					Status: corev1.NodeStatus{
						Conditions: []corev1.NodeCondition{
							{
								Type:   corev1.NodeReady,
								Status: corev1.ConditionTrue,
							},
						},
					},
				}); err != nil {
					t.Errorf("failed to add node with no providerID:%s", err)
				}
			}

			var finalSubnets []nodetopologyv1.SubnetConfig
			for subnet := range tc.finalTopology {
				finalSubnets = append(finalSubnets, nodetopologyv1.SubnetConfig{
					Name:       subnet,
					SubnetPath: fmt.Sprintf("projects/mock-project/regions/test-region/subnetworks/%s", subnet),
				})
			}
			nodeTopologyInformer.GetIndexer().Add(&nodetopologyv1.NodeTopology{
				TypeMeta: metav1.TypeMeta{
					Kind:       "NodeTopology",
					APIVersion: "networking.gke.io/v1",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name: flags.F.NodeTopologyCRName,
				},
				Status: nodetopologyv1.NodeTopologyStatus{
					Subnets: finalSubnets,
				},
			})

			isTopologyChange := syncer.isTopologyChange()
			if isTopologyChange != tc.expectedResult {
				t.Errorf("isTopologyChange() returned %t, wanted %t", isTopologyChange, tc.expectedResult)
			}
		})
	}
}

func createZoneGetterFromTopology(t *testing.T, topology shared.ZonesPerSubnetMap, nodeTopologyInformer cache.SharedIndexInformer, onlyIncludeDefaultSubnetNodes bool) (*zonegetter.ZoneGetter, cache.Indexer) {
	t.Helper()
	nodeInformer := zonegetter.FakeNodeInformer()
	zg, err := zonegetter.NewFakeZoneGetter(nodeInformer, nodeTopologyInformer, defaultTestSubnetURL, onlyIncludeDefaultSubnetNodes)
	if err != nil {
		t.Fatalf("failed to initialize zone getter: %v", err)
	}
	nodeIndexer := nodeInformer.GetIndexer()
	populateNodesFromTopology(t, nodeIndexer, zg, topology)
	return zg, nodeIndexer
}

func populateNodesFromTopology(t *testing.T, nodeIndexer cache.Indexer, zg *zonegetter.ZoneGetter, topology shared.ZonesPerSubnetMap) {
	t.Helper()
	for subnet, zones := range topology {
		for zone := range zones {
			nodeName := fmt.Sprintf("node-%s-%s", zone, subnet)
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: nodeName,
					Labels: map[string]string{
						utils.LabelNodeSubnet: subnet,
					},
				},
				Spec: corev1.NodeSpec{
					ProviderID: fmt.Sprintf("gce://foo-project/%s/%s", zone, nodeName),
					PodCIDR:    "10.100.99.0/24",
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:   corev1.NodeReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			}
			if err := nodeIndexer.Add(node); err != nil {
				t.Fatalf("Failed to add node to indexer: %v", err)
			}
			if err := zonegetter.AddFakeNode(zg, node); err != nil {
				t.Fatalf("Failed to add node to zone getter: %v", err)
			}
		}
	}
}

func TestIsTopologyChangeZeroCandidateNodes(t *testing.T) {
	prevFlag := flags.F.EnableMultiSubnetClusterPhase1
	defer func() { flags.F.EnableMultiSubnetClusterPhase1 = prevFlag }()
	flags.F.EnableMultiSubnetClusterPhase1 = true

	testNetwork := cloud.ResourcePath("network", &meta.Key{Name: "test-network"})
	testSubnetwork := defaultTestSubnetURL
	fakeCloud := negtypes.NewFakeNetworkEndpointGroupCloud(testSubnetwork, testNetwork)
	testNegType := negtypes.VmIpPortEndpointType

	nodeTopologyInformer := zonegetter.FakeNodeTopologyInformer()
	_, syncer, err := newTestTransactionSyncerWithTopologyInformer(fakeCloud, testNegType, "", nodeTopologyInformer)
	if err != nil {
		t.Fatalf("failed to initialize transaction syncer: %v", err)
	}
	zg := syncer.topologyProvider.(*zonegetter.ZoneGetter)
	zonegetter.SetNodeTopologyHasSynced(zg, func() bool { return true })

	// Define subnets: default and secondary
	defaultSubnetName := defaultTestSubnet
	secondarySubnetName := "secondary-subnet"
	secondarySubnetURL := "projects/mock-project/regions/test-region/subnetworks/secondary-subnet"

	nodeTopologyCR := &nodetopologyv1.NodeTopology{
		ObjectMeta: metav1.ObjectMeta{
			Name: flags.F.NodeTopologyCRName,
		},
		Status: nodetopologyv1.NodeTopologyStatus{
			Subnets: []nodetopologyv1.SubnetConfig{
				{Name: defaultSubnetName, SubnetPath: defaultTestSubnetURL},
				{Name: secondarySubnetName, SubnetPath: secondarySubnetURL},
			},
		},
	}
	if err := zonegetter.AddNodeTopologyCR(zg, nodeTopologyCR); err != nil {
		t.Fatalf("failed to add node topology CR: %v", err)
	}

	// Delete all default nodes to ensure 0 candidate nodes.
	for _, zone := range []string{"zone1", "zone2", "zone3", "zone4"} {
		zonegetter.DeleteFakeNodesInZone(t, zone, zg)
	}

	// isTopologyChange should return false because expectedSubnetZones is empty and no NEGs exist.
	isTopologyChange := syncer.isTopologyChange()
	if isTopologyChange {
		t.Errorf("isTopologyChange() returned %t, wanted false (zero candidate nodes should not trigger change if no NEGs exist)", isTopologyChange)
	}
}

func TestUnknownNodes(t *testing.T) {
	nodeInformer := zonegetter.FakeNodeInformer()
	zonegetter.PopulateFakeNodeInformer(nodeInformer, false)
	zoneGetter, err := zonegetter.NewFakeZoneGetter(nodeInformer, zonegetter.FakeNodeTopologyInformer(), defaultTestSubnetURL, false)
	if err != nil {
		t.Fatalf("failed to initialize zone getter: %v", err)
	}
	testNetwork := cloud.ResourcePath("network", &meta.Key{Name: "test-network"})
	testSubnetwork := defaultTestSubnetURL
	fakeCloud := negtypes.NewFakeNetworkEndpointGroupCloud(testSubnetwork, testNetwork)

	testIP1 := "10.100.1.1"
	testIP2 := "10.100.1.2"
	testIP3 := "10.100.2.1"
	testPort := int64(80)

	testEndpointSlices := getDefaultEndpointSlices()
	testEndpointSlices[0].Endpoints[0].NodeName = ptr.To("unknown-node")
	testEndpointMap := map[negtypes.NEGLocation]*composite.NetworkEndpoint{
		{Zone: negtypes.TestZone1, Subnet: defaultTestSubnet}: {
			Instance:  negtypes.TestInstance1,
			IpAddress: testIP1,
			Port:      testPort,
		},

		{Zone: negtypes.TestZone2, Subnet: defaultTestSubnet}: {
			Instance:  negtypes.TestInstance3,
			IpAddress: testIP2,
			Port:      testPort,
		},

		{Zone: negtypes.TestZone4, Subnet: defaultTestSubnet}: {
			Instance:  negtypes.TestUpgradeInstance1,
			IpAddress: testIP3,
			Port:      testPort,
		},
	}

	// Create initial NetworkEndpointGroups in cloud
	var objRefs []negv1beta1.NegObjectReference
	for negLocation, endpoint := range testEndpointMap {
		fakeCloud.CreateNetworkEndpointGroup(&composite.NetworkEndpointGroup{Name: testNegName, Version: meta.VersionGA}, negLocation.Zone, klog.TODO())
		fakeCloud.AttachNetworkEndpoints(testNegName, negLocation.Zone, []*composite.NetworkEndpoint{endpoint}, meta.VersionGA, klog.TODO())
		neg, err := fakeCloud.GetNetworkEndpointGroup(testNegName, negLocation.Zone, meta.VersionGA, klog.TODO())
		if err != nil {
			t.Fatalf("failed to get neg from fake cloud: %s", err)
		}

		objRefs = append(objRefs, negv1beta1.NegObjectReference{SelfLink: neg.SelfLink, SubnetURL: defaultTestSubnetURL})
	}
	neg := &negv1beta1.ServiceNetworkEndpointGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testNegName,
			Namespace: testServiceNamespace,
		},
		Status: negv1beta1.ServiceNetworkEndpointGroupStatus{
			NetworkEndpointGroups: objRefs,
		},
	}

	_, s, err := newTestTransactionSyncer(fakeCloud, negtypes.VmIpPortEndpointType, "")
	if err != nil {
		t.Fatalf("failed to initialize transaction syncer: %v", err)
	}
	s.needInit = false

	for _, eps := range testEndpointSlices {
		s.endpointSliceLister.Add(eps)
	}
	s.statusHandler.(*negstatushandler.TestSvcNegStatusHandler).SvcNEGLister().Add(neg)
	// mark syncer as started without starting the syncer routine
	(s.syncer.(*syncer)).stopped = false

	err = s.syncInternal()
	if err == nil {
		t.Errorf("syncInternal returned nil, expected an error")
	}

	// Check that unknown zone did not cause endpoints to be removed
	ensuredZones, err := s.statusHandler.SubnetToZonesMap()
	if err != nil {
		t.Fatalf("failed to get subnet to zones map: %v", err)
	}
	out, _, _, err := retrieveExistingZoneNetworkEndpointMap(map[string]string{defaultTestSubnet: testNegName}, zoneGetter, ensuredZones, fakeCloud, meta.VersionGA, false, s.networkInfo, klog.TODO(), s.negMetrics, false, true)
	if err != nil {
		t.Errorf("errored retrieving existing network endpoints")
	}

	expectedEndpoints := map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
		{Zone: negtypes.TestZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(
			negtypes.NetworkEndpoint{IP: testIP1, Node: negtypes.TestInstance1, Port: strconv.Itoa(int(testPort))},
		),
		{Zone: negtypes.TestZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(
			negtypes.NetworkEndpoint{IP: testIP2, Node: negtypes.TestInstance3, Port: strconv.Itoa(int(testPort))},
		),
		{Zone: negtypes.TestZone4, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(
			negtypes.NetworkEndpoint{IP: testIP3, Node: negtypes.TestUpgradeInstance1, Port: strconv.Itoa(int(testPort))},
		),
	}

	if !reflect.DeepEqual(expectedEndpoints, out) {
		t.Errorf("endpoints were modified after syncInternal:\ngot %+v,\n expected %+v", out, expectedEndpoints)
	}
}

// TestEnableDegradedMode verifies if DegradedMode has been correctly enabled for L7 endpoint calculator
func TestEnableDegradedMode(t *testing.T) {
	nodeInformer := zonegetter.FakeNodeInformer()
	zonegetter.PopulateFakeNodeInformer(nodeInformer, false)
	zoneGetter, err := zonegetter.NewFakeZoneGetter(nodeInformer, zonegetter.FakeNodeTopologyInformer(), test.DefaultTestSubnetURL, false)
	if err != nil {
		t.Fatalf("failed to initialize zone getter: %v", err)
	}
	fakeGCE := gce.NewFakeGCECloud(test.DefaultTestClusterValues())
	negtypes.MockNetworkEndpointAPIs(fakeGCE)
	fakeCloud := negtypes.NewAdapter(fakeGCE, negtypes.NewTestContext().NegMetrics)
	mockGCE := fakeGCE.Compute().(*cloud.MockGCE)
	ipOutOfRange := "1.1.1.1"
	mockGCE.MockNetworkEndpointGroups.AttachNetworkEndpointsHook = func(ctx context.Context, key *meta.Key, obj *compute.NetworkEndpointGroupsAttachEndpointsRequest, m *cloud.MockNetworkEndpointGroups, options ...cloud.Option) error {
		for _, newEP := range obj.NetworkEndpoints {
			if newEP.IpAddress == ipOutOfRange {
				return &googleapi.Error{
					Code:    http.StatusBadRequest,
					Message: fmt.Sprintf("Specified IP address %v doesn't belong to the (sub)network or the instance", newEP.IpAddress),
				}
			}
		}
		return negtypes.MockAttachNetworkEndpointsHook(ctx, key, obj, m)
	}

	testIP1 := "10.100.1.1"
	testIP2 := "10.100.1.2"
	testIP3 := "10.100.2.1"
	testPort := int64(80)

	// only include matching port endpoints so we won't encounter error when validatingEndpoints
	nodeMissingEndpointSlices := getDefaultEndpointSlices()[:1]
	nodeMissingEndpointSlices[0].Endpoints[0].NodeName = nil
	ipOutOfCIDREndpointSlices := getDefaultEndpointSlices()[:1]
	ipOutOfCIDREndpointSlices[0].Endpoints[3].Addresses = []string{ipOutOfRange}
	validEndpointSlice := getDefaultEndpointSlices()[:1]
	testEndpointMap := map[string]*composite.NetworkEndpoint{
		negtypes.TestZone1: {
			Instance:  negtypes.TestInstance1,
			IpAddress: testIP1,
			Port:      testPort,
		},
		negtypes.TestZone2: {
			Instance:  negtypes.TestInstance3,
			IpAddress: testIP2,
			Port:      testPort,
		},
		negtypes.TestZone4: {
			Instance:  negtypes.TestUpgradeInstance1,
			IpAddress: testIP3,
			Port:      testPort,
		},
	}

	initialEndpoints := map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
		{Zone: negtypes.TestZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(
			networkEndpointFromEncodedEndpoint("10.100.1.1||instance1||80"),
		),
		{Zone: negtypes.TestZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(
			networkEndpointFromEncodedEndpoint("10.100.1.2||instance3||80"),
		),
		{Zone: negtypes.TestZone4, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(
			networkEndpointFromEncodedEndpoint("10.100.2.1||upgrade-instance1||80"),
		),
	}

	updateSucceedEndpoints := map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
		{Zone: negtypes.TestZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(
			networkEndpointFromEncodedEndpoint("10.100.1.1||instance1||80"),
			networkEndpointFromEncodedEndpoint("10.100.1.2||instance1||80"),
			networkEndpointFromEncodedEndpoint("10.100.2.1||instance2||80"),
			networkEndpointFromEncodedEndpoint("10.100.1.3||instance1||80"),
			networkEndpointFromEncodedEndpoint("10.100.1.4||instance1||80")),
		{Zone: negtypes.TestZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(
			networkEndpointFromEncodedEndpoint("10.100.3.1||instance3||80")),
		{Zone: negtypes.TestZone4, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(),
	}

	updateFailedEndpoints := map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
		{Zone: negtypes.TestZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(
			networkEndpointFromEncodedEndpoint("10.100.1.1||instance1||80"),
			networkEndpointFromEncodedEndpoint("10.100.1.2||instance1||80"),
			networkEndpointFromEncodedEndpoint("10.100.2.1||instance2||80"),
			networkEndpointFromEncodedEndpoint("10.100.1.3||instance1||80"),
			networkEndpointFromEncodedEndpoint("10.100.1.4||instance1||80")),
		{Zone: negtypes.TestZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(),
		{Zone: negtypes.TestZone4, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(),
	}

	testCases := []struct {
		desc                 string
		modify               func(ts *transactionSyncer)
		negName              string // to distinguish endpoints in differnt NEGs
		testEndpointSlices   []*discovery.EndpointSlice
		expectedEndpoints    map[negtypes.NEGLocation]negtypes.NetworkEndpointSet
		expectedInErrorState bool
		expectErr            error
	}{
		{
			desc: "enable degraded mode, not error state, include invalid endpoints that would trigger error state before API calls",
			modify: func(ts *transactionSyncer) {
				ts.enableDegradedMode = true
				ts.resetErrorState()
			},
			negName:              "neg-1",
			testEndpointSlices:   nodeMissingEndpointSlices,
			expectedEndpoints:    initialEndpoints,
			expectedInErrorState: true,
			expectErr:            negtypes.ErrEPNodeMissing,
		},
		{
			desc: "enable degraded mode, in error state, include invalid endpoints that would trigger error state before API calls",
			modify: func(ts *transactionSyncer) {
				ts.enableDegradedMode = true
				ts.setErrorState()
			},
			negName:              "neg-2",
			testEndpointSlices:   nodeMissingEndpointSlices,
			expectedEndpoints:    updateSucceedEndpoints,
			expectedInErrorState: true,
			expectErr:            nil,
		},
		{
			desc: "enable degraded mode, not error state, no invalid endpoints",
			modify: func(ts *transactionSyncer) {
				ts.enableDegradedMode = true
				ts.resetErrorState()
			},
			negName:              "neg-3",
			testEndpointSlices:   validEndpointSlice,
			expectedEndpoints:    updateSucceedEndpoints,
			expectedInErrorState: false,
			expectErr:            nil,
		},
		{
			desc: "enable degraded mode, in error state, no invalid endpoints",
			modify: func(ts *transactionSyncer) {
				ts.enableDegradedMode = true
				ts.setErrorState()
			},
			negName:              "neg-4",
			testEndpointSlices:   validEndpointSlice,
			expectedEndpoints:    updateSucceedEndpoints,
			expectedInErrorState: false, // we should reset error state
			expectErr:            nil,
		},
		{
			desc: "disable degraded mode, not error state, include invalid endpoints that would trigger error state before API calls",
			modify: func(ts *transactionSyncer) {
				ts.enableDegradedMode = false
				ts.resetErrorState()
			},
			negName:              "neg-5",
			testEndpointSlices:   nodeMissingEndpointSlices,
			expectedEndpoints:    initialEndpoints,
			expectedInErrorState: true,
			expectErr:            negtypes.ErrEPNodeMissing,
		},
		{
			desc: "disable degraded mode, and in error state, include invalid endpoints that would trigger error state before API calls",
			modify: func(ts *transactionSyncer) {
				ts.enableDegradedMode = false
				ts.setErrorState()
			},
			negName:              "neg-6",
			testEndpointSlices:   nodeMissingEndpointSlices,
			expectedEndpoints:    initialEndpoints,
			expectedInErrorState: true,
			expectErr:            negtypes.ErrEPNodeMissing,
		},
		{
			desc: "disable degraded mode, and not error state, no invalid endpoints",
			modify: func(ts *transactionSyncer) {
				ts.enableDegradedMode = false
				ts.resetErrorState()
			},
			negName:              "neg-7",
			testEndpointSlices:   validEndpointSlice,
			expectedEndpoints:    updateSucceedEndpoints,
			expectedInErrorState: false,
			expectErr:            nil,
		},
		{
			desc: "disable degraded mode, and in error state, no invalid endpoints",
			modify: func(ts *transactionSyncer) {
				ts.enableDegradedMode = false
				ts.setErrorState()
			},
			negName:              "neg-8",
			testEndpointSlices:   validEndpointSlice,
			expectedEndpoints:    updateSucceedEndpoints,
			expectedInErrorState: false,
			expectErr:            nil,
		},
		{
			desc: "enable degraded mode, and not in error state, include invalid endpoints that would trigger error state after API calls",
			modify: func(ts *transactionSyncer) {
				ts.enableDegradedMode = true
				ts.resetErrorState()
			},
			negName:              "neg-9",
			testEndpointSlices:   ipOutOfCIDREndpointSlices,
			expectedEndpoints:    updateFailedEndpoints,
			expectedInErrorState: true,
			expectErr:            nil,
		},
		{
			desc: "disable degraded mode, and not in error state, include invalid endpoints that would trigger error state after API calls",
			modify: func(ts *transactionSyncer) {
				ts.enableDegradedMode = false
				ts.resetErrorState()
			},
			negName:              "neg-10",
			testEndpointSlices:   ipOutOfCIDREndpointSlices,
			expectedEndpoints:    updateFailedEndpoints,
			expectedInErrorState: true,
			expectErr:            nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			// Create initial NetworkEndpointGroups in cloud
			var objRefs []negv1beta1.NegObjectReference
			for zone, endpoint := range testEndpointMap {
				fakeCloud.CreateNetworkEndpointGroup(&composite.NetworkEndpointGroup{Name: tc.negName, Version: meta.VersionGA}, zone, klog.TODO())
				fakeCloud.AttachNetworkEndpoints(tc.negName, zone, []*composite.NetworkEndpoint{endpoint}, meta.VersionGA, klog.TODO())
				neg, err := fakeCloud.GetNetworkEndpointGroup(tc.negName, zone, meta.VersionGA, klog.TODO())
				if err != nil {
					t.Fatalf("failed to get neg from fake cloud: %s", err)
				}
				objRefs = append(objRefs, negv1beta1.NegObjectReference{SelfLink: neg.SelfLink})
			}
			neg := &negv1beta1.ServiceNetworkEndpointGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      tc.negName,
					Namespace: testServiceNamespace,
				},
				Status: negv1beta1.ServiceNetworkEndpointGroupStatus{
					NetworkEndpointGroups: objRefs,
				},
			}
			_, s, err := newTestTransactionSyncer(fakeCloud, negtypes.VmIpPortEndpointType, tc.negName)
			if err != nil {
				t.Fatalf("failed to initialize transaction syncer: %v", err)
			}
			s.needInit = false
			addPodsToLister(s.podLister, getDefaultEndpointSlices())
			for i := 1; i <= 4; i++ {
				s.nodeLister.Add(&corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name: fmt.Sprintf("instance%v", i),
					},
					Spec: corev1.NodeSpec{
						PodCIDR:  fmt.Sprintf("10.100.%v.0/24", i),
						PodCIDRs: []string{fmt.Sprintf("200%v:db8::/48", i), fmt.Sprintf("10.100.%v.0/24", i)},
					},
				})
			}
			testLabels := map[string]string{
				"run": "foo",
			} // this should match to pod labels
			s.serviceLister.Add(&corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: testServiceNamespace,
					Name:      testServiceName,
				},
				Spec: corev1.ServiceSpec{
					Selector: testLabels,
				},
			})
			for _, eps := range tc.testEndpointSlices {
				s.endpointSliceLister.Add(eps)
			}
			s.statusHandler.(*negstatushandler.TestSvcNegStatusHandler).SvcNEGLister().Add(neg)
			// mark syncer as started without starting the syncer routine
			(s.syncer.(*syncer)).stopped = false
			tc.modify(s)

			subnetToNegMapping := map[string]string{defaultTestSubnet: tc.negName}
			ensuredZones, err := s.statusHandler.SubnetToZonesMap()
			if err != nil {
				t.Fatalf("failed to get subnet to zones map: %v", err)
			}
			out, _, _, err := retrieveExistingZoneNetworkEndpointMap(subnetToNegMapping, zoneGetter, ensuredZones, fakeCloud, meta.VersionGA, false, s.networkInfo, klog.TODO(), s.negMetrics, false, true)
			if err != nil {
				t.Errorf("errored retrieving existing network endpoints")
			}
			if !reflect.DeepEqual(initialEndpoints, out) {
				t.Errorf("endpoints should not be changed before sync:\ngot %+v,\n expected %+v", out, tc.expectedEndpoints)
			}

			err = s.syncInternal()
			if !errors.Is(err, tc.expectErr) {
				t.Errorf("syncInternal returned %v, expected %v", err, tc.expectErr)
			}
			err = wait.PollImmediate(time.Second, 3*time.Second, func() (bool, error) {
				ensuredZones, statusErr := s.statusHandler.SubnetToZonesMap()
				if statusErr != nil {
					return false, nil
				}
				out, _, _, err = retrieveExistingZoneNetworkEndpointMap(subnetToNegMapping, zoneGetter, ensuredZones, fakeCloud, meta.VersionGA, false, s.networkInfo, klog.TODO(), s.negMetrics, false, true)
				if err != nil {
					return false, nil
				}
				if !reflect.DeepEqual(tc.expectedEndpoints, out) {
					return false, nil
				}
				if getErrorState(s) != tc.expectedInErrorState {
					return false, nil
				}
				return true, nil
			})
			if err != nil {
				t.Errorf("endpoints are different from expected:\ngot %+v,\n expected %+v", out, tc.expectedEndpoints)
			}
		})
	}
}

func getErrorState(s *transactionSyncer) bool {
	s.syncLock.Lock()
	errorState := s.inErrorState()
	s.syncLock.Unlock()
	return errorState
}

// TestAttachBadRequestInErrorStateTriggersNEGInit verifies that a NEG that
// keeps rejecting valid endpoints is re-initialized: the first 400 only moves
// the syncer to error state, and a 400 in a sync that started in error state
// sets needInit.
func TestAttachBadRequestInErrorStateTriggersNEGInit(t *testing.T) {
	for _, enableDegradedMode := range []bool{false, true} {
		t.Run(fmt.Sprintf("enableDegradedMode=%t", enableDegradedMode), func(t *testing.T) {
			fakeGCE := gce.NewFakeGCECloud(test.DefaultTestClusterValues())
			negtypes.MockNetworkEndpointAPIs(fakeGCE)
			fakeCloud := negtypes.NewAdapter(fakeGCE, negtypes.NewTestContext().NegMetrics)
			mockGCE := fakeGCE.Compute().(*cloud.MockGCE)
			mockGCE.MockNetworkEndpointGroups.AttachNetworkEndpointsHook = func(context.Context, *meta.Key, *compute.NetworkEndpointGroupsAttachEndpointsRequest, *cloud.MockNetworkEndpointGroups, ...cloud.Option) error {
				return &googleapi.Error{Code: http.StatusBadRequest, Message: "network mismatch"}
			}

			_, s, err := newTestTransactionSyncer(fakeCloud, negtypes.VmIpPortEndpointType, "neg-rejecting-attach")
			if err != nil {
				t.Fatalf("failed to initialize transaction syncer: %v", err)
			}
			s.enableDegradedMode = enableDegradedMode
			seedInitializedSvcNEG(t, fakeCloud, s)
			addPodsToLister(s.podLister, getDefaultEndpointSlices())
			for i := 1; i <= 4; i++ {
				s.nodeLister.Add(&corev1.Node{
					ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("instance%v", i)},
					Spec: corev1.NodeSpec{
						PodCIDR:  fmt.Sprintf("10.100.%v.0/24", i),
						PodCIDRs: []string{fmt.Sprintf("200%v:db8::/48", i), fmt.Sprintf("10.100.%v.0/24", i)},
					},
				})
			}
			s.serviceLister.Add(&corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Namespace: testServiceNamespace, Name: testServiceName},
				Spec:       corev1.ServiceSpec{Selector: map[string]string{"run": "foo"}},
			})
			for _, eps := range getDefaultEndpointSlices()[:1] {
				s.endpointSliceLister.Add(eps)
			}

			for i, wantNeedInit := range []bool{false, true} {
				if err := s.syncInternal(); err != nil {
					t.Fatalf("sync %d: syncInternal() = %v, want nil", i+1, err)
				}
				if err := waitForTransactions(s); err != nil {
					t.Fatalf("sync %d: waitForTransactions() = %v, want nil", i+1, err)
				}
				s.syncLock.Lock()
				gotNeedInit := s.needInit
				s.syncLock.Unlock()
				if gotNeedInit != wantNeedInit {
					t.Errorf("sync %d: needInit = %t, want %t", i+1, gotNeedInit, wantNeedInit)
				}
			}
		})
	}
}

func TestCheckEndpointBatchErr(t *testing.T) {
	requestError := &googleapi.Error{
		Code: http.StatusBadRequest,
	}
	serverError := &googleapi.Error{
		Code: http.StatusInternalServerError,
	}

	testCases := []struct {
		desc              string
		err               error
		endpointOperation transactionOp
		expectErr         error
	}{
		{
			desc:              "Not googleapi error",
			err:               errors.New("Not googleapi.Error"),
			endpointOperation: attachOp,
			expectErr:         negtypes.ErrInvalidAPIResponse,
		},
		{
			desc:              "Server error, status code 500",
			err:               serverError,
			endpointOperation: attachOp,
			expectErr:         serverError,
		},
		{
			desc:              "Invalid endpoint batch for endpoint attach, status code 400",
			err:               requestError,
			endpointOperation: attachOp,
			expectErr:         negtypes.ErrInvalidEPAttach,
		},
		{
			desc:              "Invalid endpoint batch for endpoint detach, status code 400",
			err:               requestError,
			endpointOperation: detachOp,
			expectErr:         negtypes.ErrInvalidEPDetach,
		},
		{
			desc:              "Wrapped googleapi server error",
			err:               fmt.Errorf("%w: wrapped error", serverError),
			endpointOperation: attachOp,
			expectErr:         serverError,
		},
		{
			desc:              "Wrapped googleapi attach request error",
			err:               fmt.Errorf("%w: wrapped error", requestError),
			endpointOperation: attachOp,
			expectErr:         negtypes.ErrInvalidEPAttach,
		},
		{
			desc:              "Double wrapped googleapi server error",
			err:               fmt.Errorf("%w: %w", serverError, errors.New("wrapped error")),
			endpointOperation: attachOp,
			expectErr:         serverError,
		},
		{
			desc:              "Double wrapped googleapi request error",
			err:               fmt.Errorf("%w: %w", requestError, errors.New("wrapped error")),
			endpointOperation: attachOp,
			expectErr:         negtypes.ErrInvalidEPAttach,
		},
		{
			desc:              "Context deadline exceeded",
			err:               context.DeadlineExceeded,
			endpointOperation: attachOp,
			expectErr:         context.DeadlineExceeded,
		},
		{
			desc:              "Wrapped context deadline exceeded",
			err:               fmt.Errorf("operation poll failed: %w", context.DeadlineExceeded),
			endpointOperation: detachOp,
			expectErr:         context.DeadlineExceeded,
		},
		{
			desc:              "Context canceled",
			err:               context.Canceled,
			endpointOperation: attachOp,
			expectErr:         context.Canceled,
		},
		{
			desc:              "Wrapped context canceled",
			err:               fmt.Errorf("operation poll failed: %w", context.Canceled),
			endpointOperation: detachOp,
			expectErr:         context.Canceled,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			endpointBatchErr := checkEndpointBatchErr(tc.err, tc.endpointOperation)
			if !errors.Is(endpointBatchErr, tc.expectErr) {
				t.Errorf("checkEndpointBatchErr() = %v, expected %v", endpointBatchErr, tc.expectErr)
			}
			if !errors.Is(tc.expectErr, negtypes.ErrInvalidAPIResponse) && errors.Is(endpointBatchErr, negtypes.ErrInvalidAPIResponse) {
				t.Errorf("checkEndpointBatchErr() = %v, did not expect ErrInvalidAPIResponse", endpointBatchErr)
			}
		})
	}
}

func TestGetEndpointPodLabelMap(t *testing.T) {
	testContext := negtypes.NewTestContext()
	podLister := testContext.PodInformer.GetIndexer()
	for i := 1; i <= 10; i++ {
		podLister.Add(&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: testServiceNamespace,
				Name:      fmt.Sprintf("pod-%s-%d", testInstance1, i),
				Labels: map[string]string{
					"foo-key": "foo",
					"bar-key": "bar",
				},
			},
		})
	}
	for i := 1; i <= 10; i++ {
		podLister.Add(&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: testServiceNamespace,
				Name:      fmt.Sprintf("pod-%s-%d", testInstance2, i),
				Labels: map[string]string{
					"foo-key": "foo",
					"bar-key": "bar",
				},
			},
		})
	}

	lpConfig := labels.PodLabelPropagationConfig{
		Labels: []labels.Label{
			{
				Key:               "foo-key",
				MaxLabelSizeBytes: 30,
			},
			{
				Key:               "bar-key",
				MaxLabelSizeBytes: 30,
			},
		},
	}

	var (
		endpointSet1, endpointPodMap1 = generateEndpointSetAndMap(net.ParseIP("1.1.1.1"), 10, testInstance1, "8080")
		endpointSet2, endpointPodMap2 = generateEndpointSetAndMap(net.ParseIP("1.1.2.1"), 10, testInstance2, "8080")
		endpointSet3, endpointPodMap3 = generateEndpointSetAndMap(net.ParseIP("1.1.3.1"), 10, testInstance3, "8080")
	)

	for _, tc := range []struct {
		desc   string
		input  func() (map[negtypes.NEGLocation]negtypes.NetworkEndpointSet, negtypes.EndpointPodMap)
		expect func() labels.EndpointPodLabelMap
	}{
		{
			desc: "empty inputs",
			input: func() (map[negtypes.NEGLocation]negtypes.NetworkEndpointSet, negtypes.EndpointPodMap) {
				return map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{}, negtypes.EndpointPodMap{}
			},
			expect: func() labels.EndpointPodLabelMap {
				return labels.EndpointPodLabelMap{}
			},
		},
		{
			desc: "Add endpoints in diferent zones",
			input: func() (map[negtypes.NEGLocation]negtypes.NetworkEndpointSet, negtypes.EndpointPodMap) {
				retSet := map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone1}: negtypes.NewNetworkEndpointSet().Union(endpointSet1),
					{Zone: testZone2}: negtypes.NewNetworkEndpointSet().Union(endpointSet2),
				}
				retMap := negtypes.EndpointPodMap{}
				retMap = unionEndpointMap(retMap, endpointPodMap1)
				retMap = unionEndpointMap(retMap, endpointPodMap2)
				return retSet, retMap
			},
			expect: func() labels.EndpointPodLabelMap {
				endpointSet := map[string]negtypes.NetworkEndpointSet{
					testZone1: negtypes.NewNetworkEndpointSet().Union(endpointSet1),
					testZone2: negtypes.NewNetworkEndpointSet().Union(endpointSet2),
				}
				return generateEndpointPodLabelMap(endpointSet, labels.PodLabelMap{
					"foo-key": "foo",
					"bar-key": "bar",
				})
			},
		},
		{
			desc: "Add endpoints in diferent zones with pod not found",
			input: func() (map[negtypes.NEGLocation]negtypes.NetworkEndpointSet, negtypes.EndpointPodMap) {
				retSet := map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
					{Zone: testZone1}: negtypes.NewNetworkEndpointSet().Union(endpointSet1),
					{Zone: testZone2}: negtypes.NewNetworkEndpointSet().Union(endpointSet2).Union(endpointSet3),
				}
				retMap := negtypes.EndpointPodMap{}
				retMap = unionEndpointMap(retMap, endpointPodMap1)
				retMap = unionEndpointMap(retMap, endpointPodMap2)
				retMap = unionEndpointMap(retMap, endpointPodMap3)
				return retSet, retMap
			},
			expect: func() labels.EndpointPodLabelMap {
				endpointSet := map[string]negtypes.NetworkEndpointSet{
					testZone1: negtypes.NewNetworkEndpointSet().Union(endpointSet1),
					testZone2: negtypes.NewNetworkEndpointSet().Union(endpointSet2),
				}
				return generateEndpointPodLabelMap(endpointSet, labels.PodLabelMap{
					"foo-key": "foo",
					"bar-key": "bar",
				})
			},
		},
	} {
		endpoints, endpointPodMap := tc.input()
		expectMap := tc.expect()
		endpointPodLabelMap := getEndpointPodLabelMap(endpoints, endpointPodMap, podLister, lpConfig, nil, klog.TODO(), testContext.NegMetrics)
		if diff := cmp.Diff(endpointPodLabelMap, expectMap); diff != "" {
			t.Errorf("For test case %s: got endpointPodLabelMap %+v, want %+v, diff %s", tc.desc, endpointPodLabelMap, expectMap, diff)
		}
	}
}

func TestCollectLabelStats(t *testing.T) {
	t.Parallel()

	testIP1 := "1.2.3.4"
	testIP2 := "1.2.3.5"
	testIP3 := "1.2.3.6"
	testIP4 := "1.2.3.7"
	testPort := int64(80)
	endpoint1 := negtypes.NetworkEndpoint{IP: testIP1, Node: negtypes.TestInstance1, Port: strconv.Itoa(int(testPort))}
	endpoint2 := negtypes.NetworkEndpoint{IP: testIP2, Node: negtypes.TestInstance2, Port: strconv.Itoa(int(testPort))}
	endpoint3 := negtypes.NetworkEndpoint{IP: testIP3, Node: negtypes.TestInstance3, Port: strconv.Itoa(int(testPort))}
	endpoint4 := negtypes.NetworkEndpoint{IP: testIP4, Node: negtypes.TestInstance4, Port: strconv.Itoa(int(testPort))}

	for _, tc := range []struct {
		desc              string
		curLabelMap       labels.EndpointPodLabelMap
		addLabelMap       labels.EndpointPodLabelMap
		targetEndpointMap map[negtypes.NEGLocation]negtypes.NetworkEndpointSet
		expect            metricscollector.LabelPropagationStats
	}{
		{
			desc:              "Empty inputs",
			curLabelMap:       labels.EndpointPodLabelMap{},
			addLabelMap:       labels.EndpointPodLabelMap{},
			targetEndpointMap: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
			expect: metricscollector.LabelPropagationStats{
				EndpointsWithAnnotation: 0,
				NumberOfEndpoints:       0,
			},
		},
		{
			desc: "No new endpoints to be added",
			curLabelMap: labels.EndpointPodLabelMap{
				endpoint1: labels.PodLabelMap{
					"foo": "bar",
				},
			},
			addLabelMap: labels.EndpointPodLabelMap{},
			targetEndpointMap: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: testZone1}: negtypes.NewNetworkEndpointSet(
					endpoint1,
					endpoint2,
				),
			},
			expect: metricscollector.LabelPropagationStats{
				EndpointsWithAnnotation: 1,
				NumberOfEndpoints:       2,
			},
		},
		{
			desc: "Some endpoints to be added",
			curLabelMap: labels.EndpointPodLabelMap{
				endpoint1: labels.PodLabelMap{
					"foo": "bar",
				},
			},
			addLabelMap: labels.EndpointPodLabelMap{
				endpoint3: labels.PodLabelMap{
					"foo": "bar",
				},
			},
			targetEndpointMap: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: testZone1}: negtypes.NewNetworkEndpointSet(
					endpoint1,
					endpoint2,
				),
				{Zone: testZone2}: negtypes.NewNetworkEndpointSet(
					endpoint3,
					endpoint4,
				),
			},
			expect: metricscollector.LabelPropagationStats{
				EndpointsWithAnnotation: 2,
				NumberOfEndpoints:       4,
			},
		},
		{
			desc:        "Only newly added endpoints",
			curLabelMap: labels.EndpointPodLabelMap{},
			addLabelMap: labels.EndpointPodLabelMap{
				endpoint3: labels.PodLabelMap{
					"foo": "bar",
				},
			},
			targetEndpointMap: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: testZone2}: negtypes.NewNetworkEndpointSet(
					endpoint3,
					endpoint4,
				),
			},
			expect: metricscollector.LabelPropagationStats{
				EndpointsWithAnnotation: 1,
				NumberOfEndpoints:       2,
			},
		},
	} {
		out := collectLabelStats(tc.curLabelMap, tc.addLabelMap, tc.targetEndpointMap)
		if diff := cmp.Diff(out, tc.expect); diff != "" {
			t.Errorf("For test case %s: (-want +got): \n%s", tc.desc, diff)
		}
	}
}

func TestGetNonDefaultSubnetNEGName(t *testing.T) {
	t.Parallel()
	fakeGCE := gce.NewFakeGCECloud(test.DefaultTestClusterValues())
	negtypes.MockNetworkEndpointAPIs(fakeGCE)
	fakeCloud := negtypes.NewAdapter(fakeGCE, negtypes.NewTestContext().NegMetrics)
	testNegTypes := []negtypes.NetworkEndpointType{
		negtypes.VmIpEndpointType,
		negtypes.VmIpPortEndpointType,
	}

	testCases := []struct {
		desc              string
		customNEGName     string
		expectedL4NegName string
		expectedL7NegName string
		expectL4Error     bool
		expectL7Error     bool
	}{
		{
			desc:              "auto-generated NEG name",
			expectedL4NegName: "k8s2-s7nrwkif-test-ns-test-name-cc51aa-qvmwlr7g",
			expectedL7NegName: "k8s1-clusteri-test-ns-test-name-80-cc51aa-137ee03a",
			expectL4Error:     false,
			expectL7Error:     false,
		},
		{
			desc:              "custom NEG name not exceeding character limit",
			customNEGName:     "custom-neg",
			expectedL4NegName: "custom-neg-cc51aa",
			expectedL7NegName: "custom-neg-cc51aa",
			expectL4Error:     false,
			expectL7Error:     false,
		},
		{
			desc:          "custom NEG name exceeding character limit",
			customNEGName: "012345678901234567890123456789012345678901234567890123456", // 57 characters
			expectL4Error: true,
			expectL7Error: true,
		},
	}

	for _, testNegType := range testNegTypes {
		for _, tc := range testCases {
			t.Run(tc.desc, func(t *testing.T) {
				_, syncer, err := newTestTransactionSyncer(fakeCloud, testNegType, tc.customNEGName)
				if err != nil {
					t.Fatalf("failed to initialize transaction syncer: %v", err)
				}
				got, err := syncer.getNonDefaultSubnetNEGName(additionalTestSubnet)
				t.Logf("NEG name: %q, custom Name: %v", syncer.NegSyncerKey.NegName, syncer.customName)
				if err == nil {
					if testNegType == negtypes.VmIpEndpointType && tc.expectL4Error {
						t.Errorf("For NEG type %q, got err == nil, expected err != nil", testNegType)
					}
					if testNegType == negtypes.VmIpPortEndpointType && tc.expectL7Error {
						t.Errorf("For NEG type %q, got err == nil, expected err != nil", testNegType)
					}
				}
				if err != nil {
					if testNegType == negtypes.VmIpEndpointType && !tc.expectL4Error {
						t.Errorf("For NEG type %q, got err = %v, expected err == nil", testNegType, err)
					}
					if testNegType == negtypes.VmIpPortEndpointType && !tc.expectL7Error {
						t.Errorf("For NEG type %q, got err = %v, expected err == nil", testNegType, err)
					}
				}

				if testNegType == negtypes.VmIpEndpointType && !tc.expectL4Error && got != tc.expectedL4NegName {
					t.Errorf("For NEG type %q, got NEG name %q, expected %q", testNegType, got, tc.expectedL4NegName)
				}

				if testNegType == negtypes.VmIpPortEndpointType && !tc.expectL7Error && got != tc.expectedL7NegName {
					t.Errorf("For NEG type %q, got NEG name %q, expected %q", testNegType, got, tc.expectedL7NegName)
				}
			})
		}
	}
}

func TestSyncL4NEGs(t *testing.T) {
	testNodeIP1 := "1.2.3.1"
	testNodeIP2 := "1.2.3.2"
	testNodeIP3 := "1.2.3.3"
	testNodeIP4 := "1.2.3.4"
	testNodeIP5 := "1.2.3.5"

	testCases := []struct {
		desc                     string
		existingGCEEndpoints     map[negtypes.NEGLocation][]*composite.NetworkEndpoint
		endpointSlices           []*discovery.EndpointSlice
		inProgressTransactions   map[negtypes.NetworkEndpoint]transactionEntry
		expectedEndpoints        map[negtypes.NEGLocation]negtypes.NetworkEndpointSet
		enableL4DetachCancel     bool
		includeDrainNodesL4Local bool
	}{
		{
			// test if the syncer can attach endpoints to L4 NEG.
			desc: "add endpoints",
			existingGCEEndpoints: map[negtypes.NEGLocation][]*composite.NetworkEndpoint{
				{Zone: negtypes.TestZone1, Subnet: defaultTestSubnet}: {{}},
				{Zone: negtypes.TestZone2, Subnet: defaultTestSubnet}: {{}},
				{Zone: negtypes.TestZone3, Subnet: defaultTestSubnet}: {{}},
			},
			endpointSlices: getDefaultEndpointSlices(),
			expectedEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: negtypes.TestZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(
					negtypes.NetworkEndpoint{IP: testNodeIP1, Node: negtypes.TestInstance1},
					negtypes.NetworkEndpoint{IP: testNodeIP2, Node: negtypes.TestInstance2},
				),
				{Zone: negtypes.TestZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(
					negtypes.NetworkEndpoint{IP: testNodeIP3, Node: negtypes.TestInstance3},
					negtypes.NetworkEndpoint{IP: testNodeIP4, Node: negtypes.TestInstance4},
				),
				{Zone: negtypes.TestZone3, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(),
			},
		},
		{
			// test if the syncer can remove endpoints from L4 NEG.
			desc: "remove endpoints",
			existingGCEEndpoints: map[negtypes.NEGLocation][]*composite.NetworkEndpoint{
				{Zone: negtypes.TestZone1, Subnet: defaultTestSubnet}: {
					{
						Instance:  negtypes.TestInstance1,
						IpAddress: testNodeIP1,
					},
					{
						Instance:  negtypes.TestInstance2,
						IpAddress: testNodeIP2,
					},
				},
				{Zone: negtypes.TestZone2, Subnet: defaultTestSubnet}: {
					{
						Instance:  negtypes.TestInstance3,
						IpAddress: testNodeIP3,
					},
				},
				{Zone: negtypes.TestZone3, Subnet: defaultTestSubnet}: {
					{},
				},
			},
			endpointSlices: getTestEmptyEndpointSlices(testServiceName, testServiceNamespace),
			expectedEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: negtypes.TestZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(),
				{Zone: negtypes.TestZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(),
				{Zone: negtypes.TestZone3, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(),
			},
		},
		{
			// test if the syncer can add and remove endpoints from L4 NEG at the same time.
			desc: "add/remove endpoints",
			existingGCEEndpoints: map[negtypes.NEGLocation][]*composite.NetworkEndpoint{
				{Zone: negtypes.TestZone1, Subnet: defaultTestSubnet}: {
					{
						Instance:  negtypes.TestInstance1,
						IpAddress: testNodeIP1,
					},
				},
				{Zone: negtypes.TestZone2, Subnet: defaultTestSubnet}: {
					{
						Instance:  negtypes.TestInstance3,
						IpAddress: testNodeIP3,
					},
					{
						Instance:  negtypes.TestInstance5, // should be removed
						IpAddress: testNodeIP5,
					},
				},
				{Zone: negtypes.TestZone3, Subnet: defaultTestSubnet}: {},
			},
			endpointSlices: getDefaultEndpointSlices(),
			expectedEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: negtypes.TestZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(
					negtypes.NetworkEndpoint{IP: testNodeIP1, Node: negtypes.TestInstance1},
					negtypes.NetworkEndpoint{IP: testNodeIP2, Node: negtypes.TestInstance2},
				),
				{Zone: negtypes.TestZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(
					negtypes.NetworkEndpoint{IP: testNodeIP3, Node: negtypes.TestInstance3},
					negtypes.NetworkEndpoint{IP: testNodeIP4, Node: negtypes.TestInstance4},
				),
				{Zone: negtypes.TestZone3, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(),
			},
		},
		{
			// test if the syncer properly filters endpoints with active transactions.
			desc: "dont affect endpoints with active transactions",
			existingGCEEndpoints: map[negtypes.NEGLocation][]*composite.NetworkEndpoint{
				{Zone: negtypes.TestZone1, Subnet: defaultTestSubnet}: {
					{
						Instance:  negtypes.TestInstance1,
						IpAddress: testNodeIP1,
					},
				},
				{Zone: negtypes.TestZone2, Subnet: defaultTestSubnet}: {
					{
						Instance:  negtypes.TestInstance3,
						IpAddress: testNodeIP3,
					},
					{
						Instance:  negtypes.TestInstance5, // should be removed but has a transaction
						IpAddress: testNodeIP5,
					},
				},
				{Zone: negtypes.TestZone3, Subnet: defaultTestSubnet}: {},
			},
			endpointSlices: getDefaultEndpointSlices(),
			inProgressTransactions: map[negtypes.NetworkEndpoint]transactionEntry{
				{
					IP:   testNodeIP2,
					Node: negtypes.TestInstance2,
				}: {
					Operation: attachOp,
					Zone:      negtypes.TestZone1,
					Subnet:    defaultTestSubnet,
				},
				{
					IP:   testNodeIP5,
					Node: negtypes.TestInstance5,
				}: {
					Operation: detachOp,
					Zone:      negtypes.TestZone2,
					Subnet:    defaultTestSubnet,
				},
			},
			expectedEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: negtypes.TestZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(
					negtypes.NetworkEndpoint{IP: testNodeIP1, Node: negtypes.TestInstance1},
					//TestInstance2 has a running transaction so it should not be re-added
				),
				{Zone: negtypes.TestZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(
					negtypes.NetworkEndpoint{IP: testNodeIP3, Node: negtypes.TestInstance3},
					negtypes.NetworkEndpoint{IP: testNodeIP4, Node: negtypes.TestInstance4},
					negtypes.NetworkEndpoint{IP: testNodeIP5, Node: negtypes.TestInstance5},
				),
				{Zone: negtypes.TestZone3, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(),
			},
		},
		{
			// check if the syncer can do a 'detach cancel' - if there is a 'detach' transaction for a node it can be re-attached
			desc:                 "allow detach cancel",
			enableL4DetachCancel: true,
			existingGCEEndpoints: map[negtypes.NEGLocation][]*composite.NetworkEndpoint{
				{Zone: negtypes.TestZone1, Subnet: defaultTestSubnet}: {
					{
						Instance:  negtypes.TestInstance1,
						IpAddress: testNodeIP1,
					},
				},
				{Zone: negtypes.TestZone2, Subnet: defaultTestSubnet}: {
					{
						Instance:  negtypes.TestInstance3,
						IpAddress: testNodeIP3,
					},
				},
				{Zone: negtypes.TestZone3, Subnet: defaultTestSubnet}: {},
			},
			endpointSlices: getDefaultEndpointSlices(),
			inProgressTransactions: map[negtypes.NetworkEndpoint]transactionEntry{
				{
					IP:   testNodeIP2,
					Node: negtypes.TestInstance2,
				}: {
					Operation: detachOp,
					Zone:      negtypes.TestZone1,
					Subnet:    defaultTestSubnet,
				},
				{
					IP:   testNodeIP4,
					Node: negtypes.TestInstance4,
				}: {
					Operation: attachOp,
					Zone:      negtypes.TestZone2,
					Subnet:    defaultTestSubnet,
				},
			},
			expectedEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: negtypes.TestZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(
					negtypes.NetworkEndpoint{IP: testNodeIP1, Node: negtypes.TestInstance1},
					negtypes.NetworkEndpoint{IP: testNodeIP2, Node: negtypes.TestInstance2}, // shoud be re-attached
				),
				{Zone: negtypes.TestZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(
					negtypes.NetworkEndpoint{IP: testNodeIP3, Node: negtypes.TestInstance3},
					// instance4 should not be re-attached since attach is in progress in transactions
				),
				{Zone: negtypes.TestZone3, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(),
			},
		},
		{
			// test if the syncer excludes upgrading nodes when includeDrainNodesL4Local is false.
			desc: "add endpoints on upgrading node with includeDrainNodesL4Local disabled",
			existingGCEEndpoints: map[negtypes.NEGLocation][]*composite.NetworkEndpoint{
				{Zone: negtypes.TestZone1, Subnet: defaultTestSubnet}: {},
				{Zone: negtypes.TestZone2, Subnet: defaultTestSubnet}: {},
				{Zone: negtypes.TestZone3, Subnet: defaultTestSubnet}: {},
				{Zone: negtypes.TestZone4, Subnet: defaultTestSubnet}: {},
			},
			endpointSlices:           getUpgradingEndpointSlices(testServiceName, testServiceNamespace),
			includeDrainNodesL4Local: false,
			expectedEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: negtypes.TestZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(),
				{Zone: negtypes.TestZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(),
				{Zone: negtypes.TestZone3, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(),
				{Zone: negtypes.TestZone4, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(),
			},
		},
		{
			// test if the syncer includes upgrading nodes when includeDrainNodesL4Local is true.
			desc: "add endpoints on upgrading node with includeDrainNodesL4Local enabled",
			existingGCEEndpoints: map[negtypes.NEGLocation][]*composite.NetworkEndpoint{
				{Zone: negtypes.TestZone1, Subnet: defaultTestSubnet}: {},
				{Zone: negtypes.TestZone2, Subnet: defaultTestSubnet}: {},
				{Zone: negtypes.TestZone3, Subnet: defaultTestSubnet}: {},
				{Zone: negtypes.TestZone4, Subnet: defaultTestSubnet}: {},
			},
			endpointSlices:           getUpgradingEndpointSlices(testServiceName, testServiceNamespace),
			includeDrainNodesL4Local: true,
			expectedEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: negtypes.TestZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(),
				{Zone: negtypes.TestZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(),
				{Zone: negtypes.TestZone3, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(),
				{Zone: negtypes.TestZone4, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(
					negtypes.NetworkEndpoint{IP: "1.2.3.9", Node: "upgrade-instance1"},
				),
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			nodeInformer := zonegetter.FakeNodeInformer()
			zonegetter.PopulateFakeNodeInformer(nodeInformer, false)
			zoneGetter, err := zonegetter.NewFakeZoneGetter(nodeInformer, zonegetter.FakeNodeTopologyInformer(), defaultTestSubnetURL, false)
			if err != nil {
				t.Fatalf("failed to initialize zone getter: %v", err)
			}
			fakeGCE := gce.NewFakeGCECloud(test.DefaultTestClusterValues())
			negtypes.MockNetworkEndpointAPIs(fakeGCE)
			fakeCloud := negtypes.NewAdapter(fakeGCE, negtypes.NewTestContext().NegMetrics)

			testEndpointMap := tc.existingGCEEndpoints
			if testEndpointMap == nil {
				testEndpointMap = make(map[negtypes.NEGLocation][]*composite.NetworkEndpoint)
			}

			// Create initial NetworkEndpointGroups in cloud
			var objRefs []negv1beta1.NegObjectReference
			for negLocation, endpoints := range testEndpointMap {
				fakeCloud.CreateNetworkEndpointGroup(&composite.NetworkEndpointGroup{Name: testL4NegName, Version: meta.VersionGA, NetworkEndpointType: "GCE_VM_IP"}, negLocation.Zone, klog.TODO())
				if len(endpoints) > 0 {
					fakeCloud.AttachNetworkEndpoints(testL4NegName, negLocation.Zone, endpoints, meta.VersionGA, klog.TODO())
				}
				neg, err := fakeCloud.GetNetworkEndpointGroup(testL4NegName, negLocation.Zone, meta.VersionGA, klog.TODO())
				if err != nil {
					t.Fatalf("failed to get neg from fake cloud: %s", err)
				}

				objRefs = append(objRefs, negv1beta1.NegObjectReference{SelfLink: neg.SelfLink, SubnetURL: defaultTestSubnetURL, NetworkEndpointType: negv1beta1.VmIpEndpointType})
			}
			neg := &negv1beta1.ServiceNetworkEndpointGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testL4NegName,
					Namespace: testServiceNamespace,
				},
				Status: negv1beta1.ServiceNetworkEndpointGroupStatus{
					NetworkEndpointGroups: objRefs,
				},
			}
			testContext := negtypes.NewTestContext()
			testContext.NodeInformer = nodeInformer
			testContext.IncludeDrainNodesL4Local = tc.includeDrainNodesL4Local
			_, s, err := newTestTransactionSyncerWithCustomContext(fakeCloud, negtypes.VmIpEndpointType, "", testContext)
			if err != nil {
				t.Fatalf("failed to initialize transaction syncer: %v", err)
			}
			s.enableL4NEGDetachCancel = tc.enableL4DetachCancel
			s.needInit = false

			for _, eps := range tc.endpointSlices {
				s.endpointSliceLister.Add(eps)
			}
			testStatusHandler := s.statusHandler.(*negstatushandler.TestSvcNegStatusHandler)
			_, err = testStatusHandler.SvcNEGClient().NetworkingV1beta1().ServiceNetworkEndpointGroups(testServiceNamespace).Create(context.Background(), neg, metav1.CreateOptions{})
			if err != nil {
				t.Fatalf("Failed to create SvcCRD: %v", err)
			}
			err = testStatusHandler.SvcNEGLister().Add(neg)
			if err != nil {
				t.Fatalf("Failed to add SvcCRD to lister: %v", err)
			}
			// mark syncer as started without starting the syncer routine
			(s.syncer.(*syncer)).stopped = false
			// add transactions to the syncer if any were defined in the test case
			if len(tc.inProgressTransactions) > 0 {
				for key, tr := range tc.inProgressTransactions {
					s.transactions.Put(key, tr)
				}
			}

			err = s.syncInternal()
			if err != nil {
				t.Errorf("syncInternal returned error: %v", err)
			}
			// give a little time for the syncer attach/detach goroutines to finish
			time.Sleep(50 * time.Millisecond)

			ensuredZones, err := s.statusHandler.SubnetToZonesMap()
			if err != nil {
				t.Fatalf("failed to get subnet to zones map: %v", err)
			}
			out, _, _, err := retrieveExistingZoneNetworkEndpointMap(map[string]string{defaultTestSubnet: testL4NegName}, zoneGetter, ensuredZones, fakeCloud, meta.VersionGA, false, s.networkInfo, klog.TODO(), s.negMetrics, false, true)
			if err != nil {
				t.Errorf("errored retrieving existing network endpoints: %v", err)
			}

			if !reflect.DeepEqual(tc.expectedEndpoints, out) {
				t.Errorf("endpoints were modified after syncInternal:\n got      %+v,\n expected %+v", out, tc.expectedEndpoints)
			}
		})
	}

}

func getUpgradingEndpointSlices(name, namespace string) []*discovery.EndpointSlice {
	upgradeInstance1 := "upgrade-instance1"
	port80 := int32(80)
	emptyNamedPort := ""
	protocolTCP := corev1.ProtocolTCP
	return []*discovery.EndpointSlice{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name + "-upgrade",
				Namespace: namespace,
				Labels: map[string]string{
					discovery.LabelServiceName: name,
					discovery.LabelManagedBy:   managedByEPSControllerValue,
				},
			},
			AddressType: "IPv4",
			Endpoints: []discovery.Endpoint{
				{
					Addresses: []string{"10.100.9.1"},
					NodeName:  &upgradeInstance1,
					TargetRef: &corev1.ObjectReference{
						Namespace: namespace,
						Name:      "pod-upgrade-1",
					},
				},
			},
			Ports: []discovery.EndpointPort{
				{
					Name:     &emptyNamedPort,
					Port:     &port80,
					Protocol: &protocolTCP,
				},
			},
		},
	}
}

func TestReAddDrainingEndpointsThatAreInTargetMap(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		desc              string
		addEndpoints      map[negtypes.NEGLocation]negtypes.NetworkEndpointSet
		targetMap         map[negtypes.NEGLocation]negtypes.NetworkEndpointSet
		drainingEndpoints map[negtypes.NetworkEndpoint]string
		expectEndpoints   map[negtypes.NEGLocation]negtypes.NetworkEndpointSet
	}{
		{
			desc:              "empty inputs",
			addEndpoints:      map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
			targetMap:         map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
			drainingEndpoints: map[negtypes.NetworkEndpoint]string{},
			expectEndpoints:   map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
		},
		{
			desc: "endpoint in targetMap and drainingEndpoints, health is not HEALTHY",
			addEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: "zone1", Subnet: "subnet1"}: negtypes.NewNetworkEndpointSet(),
			},
			targetMap: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: "zone1", Subnet: "subnet1"}: negtypes.NewNetworkEndpointSet(negtypes.NetworkEndpoint{IP: "1.1.1.1", Node: "node1"}),
			},
			drainingEndpoints: map[negtypes.NetworkEndpoint]string{
				{IP: "1.1.1.1", Node: "node1"}: "DRAINING",
			},
			expectEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: "zone1", Subnet: "subnet1"}: negtypes.NewNetworkEndpointSet(negtypes.NetworkEndpoint{IP: "1.1.1.1", Node: "node1"}),
			},
		},
		{
			desc: "endpoint in targetMap but not in drainingEndpoints",
			addEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: "zone1", Subnet: "subnet1"}: negtypes.NewNetworkEndpointSet(),
			},
			targetMap: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: "zone1", Subnet: "subnet1"}: negtypes.NewNetworkEndpointSet(negtypes.NetworkEndpoint{IP: "1.1.1.1", Node: "node1"}),
			},
			drainingEndpoints: map[negtypes.NetworkEndpoint]string{},
			expectEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: "zone1", Subnet: "subnet1"}: negtypes.NewNetworkEndpointSet(),
			},
		},
		{
			desc:         "endpoint in targetMap and currentMap (so not in addEndpoints), but is draining",
			addEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{},
			targetMap: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: "zone1", Subnet: "subnet1"}: negtypes.NewNetworkEndpointSet(negtypes.NetworkEndpoint{IP: "1.1.1.1", Node: "node1"}),
			},
			drainingEndpoints: map[negtypes.NetworkEndpoint]string{
				{IP: "1.1.1.1", Node: "node1"}: "DRAINING",
			},
			expectEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: "zone1", Subnet: "subnet1"}: negtypes.NewNetworkEndpointSet(negtypes.NetworkEndpoint{IP: "1.1.1.1", Node: "node1"}),
			},
		},
		{
			desc: "multiple endpoints in same zoneSubnet, some draining, some not",
			addEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: "zone1", Subnet: "subnet1"}: negtypes.NewNetworkEndpointSet(negtypes.NetworkEndpoint{IP: "1.1.1.2", Node: "node2"}),
			},
			targetMap: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: "zone1", Subnet: "subnet1"}: negtypes.NewNetworkEndpointSet(
					negtypes.NetworkEndpoint{IP: "1.1.1.1", Node: "node1"},
					negtypes.NetworkEndpoint{IP: "1.1.1.2", Node: "node2"},
					negtypes.NetworkEndpoint{IP: "1.1.1.3", Node: "node3"},
				),
			},
			drainingEndpoints: map[negtypes.NetworkEndpoint]string{
				{IP: "1.1.1.1", Node: "node1"}: "DRAINING",
			},
			expectEndpoints: map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
				{Zone: "zone1", Subnet: "subnet1"}: negtypes.NewNetworkEndpointSet(
					negtypes.NetworkEndpoint{IP: "1.1.1.1", Node: "node1"},
					negtypes.NetworkEndpoint{IP: "1.1.1.2", Node: "node2"},
				),
			},
		},
	}

	for _, tc := range testCases {
		reAddDrainingEndpointsThatAreInTargetMap(tc.addEndpoints, tc.targetMap, tc.drainingEndpoints, klog.TODO())
		if !reflect.DeepEqual(tc.addEndpoints, tc.expectEndpoints) {
			t.Errorf("For case %q, expect addEndpoints to be %+v, but got %+v", tc.desc, tc.expectEndpoints, tc.addEndpoints)
		}
	}
}

func TestDropLocationsWithoutNEGs(t *testing.T) {
	fakeGCE := gce.NewFakeGCECloud(test.DefaultTestClusterValues())
	negtypes.MockNetworkEndpointAPIs(fakeGCE)
	fakeCloud := negtypes.NewAdapter(fakeGCE, negtypes.NewTestContext().NegMetrics)

	_, ts, err := newTestTransactionSyncer(fakeCloud, negtypes.VmIpPortEndpointType, "")
	if err != nil {
		t.Fatalf("failed to initialize transaction syncer: %v", err)
	}

	targetMap := map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
		{Zone: negtypes.TestZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(
			negtypes.NetworkEndpoint{IP: "1.2.3.4", Node: negtypes.TestInstance1},
		),
		{Zone: negtypes.TestZone2, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(
			negtypes.NetworkEndpoint{IP: "1.2.3.5", Node: negtypes.TestInstance2},
		),
	}

	currentMap := map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
		{Zone: negtypes.TestZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(),
	}

	filteredMap := ts.dropLocationsWithoutNEGs(targetMap, currentMap)

	expectedMap := map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
		{Zone: negtypes.TestZone1, Subnet: defaultTestSubnet}: negtypes.NewNetworkEndpointSet(
			negtypes.NetworkEndpoint{IP: "1.2.3.4", Node: negtypes.TestInstance1},
		),
	}

	if !reflect.DeepEqual(filteredMap, expectedMap) {
		t.Errorf("dropLocationsWithoutNEGs failed: got %+v, expected %+v", filteredMap, expectedMap)
	}
}

func newTestTransactionSyncer(fakeGCE negtypes.NetworkEndpointGroupCloud, negType negtypes.NetworkEndpointType, customNEGName string) (negtypes.NegSyncer, *transactionSyncer, error) {
	netInfo := network.NetworkInfo{IsDefault: true, NetworkURL: fakeGCE.NetworkURL(), SubnetworkURL: fakeGCE.SubnetworkURL()}
	return newCustomTestTransactionSyncer(fakeGCE, negType, customNEGName, zonegetter.FakeNodeTopologyInformer(), netInfo, nil)
}

func newTestTransactionSyncerWithNetInfo(fakeGCE negtypes.NetworkEndpointGroupCloud, negType negtypes.NetworkEndpointType, customNEGName string, netInfo network.NetworkInfo) (negtypes.NegSyncer, *transactionSyncer, error) {
	return newCustomTestTransactionSyncer(fakeGCE, negType, customNEGName, zonegetter.FakeNodeTopologyInformer(), netInfo, nil)
}

func newTestTransactionSyncerWithTopologyInformer(fakeGCE negtypes.NetworkEndpointGroupCloud, negType negtypes.NetworkEndpointType, customNEGName string, nodeTopologyInformer cache.SharedIndexInformer) (negtypes.NegSyncer, *transactionSyncer, error) {
	netInfo := network.NetworkInfo{IsDefault: true, NetworkURL: fakeGCE.NetworkURL(), SubnetworkURL: fakeGCE.SubnetworkURL()}
	return newCustomTestTransactionSyncer(fakeGCE, negType, customNEGName, nodeTopologyInformer, netInfo, nil)
}

func newTestTransactionSyncerWithCustomContext(fakeGCE negtypes.NetworkEndpointGroupCloud, negType negtypes.NetworkEndpointType, customNEGName string, customTestContext *negtypes.TestContext) (negtypes.NegSyncer, *transactionSyncer, error) {
	netInfo := network.NetworkInfo{IsDefault: true, NetworkURL: fakeGCE.NetworkURL(), SubnetworkURL: fakeGCE.SubnetworkURL()}
	return newCustomTestTransactionSyncer(fakeGCE, negType, customNEGName, zonegetter.FakeNodeTopologyInformer(), netInfo, customTestContext)
}

func newCustomTestTransactionSyncer(fakeGCE negtypes.NetworkEndpointGroupCloud, negType negtypes.NetworkEndpointType, customNEGName string, nodeTopologyInformer cache.SharedIndexInformer, netInfo network.NetworkInfo, customTestContext *negtypes.TestContext) (negtypes.NegSyncer, *transactionSyncer, error) {
	var testContext *negtypes.TestContext
	if customTestContext != nil {
		testContext = customTestContext
	} else {
		testContext = negtypes.NewTestContext()
	}

	negName := testNegName
	if customNEGName != "" {
		negName = customNEGName
	}
	svcPort := negtypes.NegSyncerKey{
		Namespace: testServiceNamespace,
		Name:      testServiceName,
		NegType:   negType,
		PortTuple: negtypes.SvcPortTuple{
			Port:       80,
			TargetPort: "8080",
		},
		NegName: negName,
	}

	var mode negtypes.EndpointsCalculatorMode
	if negType == negtypes.VmIpEndpointType {
		if customNEGName != "" {
			svcPort.NegName = customNEGName
		} else {
			svcPort.NegName = testL4NegName
		}
		svcPort.PortTuple.Port = 0
		svcPort.PortTuple.TargetPort = ""
		svcPort.PortTuple.Name = string(negtypes.VmIpEndpointType)
		mode = negtypes.L4LocalMode
		svcPort.EpCalculatorMode = mode
		svcPort.IncludeDrainNodesL4Local = testContext.IncludeDrainNodesL4Local
	}

	// TODO(freehan): use real readiness reflector
	reflector := &readiness.NoopReflector{}
	nodeInformer := zonegetter.FakeNodeInformer()
	zonegetter.PopulateFakeNodeInformer(nodeInformer, false)
	fakeZoneGetter, err := zonegetter.NewFakeZoneGetter(nodeInformer, nodeTopologyInformer, defaultTestSubnetURL, false)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to initialize zone getter: %v", err)
	}

	negNamer := testContext.NegNamer
	if svcPort.NegType == negtypes.VmIpEndpointType {
		negNamer = testContext.L4Namer
	}

	handler := negstatushandler.NewSvcNegStatusHandler(
		testContext.SvcNegClient,
		testContext.SvcNegInformer.GetIndexer(),
		svcPort.Namespace,
		svcPort.NegName,
		netInfo,
		fakeZoneGetter,
		testContext.NegMetrics,
		klog.TODO(),
	)
	statusReporter := negstatushandler.NewTestSvcNegStatusHandler(handler)

	negsyncer := NewTransactionSyncer(svcPort,
		record.NewFakeRecorder(100),
		fakeGCE,
		fakeZoneGetter,
		testContext.PodInformer.GetIndexer(),
		testContext.ServiceInformer.GetIndexer(),
		testContext.EndpointSliceInformer.GetIndexer(),
		testContext.NodeInformer.GetIndexer(),
		statusReporter,
		reflector,
		GetEndpointsCalculator(testContext.PodInformer.GetIndexer(), testContext.NodeInformer.GetIndexer(), testContext.ServiceInformer.GetIndexer(),
			fakeZoneGetter, svcPort, mode, klog.TODO(), testContext.EnableDualStackNEG, testContext.EnableIPv6NodeNEGEndpoints, metricscollector.FakeSyncerMetrics(), &network.NetworkInfo{IsDefault: true, SubnetworkURL: test.DefaultTestSubnetURL}, negtypes.L4InternalLB, testContext.NegMetrics),
		string(kubeSystemUID),
		"https://container.googleapis.com/v1/projects/test-project/locations/us-central1/clusters/test-cluster",
		metricscollector.FakeSyncerMetrics(),
		customNEGName != "",
		true,
		klog.TODO(),
		labels.PodLabelPropagationConfig{},
		testContext.EnableDualStackNEG,
		netInfo,
		negNamer,
		testContext.NegMetrics,
	)
	transactionSyncer := negsyncer.(*syncer).core.(*transactionSyncer)
	indexers := map[string]cache.IndexFunc{
		endpointslices.EndpointSlicesByServiceIndex: endpointslices.EndpointSlicesByServiceFunc,
	}
	transactionSyncer.endpointSliceLister.AddIndexers(indexers)
	return negsyncer, transactionSyncer, nil
}

func generateTransaction(table networkEndpointTransactionTable, entry transactionEntry, initialIp net.IP, num int, instance string, targetPort string) {
	endpointSet := generateEndpointSet(initialIp, num, instance, targetPort)
	for _, encodedEndpoint := range endpointSet.List() {
		table.Put(encodedEndpoint, entry)
	}
}

func generateEndpointSet(initialIp net.IP, num int, instance string, targetPort string) negtypes.NetworkEndpointSet {
	ret, _ := generateEndpointSetAndMap(initialIp, num, instance, targetPort)
	return ret
}

func generateEndpointSetAndMap(initialIp net.IP, num int, instance string, targetPort string) (negtypes.NetworkEndpointSet, negtypes.EndpointPodMap) {
	retSet := negtypes.NewNetworkEndpointSet()
	retMap := negtypes.EndpointPodMap{}
	ip := initialIp.To4()
	for i := 1; i <= num; i++ {
		if i%256 == 0 {
			ip[2]++
		}
		ip[3]++

		endpoint := negtypes.NetworkEndpoint{IP: ip.String(), Node: instance, Port: targetPort}
		retSet.Insert(endpoint)
		retMap[endpoint] = types.NamespacedName{Namespace: testServiceNamespace, Name: fmt.Sprintf("pod-%s-%d", instance, i)}
	}
	return retSet, retMap
}

func generateEndpointPodLabelMap(endpointSet map[string]negtypes.NetworkEndpointSet, podLabelMap labels.PodLabelMap) labels.EndpointPodLabelMap {
	endpointPodLabelMap := labels.EndpointPodLabelMap{}
	for _, endpoints := range endpointSet {
		for endpoint := range endpoints {
			endpointPodLabelMap[endpoint] = podLabelMap
		}
	}
	return endpointPodLabelMap
}

func unionEndpointMap(m1, m2 negtypes.EndpointPodMap) negtypes.EndpointPodMap {
	for k, v := range m2 {
		m1[k] = v
	}
	return m1
}

func generateEndpointBatch(endpointSet negtypes.NetworkEndpointSet, endpointPodLabelMap labels.EndpointPodLabelMap) map[negtypes.NetworkEndpoint]*composite.NetworkEndpoint {
	ret, _ := makeEndpointBatch(endpointSet, negtypes.VmIpPortEndpointType, endpointPodLabelMap, klog.TODO())
	return ret
}

type testSyncer struct {
	*syncer
	SyncCount int
}

func (s *testSyncer) Sync() bool {
	s.SyncCount++
	return s.syncer.Sync()
}

type testRetryHandler struct {
	ts         *testSyncer
	RetryCount int
	ResetCount int
}

func (r *testRetryHandler) Retry() error {
	r.RetryCount++
	r.ts.Sync()
	return nil
}

func (r *testRetryHandler) Reset() {
	r.ResetCount++
}

// negMeta references a GCE NEG resource
type negMeta struct {
	SyncerKey negtypes.NegSyncerKey
	// Name is the name of the NEG
	Name string
	// Zone is the zone of the NEG resource
	Zone string
}

type testReflector struct {
	*readiness.NoopReflector
	keys     []negtypes.NegSyncerKey
	negNames []string

	pollMap map[negMeta]negtypes.EndpointPodMap
}

func (tr *testReflector) Flush() {
	tr.keys = []negtypes.NegSyncerKey{}
	tr.negNames = []string{}
	tr.pollMap = make(map[negMeta]negtypes.EndpointPodMap)
}

func (tr *testReflector) CommitPods(syncerKey negtypes.NegSyncerKey, negName string, zone string, endpointMap negtypes.EndpointPodMap) {
	tr.keys = append(tr.keys, syncerKey)
	tr.negNames = append(tr.negNames, negName)
	key := negMeta{
		SyncerKey: syncerKey,
		Name:      negName,
		Zone:      zone,
	}
	tr.pollMap[key] = endpointMap
}

func validateTransactionTableEquality(t *testing.T, desc string, table, expectTable networkEndpointTransactionTable) {
	for _, key := range table.Keys() {
		expectEntry, ok := expectTable.Get(key)
		if !ok {
			t.Errorf("For test case %q, do not endpointSets key %q to exists", desc, key)
			continue
		}
		gotEntry, _ := table.Get(key)
		if !reflect.DeepEqual(expectEntry, gotEntry) {
			t.Errorf("For test case %q, expectEntry of key %q to be %v, but got %v", desc, key, expectEntry, gotEntry)
		}
	}

	// Check if there are missing entries that expected to exist in output
	for _, key := range expectTable.Keys() {
		_, ok := table.Get(key)
		if !ok {
			t.Errorf("For test case %q, endpointSets transaction key %q to exists, but got nil", desc, key)
			continue
		}
	}
}

// waitForTransactions waits for transactions to be completed
func waitForTransactions(syncer *transactionSyncer) error {
	return wait.PollImmediate(time.Microsecond, 5*time.Second, func() (bool, error) {
		if len(syncer.transactions.Keys()) == 0 {
			return true, nil
		}
		return false, nil
	})
}

// negObjectReferences returns objectReferences for NEG CRs from NEG Objects.
// The returned map uses the NEG selflink as a key and the NegObjRef as the value
func negObjectReferences(cloud negtypes.NetworkEndpointGroupCloud, state negv1beta1.NegState, zones sets.String, negName string) (map[string]negv1beta1.NegObjectReference, error) {
	negObjs := make(map[string]negv1beta1.NegObjectReference)
	for zone := range zones {
		neg, err := cloud.GetNetworkEndpointGroup(negName, zone, meta.VersionGA, klog.TODO())
		if err != nil {
			return nil, err
		}
		negRef := getNegObjectReference(neg, state)
		negObjs[neg.SelfLink] = negRef
	}
	return negObjs, nil
}

// getNegObjectReference returns objectReference for NEG CRs from NEG Object
func getNegObjectReference(neg *composite.NetworkEndpointGroup, negState negv1beta1.NegState) negv1beta1.NegObjectReference {
	negRef := negv1beta1.NegObjectReference{
		Id:                  fmt.Sprint(neg.Id),
		SelfLink:            neg.SelfLink,
		NetworkEndpointType: negv1beta1.NetworkEndpointType(neg.NetworkEndpointType),
	}
	if flags.F.EnableMultiSubnetClusterPhase1 {
		negRef.State = negState
		negRef.SubnetURL = neg.Subnetwork
	}
	return negRef
}

func getNegObjectReferences(negs []*composite.NetworkEndpointGroup, negState negv1beta1.NegState) []negv1beta1.NegObjectReference {
	var refs []negv1beta1.NegObjectReference
	for _, neg := range negs {
		refs = append(refs, getNegObjectReference(neg, negState))
	}
	return refs
}

// checks the NEG Description on the cloud NEG Object and verifies with expected
// description from the syncer.
func checkNegDescription(t *testing.T, syncer *transactionSyncer, desc string) {
	var expectedNEGDesc utils.NEGDescription
	if syncer.NegSyncerKey.IsBindingKey() {
		expectedNEGDesc = utils.BoundNEGDescription{
			ClusterURL: syncer.clusterURL,
			Namespace:  syncer.NegSyncerKey.Namespace,
			BackendRef: syncer.NegSyncerKey.Name,
		}
	} else {
		expectedNEGDesc = utils.StandardNEGDescription{
			ClusterUID:  syncer.kubeSystemUID,
			Namespace:   syncer.NegSyncerKey.Namespace,
			ServiceName: syncer.NegSyncerKey.Name,
			Port:        fmt.Sprint(syncer.NegSyncerKey.PortTuple.Port),
		}
	}
	matches, err := expectedNEGDesc.MatchesString(desc, syncer.NegSyncerKey.Name, "")
	if err != nil || !matches {
		t.Errorf("Unexpected neg description %s, expected %s, err: %v", desc, expectedNEGDesc.String(), err)
	}
}

// checkCondition looks for the condition of the specified type and validates it has the expectedStatus.
// It will also validate that the transition timestamp is updated as expected, which is specified by expectTransitionTSUpdate.
func checkCondition(t *testing.T, conditions []negv1beta1.Condition, conditionType string, previousTS metav1.Time, expectedStatus corev1.ConditionStatus, expectTransitionTSUpdate bool) metav1.Time {
	var condition negv1beta1.Condition
	found := false
	for _, c := range conditions {
		if c.Type == conditionType {
			found = true
			condition = c
			break
		}
	}

	if !found {
		t.Errorf("conditions did not include a condition for type %s", conditionType)
		return metav1.Time{}
	}

	if condition.Status != expectedStatus {
		t.Errorf("condition %s status should be set to %+v but was %+v", conditionType, expectedStatus, condition.Status)
	}

	if expectTransitionTSUpdate && !previousTS.Before(&condition.LastTransitionTime) {
		t.Errorf("condition %s LastTransitionTime should have been updated", conditionType)
	} else if !expectTransitionTSUpdate && !previousTS.Equal(&condition.LastTransitionTime) {
		t.Errorf("condition %s LastTransitionTime should not have been updated", conditionType)

	}

	if condition.Reason == "" {
		t.Errorf("condition %s cannot have an empty reason", conditionType)
	}

	if condition.Message == "" && expectedStatus != corev1.ConditionTrue {
		t.Errorf("condition %s cannot have an empty message", conditionType)
	} else if condition.Message != "" && expectedStatus == corev1.ConditionTrue {
		t.Errorf("condition %s should not have a message since status is ConditionTrue", conditionType)
	}
	return condition.LastTransitionTime
}

// createNegCR generates a NegCR with given neg name, and if statusPopulated is true, conditions are initialized in the ConditionTrue state
func createNegCR(testNegName string, creationTS metav1.Time, populateInitialized, populateSynced bool, negRefs []negv1beta1.NegObjectReference) *negv1beta1.ServiceNetworkEndpointGroup {

	neg := &negv1beta1.ServiceNetworkEndpointGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:              testNegName,
			Namespace:         testServiceNamespace,
			CreationTimestamp: creationTS,
		},
	}

	var conditions []negv1beta1.Condition
	if populateInitialized {
		conditions = append(conditions, negv1beta1.Condition{
			Type:               negv1beta1.Initialized,
			Status:             corev1.ConditionTrue,
			LastTransitionTime: creationTS,
			Reason:             negtypes.NegInitializationSuccessful,
		})
	}
	if populateSynced {
		conditions = append(conditions, negv1beta1.Condition{
			Type:               negv1beta1.Synced,
			Status:             corev1.ConditionTrue,
			LastTransitionTime: creationTS,
			Reason:             negtypes.NegInitializationSuccessful,
		})
	}

	neg.Status.Conditions = conditions
	neg.Status.NetworkEndpointGroups = negRefs

	return neg
}

// checkCRParams is to be used with checkNegCRWithParams
type checkCRParams struct {
	negCR                *negv1beta1.ServiceNetworkEndpointGroup //required
	previousLastSyncTime metav1.Time                             //required
	// previousZones contains all the active and inactive zones that previously existed. - optional
	// activeZones contains the current active zones - required
	// inactiveZones contains the current inactive zones - optional
	previousZones, activeZones, inactiveZones sets.String
	// previousSubnets are the subnets that existed during the last sync sync - optional
	// currentSubnets are the current subnets that exist. - required
	previousSubnets, currentSubnets              []nodetopologyv1.SubnetConfig
	expectPopulatedNegRefs, expectSyncTimeUpdate bool // required
	// subnetToNegName must include the default Subnet to default NEG name
	subnetToNegName map[nodetopologyv1.SubnetConfig]string // required
}

// checkNegCR validates the NegObjectReferences and the LastSyncTime.
// It will not validate the conditions fields but ensures at most 2 conditions exist.
// All fields in the params object are required when testing with multiple subnets
func checkNegCRWithParams(t *testing.T, cloud negtypes.NetworkEndpointGroupCloud, params checkCRParams) {
	t.Helper()
	if params.expectSyncTimeUpdate && !params.previousLastSyncTime.Before(&params.negCR.Status.LastSyncTime) {
		t.Errorf("Expected Neg CR to have an updated LastSyncTime")
	} else if !params.expectSyncTimeUpdate && !params.negCR.Status.LastSyncTime.IsZero() && !params.previousLastSyncTime.Equal(&params.negCR.Status.LastSyncTime) {
		t.Errorf("Expected Neg CR to not have an updated LastSyncTime")
	}

	var expectedNegRefs map[string]negv1beta1.NegObjectReference
	if params.expectPopulatedNegRefs {
		expectedNegRefs = generateExpectedNegObjReferences(t, cloud, params.previousSubnets, params.currentSubnets, params.previousZones, params.activeZones, params.inactiveZones, params.subnetToNegName)
	}

	var foundNegObjs []string
	if len(params.negCR.Status.NetworkEndpointGroups) != len(expectedNegRefs) {
		t.Errorf("Expected Neg CR to have %d corresponding neg object references, but has %d", len(expectedNegRefs), len(params.negCR.Status.NetworkEndpointGroups))
	}

	for _, negObj := range params.negCR.Status.NetworkEndpointGroups {
		if expectedObj, ok := expectedNegRefs[negObj.SelfLink]; ok {
			foundNegObjs = append(foundNegObjs, negObj.SelfLink)
			if negObj != expectedObj {
				t.Errorf("Expected Neg Object %+v to be %+v", negObj, expectedObj)
			}
		} else {
			t.Errorf("Unexpected neg object in Neg CR: %+v", negObj)
		}
	}

	if len(foundNegObjs) != len(expectedNegRefs) {
		t.Errorf("Expected to have %d neg objects, but only found these negs %+v ", len(expectedNegRefs), foundNegObjs)
	}

	if len(params.negCR.Status.Conditions) > 2 {
		t.Errorf("Expected to have at most 2 conditions, found %d", len(params.negCR.Status.Conditions))
	}
}

// checkNegCR validates the NegObjectReferences and the LastSyncTime. It will not validate the
// conditions fields but ensures at most 2 conditions exist. checkNegCR should only be used when
// only the default subnet is used. The NegObjRefs will be validated that NEGs exist in all
// provided zones and that those in the active zones are in the ACTIVE state while those in the
// inactive zones are in the INACTIVE state.
func checkNegCR(t *testing.T, negCR *negv1beta1.ServiceNetworkEndpointGroup, previousLastSyncTime metav1.Time, activeZones, inactiveZones sets.String, expectPopulatedNegRefs, expectSyncTimeUpdate bool, cloud negtypes.NetworkEndpointGroupCloud) {
	t.Helper()

	defaultSubnet, err := nodetopology.SubnetConfigFromSubnetURL(cloud.SubnetworkURL())
	if err != nil {
		t.Fatal("failed to generate the default subnet config from subnetwork url")
	}

	defaultSubnetConfig := []nodetopologyv1.SubnetConfig{defaultSubnet}
	subnetToNegName := map[nodetopologyv1.SubnetConfig]string{
		defaultSubnet: negCR.Name,
	}

	params := checkCRParams{
		negCR:                  negCR,
		previousLastSyncTime:   previousLastSyncTime,
		activeZones:            activeZones,
		inactiveZones:          inactiveZones,
		currentSubnets:         defaultSubnetConfig,
		expectPopulatedNegRefs: expectPopulatedNegRefs,
		expectSyncTimeUpdate:   expectSyncTimeUpdate,
		subnetToNegName:        subnetToNegName,
	}

	checkNegCRWithParams(t, cloud, params)
}

// generateExpectedNegObjReferences generates expected refs as follows
//   - NEGs from subnets that are in the originalSubnet but not in the current subnet are marked TO_BE_DELETED
//   - NEGs in inactive zones from current subnets are marked as INACTIVE
//   - NEGs in active zones from current subnets are marked as ACTIVE
func generateExpectedNegObjReferences(t *testing.T, cloud negtypes.NetworkEndpointGroupCloud, originalSubnets, currentSubnets []nodetopologyv1.SubnetConfig, originalZones, activeZones, inactiveZones sets.String, subnetToNegName map[nodetopologyv1.SubnetConfig]string) map[string]negv1beta1.NegObjectReference {
	t.Helper()

	expectedNegRefs := make(map[string]negv1beta1.NegObjectReference)
	originalSubnetMap := map[nodetopologyv1.SubnetConfig]struct{}{}
	// use the original subnets, original zones -> mark all as to be deleted
	for _, subnetConfig := range originalSubnets {
		negName := subnetToNegName[subnetConfig]
		ret, err := negObjectReferences(cloud, negv1beta1.ToBeDeletedState, originalZones, negName)
		if err != nil {
			t.Fatalf("Failed to get negObjRef: %v", err)
		}
		for k, v := range ret {
			expectedNegRefs[k] = v
		}
		originalSubnetMap[subnetConfig] = struct{}{}
	}

	// use current subnets inactive zones -> mark as inactive
	for _, subnetConfig := range currentSubnets {
		negName := subnetToNegName[subnetConfig]
		if _, exists := originalSubnetMap[subnetConfig]; exists {
			// If the subnet is new, then the NEGs should not be created in the inactive state
			ret, err := negObjectReferences(cloud, negv1beta1.InactiveState, inactiveZones, negName)
			if err != nil {
				t.Fatalf("Failed to get negObjRef: %v", err)
			}
			for k, v := range ret {
				expectedNegRefs[k] = v
			}
		}

		ret, err := negObjectReferences(cloud, negv1beta1.ActiveState, activeZones, negName)
		if err != nil {
			t.Fatalf("Failed to get negObjRef: %v", err)
		}
		for k, v := range ret {
			expectedNegRefs[k] = v
		}
	}

	return expectedNegRefs
}

func addFakeNodeWithSubnet(zg *zonegetter.ZoneGetter, nodeIndexer cache.Indexer, name, zone, subnet string) error {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				utils.LabelNodeSubnet: subnet,
			},
		},
		Spec: corev1.NodeSpec{
			ProviderID: fmt.Sprintf("gce://foo-project/%s/%s", zone, name),
			PodCIDR:    "10.100.99.0/24",
		},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{
				{
					Type:   corev1.NodeReady,
					Status: corev1.ConditionTrue,
				},
			},
		},
	}
	if err := nodeIndexer.Add(node); err != nil {
		return err
	}
	return zonegetter.AddFakeNode(zg, node)
}

func createAndAddMockSvcNEG(t *testing.T, s *transactionSyncer) {
	t.Helper()
	neg := &negv1beta1.ServiceNetworkEndpointGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      s.NegName,
			Namespace: testServiceNamespace,
		},
	}
	testStatusHandler := s.statusHandler.(*negstatushandler.TestSvcNegStatusHandler)
	_, err := testStatusHandler.SvcNEGClient().NetworkingV1beta1().ServiceNetworkEndpointGroups(testServiceNamespace).Create(context.Background(), neg, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("Failed to create SvcCRD: %v", err)
	}
	err = testStatusHandler.SvcNEGLister().Add(neg)
	if err != nil {
		t.Fatalf("Failed to add SvcCRD to lister: %v", err)
	}
}

// seedInitializedSvcNEG creates the default zonal NEGs in fakeCloud, registers
// an Initialized SvcNEG CR so ReportSyncStatus does not request initialization,
// and marks s as started and initialized.
func seedInitializedSvcNEG(t *testing.T, fakeCloud negtypes.NetworkEndpointGroupCloud, s *transactionSyncer) {
	t.Helper()
	var objRefs []negv1beta1.NegObjectReference
	for _, zone := range []string{negtypes.TestZone1, negtypes.TestZone2, negtypes.TestZone4} {
		if err := fakeCloud.CreateNetworkEndpointGroup(&composite.NetworkEndpointGroup{Name: s.NegName, Version: meta.VersionGA}, zone, klog.TODO()); err != nil {
			t.Fatalf("CreateNetworkEndpointGroup(%q, %q) = %v, want nil", s.NegName, zone, err)
		}
		neg, err := fakeCloud.GetNetworkEndpointGroup(s.NegName, zone, meta.VersionGA, klog.TODO())
		if err != nil {
			t.Fatalf("GetNetworkEndpointGroup(%q, %q) = %v, want nil", s.NegName, zone, err)
		}
		objRefs = append(objRefs, negv1beta1.NegObjectReference{SelfLink: neg.SelfLink})
	}
	svcNEG := &negv1beta1.ServiceNetworkEndpointGroup{
		ObjectMeta: metav1.ObjectMeta{Name: s.NegName, Namespace: testServiceNamespace},
		Status: negv1beta1.ServiceNetworkEndpointGroupStatus{
			NetworkEndpointGroups: objRefs,
			Conditions:            []negv1beta1.Condition{{Type: negv1beta1.Initialized, Status: corev1.ConditionTrue}},
		},
	}
	statusHandler := s.statusHandler.(*negstatushandler.TestSvcNegStatusHandler)
	if _, err := statusHandler.SvcNEGClient().NetworkingV1beta1().ServiceNetworkEndpointGroups(testServiceNamespace).Create(context.Background(), svcNEG, metav1.CreateOptions{}); err != nil {
		t.Fatalf("failed to create SvcNEG: %v", err)
	}
	if err := statusHandler.SvcNEGLister().Add(svcNEG); err != nil {
		t.Fatalf("failed to add SvcNEG to lister: %v", err)
	}
	s.needInit = false
	(s.syncer.(*syncer)).stopped = false
}

// TestNEGPreprovisioningTransition tests the complete lifecycle transition of NEG pre-provisioning:
//  1. Starts with a "usual" annotation (workload-only zones). Verifies that NEGs are only created in zones
//     with workload nodes (zone1) and marked as ActiveState in the NEG CR.
//  2. Transitions to "pre-provisioning" by adding "zone2" explicitly to the zones annotation. Verifies that
//     the NEG in the pre-provisioned zone2 is successfully created in the cloud and its NEG CR status is ActiveState.
//  3. Transitions back to "usual" by removing pre-provisioning zones annotation. Verifies that the active workload
//     NEG in zone1 remains in ActiveState, while the pre-provisioned NEG in zone2 transitions cleanly to InactiveState
//     in the NEG CR status as expected.
func TestNEGPreprovisioningTransition(t *testing.T) {
	testNetwork := cloud.ResourcePath("network", &meta.Key{Name: "test-network"})
	fakeCloud := negtypes.NewFakeNetworkEndpointGroupCloud(defaultTestSubnetURL, testNetwork)
	testNegType := negtypes.VmIpPortEndpointType

	prevEnableMultiSubnetClusterPhase1 := flags.F.EnableMultiSubnetClusterPhase1
	prevNodeTopologyCRName := flags.F.NodeTopologyCRName
	prevEnableNEGPreprovisioning := flags.F.EnableNEGPreprovisioning
	defer func() {
		flags.F.EnableMultiSubnetClusterPhase1 = prevEnableMultiSubnetClusterPhase1
		flags.F.NodeTopologyCRName = prevNodeTopologyCRName
		flags.F.EnableNEGPreprovisioning = prevEnableNEGPreprovisioning
	}()
	flags.F.EnableMultiSubnetClusterPhase1 = true
	flags.F.NodeTopologyCRName = "default"
	flags.F.EnableNEGPreprovisioning = true

	_, ts, err := newTestTransactionSyncer(fakeCloud, testNegType, "")
	if err != nil {
		t.Fatalf("failed to initialize transaction syncer: %v", err)
	}

	// Clear pre-populated nodes in zone1, zone2, zone4 from zoneGetter
	zonegetter.DeleteFakeNodesInZone(t, negtypes.TestZone1, ts.topologyProvider.(*zonegetter.ZoneGetter))
	zonegetter.DeleteFakeNodesInZone(t, negtypes.TestZone2, ts.topologyProvider.(*zonegetter.ZoneGetter))
	zonegetter.DeleteFakeNodesInZone(t, negtypes.TestZone4, ts.topologyProvider.(*zonegetter.ZoneGetter))

	// Mock the zoneGetter to return only zone1 (TestZone1)
	err = zonegetter.AddFakeNodes(ts.topologyProvider.(*zonegetter.ZoneGetter), negtypes.TestZone1, "node-1")
	if err != nil {
		t.Fatalf("failed to add fake node: %v", err)
	}

	// Setup Service with usual annotation
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ts.Name,
			Namespace: ts.Namespace,
			Annotations: map[string]string{
				negannotation.NEGAnnotationKey: `{"exposed_ports":{"80":{}}}`,
			},
		},
	}
	ts.serviceLister.Add(svc)

	svcNegClient := ts.statusHandler.(*negstatushandler.TestSvcNegStatusHandler).SvcNEGClient()
	svcNegLister := ts.statusHandler.(*negstatushandler.TestSvcNegStatusHandler).SvcNEGLister()

	// Create initial empty NEG CR
	origCR := createNegCR(ts.NegName, metav1.Now(), true, true, []negv1beta1.NegObjectReference{})
	svcNeg, err := svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(ts.Namespace).Create(context.Background(), origCR, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("Failed to create test NEG CR: %v", err)
	}
	svcNegLister.Add(svcNeg)

	// Step 1: Sync Usual Annotation (should only create NEG in zone1)
	_, err = ts.ensureNetworkEndpointGroups()
	if err != nil {
		t.Fatalf("ensureNetworkEndpointGroups (usual) failed: %v", err)
	}

	ret, _ := ts.cloud.AggregatedListNetworkEndpointGroup(ts.NegSyncerKey.GetAPIVersion(), klog.TODO())
	actualZones := sets.NewString()
	for key := range ret {
		actualZones.Insert(key.Zone)
	}
	if !actualZones.Equal(sets.NewString("zone1")) {
		t.Errorf("Step 1: expected NEG created in zone1, but got actual zones: %v", actualZones.List())
	}

	// Update NEG CR status
	neg1, err := ts.cloud.GetNetworkEndpointGroup(ts.NegSyncerKey.NegName, negtypes.TestZone1, meta.VersionGA, klog.TODO())
	if err != nil {
		t.Fatalf("Failed to get NEG in zone1: %v", err)
	}
	err = ts.statusHandler.ReportStatus([]*composite.NetworkEndpointGroup{neg1}, nil)
	if err != nil {
		t.Fatalf("Failed to report status (Step 1): %v", err)
	}

	negCR, _ := svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(ts.Namespace).Get(context.Background(), ts.NegName, metav1.GetOptions{})
	if len(negCR.Status.NetworkEndpointGroups) != 1 || negCR.Status.NetworkEndpointGroups[0].State != negv1beta1.ActiveState {
		t.Errorf("Step 1: expected NEG CR to have 1 active ref, got status: %+v", negCR.Status)
	}
	svcNegLister.Update(negCR)

	// Step 2: Transition to Pre-provisioning (zones=["zone2"])
	svc.Annotations[negannotation.NEGAnnotationKey] = `{"exposed_ports":{"80":{}},"zones":["zone2"]}`
	ts.serviceLister.Update(svc)

	_, err = ts.ensureNetworkEndpointGroups()
	if err != nil {
		t.Fatalf("ensureNetworkEndpointGroups (pre-provisioning) failed: %v", err)
	}

	ret, _ = ts.cloud.AggregatedListNetworkEndpointGroup(ts.NegSyncerKey.GetAPIVersion(), klog.TODO())
	actualZones = sets.NewString()
	for key := range ret {
		actualZones.Insert(key.Zone)
	}
	if !actualZones.Equal(sets.NewString("zone1", "zone2")) {
		t.Errorf("Step 2: expected NEGs created in zone1 and zone2, but got actual zones: %v", actualZones.List())
	}

	// Update NEG CR status
	neg2, err := ts.cloud.GetNetworkEndpointGroup(ts.NegSyncerKey.NegName, negtypes.TestZone2, meta.VersionGA, klog.TODO())
	if err != nil {
		t.Fatalf("Failed to get NEG in zone2: %v", err)
	}
	err = ts.statusHandler.ReportStatus([]*composite.NetworkEndpointGroup{neg1, neg2}, nil)
	if err != nil {
		t.Fatalf("Failed to report status (Step 2): %v", err)
	}

	negCR, _ = svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(ts.Namespace).Get(context.Background(), ts.NegName, metav1.GetOptions{})
	if len(negCR.Status.NetworkEndpointGroups) != 2 ||
		negCR.Status.NetworkEndpointGroups[0].State != negv1beta1.ActiveState ||
		negCR.Status.NetworkEndpointGroups[1].State != negv1beta1.ActiveState {
		t.Errorf("Step 2: expected NEG CR to have 2 active refs, got status: %+v", negCR.Status)
	}
	svcNegLister.Update(negCR)

	// Step 3: Transition Back to Usual Annotation (removing pre-provisioning)
	svc.Annotations[negannotation.NEGAnnotationKey] = `{"exposed_ports":{"80":{}}}`
	ts.serviceLister.Update(svc)

	_, err = ts.ensureNetworkEndpointGroups()
	if err != nil {
		t.Fatalf("ensureNetworkEndpointGroups (transition back) failed: %v", err)
	}

	// Update NEG CR status. Since zone2 NEG is no longer in targeted zones, we only pass neg1 as active
	err = ts.statusHandler.ReportStatus([]*composite.NetworkEndpointGroup{neg1}, nil)
	if err != nil {
		t.Fatalf("Failed to report status (Step 3): %v", err)
	}

	negCR, _ = svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(ts.Namespace).Get(context.Background(), ts.NegName, metav1.GetOptions{})

	foundActiveZone1 := false
	foundInactiveZone2 := false
	for _, ref := range negCR.Status.NetworkEndpointGroups {
		id, _ := cloud.ParseResourceURL(ref.SelfLink)
		if id.Key.Zone == negtypes.TestZone1 && ref.State == negv1beta1.ActiveState {
			foundActiveZone1 = true
		}
		if id.Key.Zone == negtypes.TestZone2 && ref.State == negv1beta1.InactiveState {
			foundInactiveZone2 = true
		}
	}

	if !foundActiveZone1 {
		t.Errorf("Step 3: expected NEG in zone1 to be ActiveState, got status: %+v", negCR.Status)
	}
	if !foundInactiveZone2 {
		t.Errorf("Step 3: expected NEG in zone2 to be InactiveState, got status: %+v", negCR.Status)
	}
}

func TestListTargetZonesPerSubnet(t *testing.T) {
	testNetwork := cloud.ResourcePath("network", &meta.Key{Name: "test-network"})
	fakeCloud := negtypes.NewFakeNetworkEndpointGroupCloud(defaultTestSubnetURL, testNetwork)
	testNegType := negtypes.VmIpPortEndpointType

	prevEnableMultiSubnetClusterPhase1 := flags.F.EnableMultiSubnetClusterPhase1
	prevNodeTopologyCRName := flags.F.NodeTopologyCRName
	prevEnableNEGPreprovisioning := flags.F.EnableNEGPreprovisioning
	defer func() {
		flags.F.EnableMultiSubnetClusterPhase1 = prevEnableMultiSubnetClusterPhase1
		flags.F.NodeTopologyCRName = prevNodeTopologyCRName
		flags.F.EnableNEGPreprovisioning = prevEnableNEGPreprovisioning
	}()
	flags.F.EnableMultiSubnetClusterPhase1 = true
	flags.F.NodeTopologyCRName = "default"
	flags.F.EnableNEGPreprovisioning = true

	_, ts, err := newTestTransactionSyncer(fakeCloud, testNegType, "")
	if err != nil {
		t.Fatalf("failed to initialize transaction syncer: %v", err)
	}

	// Mock the zoneGetter to return only zone1 (TestZone1)
	zonegetter.DeleteFakeNodesInZone(t, negtypes.TestZone2, ts.topologyProvider.(*zonegetter.ZoneGetter))
	zonegetter.DeleteFakeNodesInZone(t, negtypes.TestZone4, ts.topologyProvider.(*zonegetter.ZoneGetter))

	// Setup Service with preprovisioning annotation for zone2
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ts.Name,
			Namespace: ts.Namespace,
			Annotations: map[string]string{
				negannotation.NEGAnnotationKey: `{"exposed_ports":{"80":{}},"zones":["zone2"]}`,
			},
		},
	}
	ts.serviceLister.Add(svc)

	// Case 1: Standard NEG Syncer (IsBindingKey() == false).
	// Pre-provisioning zones from the service annotation SHOULD be merged into zonesPerSubnet.
	ts.NegSyncerKey.NEGBindingName = ""
	zonesMap, err := ts.listTargetZonesPerSubnet()
	if err != nil {
		t.Fatalf("listTargetZonesPerSubnet failed for standard syncer: %v", err)
	}
	expectedStandardZones := sets.New("zone1", "zone2")
	if !zonesMap[defaultTestSubnet].Equal(expectedStandardZones) {
		t.Errorf("listTargetZonesPerSubnet() for standard syncer = %v, expected %v", zonesMap[defaultTestSubnet].UnsortedList(), expectedStandardZones.UnsortedList())
	}

	// Case 2: NEGBinding Syncer (IsBindingKey() == true).
	// Pre-provisioning zones from the service annotation MUST NOT be merged, returning only zones from topologyProvider.
	ts.NegSyncerKey.NEGBindingName = "test-neg-binding"
	zonesMapBinding, err := ts.listTargetZonesPerSubnet()
	if err != nil {
		t.Fatalf("listTargetZonesPerSubnet failed for NEGBinding syncer: %v", err)
	}
	expectedBindingZones := sets.New("zone1")
	if !zonesMapBinding[defaultTestSubnet].Equal(expectedBindingZones) {
		t.Errorf("listTargetZonesPerSubnet() for NEGBinding syncer = %v, expected %v", zonesMapBinding[defaultTestSubnet].UnsortedList(), expectedBindingZones.UnsortedList())
	}
}

func TestSyncNEGsPartialFailure(t *testing.T) {
	testCases := []struct {
		desc              string
		negType           negtypes.NetworkEndpointType
		negName           string
		gceEpType         string
		expectedEndpoints negtypes.NetworkEndpointSet
	}{
		{
			desc:      "L4 VM_IP NEG",
			negType:   negtypes.VmIpEndpointType,
			negName:   testL4NegName,
			gceEpType: "GCE_VM_IP",
			expectedEndpoints: negtypes.NewNetworkEndpointSet(
				negtypes.NetworkEndpoint{IP: "1.2.3.1", Node: negtypes.TestInstance1},
				negtypes.NetworkEndpoint{IP: "1.2.3.2", Node: negtypes.TestInstance2},
			),
		},
		{
			desc:      "L7 VM_IP_PORT NEG",
			negType:   negtypes.VmIpPortEndpointType,
			negName:   testNegName,
			gceEpType: "GCE_VM_IP_PORT",
			expectedEndpoints: negtypes.NewNetworkEndpointSet(
				negtypes.NetworkEndpoint{IP: "10.100.1.1", Node: negtypes.TestInstance1, Port: "80"},
				negtypes.NetworkEndpoint{IP: "10.100.1.2", Node: negtypes.TestInstance1, Port: "80"},
				negtypes.NetworkEndpoint{IP: "10.100.1.3", Node: negtypes.TestInstance1, Port: "80"},
				negtypes.NetworkEndpoint{IP: "10.100.1.4", Node: negtypes.TestInstance1, Port: "80"},
				negtypes.NetworkEndpoint{IP: "10.100.2.1", Node: negtypes.TestInstance2, Port: "80"},
			),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			nodeInformer := zonegetter.FakeNodeInformer()
			zonegetter.PopulateFakeNodeInformer(nodeInformer, false)
			fakeGCE := gce.NewFakeGCECloud(test.DefaultTestClusterValues())
			negtypes.MockNetworkEndpointAPIs(fakeGCE)
			fakeCloud := negtypes.NewAdapter(fakeGCE, negtypes.NewTestContext().NegMetrics)

			// Create initial NEGs in GCE (both Zone1 and Zone2)
			fakeCloud.CreateNetworkEndpointGroup(&composite.NetworkEndpointGroup{Name: tc.negName, Version: meta.VersionGA, NetworkEndpointType: tc.gceEpType}, negtypes.TestZone1, klog.TODO())
			fakeCloud.CreateNetworkEndpointGroup(&composite.NetworkEndpointGroup{Name: tc.negName, Version: meta.VersionGA, NetworkEndpointType: tc.gceEpType}, negtypes.TestZone2, klog.TODO())

			// Build SvcNEG CR
			crEpType := negv1beta1.VmIpPortEndpointType
			if tc.negType == negtypes.VmIpEndpointType {
				crEpType = negv1beta1.VmIpEndpointType
			}
			neg1, _ := fakeCloud.GetNetworkEndpointGroup(tc.negName, negtypes.TestZone1, meta.VersionGA, klog.TODO())
			neg2, _ := fakeCloud.GetNetworkEndpointGroup(tc.negName, negtypes.TestZone2, meta.VersionGA, klog.TODO())
			objRefs := []negv1beta1.NegObjectReference{
				{SelfLink: neg1.SelfLink, SubnetURL: defaultTestSubnetURL, NetworkEndpointType: crEpType},
				{SelfLink: neg2.SelfLink, SubnetURL: defaultTestSubnetURL, NetworkEndpointType: crEpType},
			}

			svcNegCR := &negv1beta1.ServiceNetworkEndpointGroup{
				ObjectMeta: metav1.ObjectMeta{
					Name:      tc.negName,
					Namespace: testServiceNamespace,
				},
				Status: negv1beta1.ServiceNetworkEndpointGroupStatus{
					NetworkEndpointGroups: objRefs,
				},
			}

			testContext := negtypes.NewTestContext()
			testContext.NodeInformer = nodeInformer

			// Add Service to lister. Important for L7 endpoints calculator.
			testContext.ServiceInformer.GetIndexer().Add(&corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testServiceName,
					Namespace: testServiceNamespace,
				},
				Spec: corev1.ServiceSpec{
					Selector: map[string]string{
						"run": "foo",
					},
					Ports: []corev1.ServicePort{
						{
							Name:       "",
							Port:       80,
							TargetPort: intstr.FromInt(80), // match port in getDefaultEndpointSlices
						},
					},
				},
			})

			_, s, err := newTestTransactionSyncerWithCustomContext(fakeCloud, tc.negType, "", testContext)
			if err != nil {
				t.Fatalf("failed to initialize transaction syncer: %v", err)
			}
			s.needInit = false

			for _, eps := range getDefaultEndpointSlices() {
				s.endpointSliceLister.Add(eps)
			}
			addPodsToLister(s.podLister, getDefaultEndpointSlices())

			testStatusHandler := s.statusHandler.(*negstatushandler.TestSvcNegStatusHandler)
			_, err = testStatusHandler.SvcNEGClient().NetworkingV1beta1().ServiceNetworkEndpointGroups(testServiceNamespace).Create(context.Background(), svcNegCR, metav1.CreateOptions{})
			if err != nil {
				t.Fatalf("Failed to create SvcCRD: %v", err)
			}
			err = testStatusHandler.SvcNEGLister().Add(svcNegCR)
			if err != nil {
				t.Fatalf("Failed to add SvcCRD to lister: %v", err)
			}

			(s.syncer.(*syncer)).stopped = false

			// Mock GCE to fail for Zone2 Get
			(fakeGCE.Compute().(*cloud.MockGCE)).MockNetworkEndpointGroups.GetHook = func(ctx context.Context, key *meta.Key, m *cloud.MockNetworkEndpointGroups, options ...cloud.Option) (bool, *compute.NetworkEndpointGroup, error) {
				if key.Zone == negtypes.TestZone2 {
					return true, nil, fmt.Errorf("mock error for zone %s", key.Zone)
				}
				return false, nil, nil
			}

			// syncInternal should return error
			err = s.syncInternal()
			if err == nil {
				t.Errorf("syncInternal returned nil, expected error")
			}

			// Wait for the syncer attach/detach goroutines to finish
			if err := waitForTransactions(s); err != nil {
				t.Errorf("waitForTransactions() got %v, want nil", err)
			}

			// Verify that endpoints were attached in Zone1.
			endpoints, err := s.cloud.ListNetworkEndpoints(tc.negName, negtypes.TestZone1, false, meta.VersionGA, klog.TODO())
			if err != nil {
				t.Fatalf("failed to list endpoints in zone1: %v", err)
			}
			got := negtypes.NewNetworkEndpointSet()
			for _, ep := range endpoints {
				portStr := ""
				if ep.NetworkEndpoint.Port != 0 {
					portStr = strconv.Itoa(int(ep.NetworkEndpoint.Port))
				}
				got.Insert(negtypes.NetworkEndpoint{IP: ep.NetworkEndpoint.IpAddress, Node: ep.NetworkEndpoint.Instance, Port: portStr})
			}
			if !reflect.DeepEqual(tc.expectedEndpoints, got) {
				t.Errorf("endpoints in zone1 were not synced: got %+v,\n expected %+v", got, tc.expectedEndpoints)
			}

			// Verify that endpoints in Zone2 remain empty.
			// Disable hook to allow ListNetworkEndpoints to succeed (it calls Get internally in mock)
			(fakeGCE.Compute().(*cloud.MockGCE)).MockNetworkEndpointGroups.GetHook = nil
			endpointsZone2, err := s.cloud.ListNetworkEndpoints(tc.negName, negtypes.TestZone2, false, meta.VersionGA, klog.TODO())
			if err != nil {
				t.Fatalf("failed to list endpoints in zone2: %v", err)
			}
			if len(endpointsZone2) != 0 {
				t.Errorf("endpoints in zone2 were synced, expected empty: %+v", endpointsZone2)
			}
		})
	}
}

type errorInjectingNEGCloud struct {
	negtypes.NetworkEndpointGroupCloud
	getNEGErrZones sets.Set[string]
	listEPErrZones sets.Set[string]
}

func (c *errorInjectingNEGCloud) GetNetworkEndpointGroup(name string, zone string, version meta.Version, logger klog.Logger) (*composite.NetworkEndpointGroup, error) {
	if c.getNEGErrZones.Has(zone) {
		return nil, fmt.Errorf("mock GetNetworkEndpointGroup error for zone %s", zone)
	}
	return c.NetworkEndpointGroupCloud.GetNetworkEndpointGroup(name, zone, version, logger)
}

func (c *errorInjectingNEGCloud) ListNetworkEndpoints(name, zone string, showHealthStatus bool, version meta.Version, logger klog.Logger) ([]*composite.NetworkEndpointWithHealthStatus, error) {
	if c.listEPErrZones.Has(zone) {
		return nil, fmt.Errorf("mock ListNetworkEndpoints error for zone %s", zone)
	}
	return c.NetworkEndpointGroupCloud.ListNetworkEndpoints(name, zone, showHealthStatus, version, logger)
}

func TestEnsureNetworkEndpointGroupsForNEGBinding(t *testing.T) {
	// Save and restore flags
	oldEnableMultiSubnet := flags.F.EnableMultiSubnetClusterPhase1
	flags.F.EnableMultiSubnetClusterPhase1 = true
	defer func() {
		flags.F.EnableMultiSubnetClusterPhase1 = oldEnableMultiSubnet
	}()

	testNetwork := cloud.ResourcePath("network", &meta.Key{Name: "test-network"})
	testSubnetwork := defaultTestSubnetURL
	fakeCloud := negtypes.NewFakeNetworkEndpointGroupCloud(testSubnetwork, testNetwork)

	bindingName := "test-binding"
	namespace := "test-ns"
	subnetName := "default"
	negName := "neg-default"
	clusterURL := "https://container.googleapis.com/v1/projects/mock-project/locations/us-central1/clusters/test-cluster"

	otherSubnetwork := "https://www.googleapis.com/compute/v1/projects/mock-project/regions/test-region/subnetworks/other-subnet"

	testCases := []struct {
		desc                   string
		specZones              []string
		zone2Desc              string
		zone2Subnetwork        string
		zone2StatusSubnetURL   string
		extraStatusRefs        []negbindingv1beta1.StatusNegRef
		getNEGErrZones         sets.Set[string]
		listEPErrZones         sets.Set[string]
		attachEndpoints        bool
		attachEndpointsToZone1 bool
		addTransactions        bool
		expectOldInStatus      bool
		expectOldEnsured       bool
		expectedOldStatusRef   *negbindingv1beta1.StatusNegRef
		expectErr              bool
	}{
		{
			desc:              "Old NEG has endpoints, should keep in status",
			attachEndpoints:   true,
			addTransactions:   false,
			expectOldInStatus: true,
			expectOldEnsured:  true,
		},
		{
			desc:              "Old NEG has no endpoints and no transactions, should remove from status",
			attachEndpoints:   false,
			addTransactions:   false,
			expectOldInStatus: false,
			expectOldEnsured:  false,
		},
		{
			desc:              "Old NEG has no endpoints but has attach transactions, should keep in status",
			attachEndpoints:   false,
			addTransactions:   true,
			expectOldInStatus: true,
			expectOldEnsured:  true,
		},
		{
			desc:              "Failed target NEG has endpoints, should not be re-checked or kept in status",
			specZones:         []string{testZone1, testZone2},
			zone2Subnetwork:   otherSubnetwork,
			attachEndpoints:   true,
			expectOldInStatus: false,
			expectOldEnsured:  false,
			expectErr:         true,
		},
		{
			desc: "Same NEG referenced under multiple status subnets, should be checked at most once",
			extraStatusRefs: []negbindingv1beta1.StatusNegRef{
				{
					ResourceURL: cloud.NewNetworkEndpointGroupsResourceID("mock-project", testZone1, negName).SelfLink(meta.VersionAlpha),
					SubnetURL:   otherSubnetwork,
				},
			},
			attachEndpointsToZone1: true,
			expectOldInStatus:      false,
			expectOldEnsured:       false,
		},
		{
			desc: "Old NEG has invalid description, should remove from status without error",
			zone2Desc: utils.BoundNEGDescription{
				ClusterURL: "https://container.googleapis.com/v1/projects/mock-project/locations/us-central1/clusters/other-cluster",
				Namespace:  namespace,
				BackendRef: "svc-name",
			}.String(),
			attachEndpoints:   true,
			expectOldInStatus: false,
			expectOldEnsured:  false,
			expectErr:         false,
		},
		{
			desc:              "Old NEG has mismatched subnetwork, should remove from status without error",
			zone2Subnetwork:   otherSubnetwork,
			attachEndpoints:   true,
			expectOldInStatus: false,
			expectOldEnsured:  false,
			expectErr:         false,
		},
		{
			desc:                 "Old NEG in non-default subnet has non-404 Get error, should preserve in status with fallback subnet URL",
			zone2Subnetwork:      otherSubnetwork,
			zone2StatusSubnetURL: otherSubnetwork,
			getNEGErrZones:       sets.New(testZone2),
			expectOldInStatus:    true,
			expectOldEnsured:     false,
			expectedOldStatusRef: &negbindingv1beta1.StatusNegRef{
				ResourceURL: cloud.SelfLink(meta.VersionGA, "mock-project", "networkEndpointGroups", meta.ZonalKey(negName, testZone2)),
				SubnetURL:   otherSubnetwork,
			},
			expectErr: true,
		},
		{
			desc:              "Old NEG has non-404 ListNetworkEndpoints error, should preserve in status only and not as ensured",
			listEPErrZones:    sets.New(testZone2),
			expectOldInStatus: true,
			expectOldEnsured:  false,
			expectErr:         true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			fakeCloud = negtypes.NewFakeNetworkEndpointGroupCloud(testSubnetwork, testNetwork)

			fakeBindingClient := fakenegbinding.NewSimpleClientset()
			bindingInformer := informernegbinding.NewNetworkEndpointGroupBindingInformer(fakeBindingClient, "", 0, utils.NewNamespaceIndexer())

			specZones := tc.specZones
			if len(specZones) == 0 {
				specZones = []string{testZone1}
			}

			zone2StatusSubnetURL := tc.zone2StatusSubnetURL
			if zone2StatusSubnetURL == "" {
				zone2StatusSubnetURL = testSubnetwork
			}
			statusRefs := []negbindingv1beta1.StatusNegRef{
				{
					ResourceURL: cloud.NewNetworkEndpointGroupsResourceID("mock-project", testZone1, negName).SelfLink(meta.VersionAlpha),
					SubnetURL:   testSubnetwork,
				},
				{
					ResourceURL: cloud.NewNetworkEndpointGroupsResourceID("mock-project", testZone2, negName).SelfLink(meta.VersionAlpha),
					SubnetURL:   zone2StatusSubnetURL,
				},
			}
			statusRefs = append(statusRefs, tc.extraStatusRefs...)

			binding := &negbindingv1beta1.NetworkEndpointGroupBinding{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace,
					Name:      bindingName,
				},
				Spec: negbindingv1beta1.NetworkEndpointGroupBindingSpec{
					BackendRef: &negbindingv1beta1.BackendRefConfig{
						Kind: "Service",
						Name: "svc-name",
						Port: 80,
					},
					NetworkEndpointGroups: []negbindingv1beta1.SpecNegRef{
						{
							Name:   negName,
							Subnet: subnetName,
							Zones:  specZones,
						},
					},
				},
				Status: negbindingv1beta1.NetworkEndpointGroupBindingStatus{
					NetworkEndpointGroups: statusRefs,
				},
			}

			bindingInformer.GetIndexer().Add(binding)
			_, err := fakeBindingClient.NetworkingV1beta1().NetworkEndpointGroupBindings(namespace).Create(context.TODO(), binding, metav1.CreateOptions{})
			if err != nil {
				t.Fatalf("Failed to create NEGBinding: %v", err)
			}

			registry := &testNegBindingRegistry{
				owners: map[string]string{
					negName: fmt.Sprintf("%s/%s", namespace, bindingName),
				},
			}

			negMetrics := metrics.FakeNegMetrics()
			statusHandler := negstatushandler.NewNEGBindingStatusHandler(
				bindingName,
				namespace,
				fakeBindingClient,
				bindingInformer.GetIndexer(),
				negMetrics,
				registry,
				klog.TODO(),
			)

			boundDesc := utils.BoundNEGDescription{
				ClusterURL: clusterURL,
				Namespace:  namespace,
				BackendRef: "svc-name",
			}.String()

			err = fakeCloud.CreateNetworkEndpointGroup(&composite.NetworkEndpointGroup{
				Name:        negName,
				Network:     testNetwork,
				Subnetwork:  testSubnetwork,
				Description: boundDesc,
			}, testZone1, klog.TODO())
			if err != nil {
				t.Fatalf("Failed to create desired NEG: %v", err)
			}
			zone2Subnetwork := tc.zone2Subnetwork
			if zone2Subnetwork == "" {
				zone2Subnetwork = testSubnetwork
			}
			zone2Desc := tc.zone2Desc
			if zone2Desc == "" {
				zone2Desc = boundDesc
			}
			err = fakeCloud.CreateNetworkEndpointGroup(&composite.NetworkEndpointGroup{
				Name:        negName,
				Network:     testNetwork,
				Subnetwork:  zone2Subnetwork,
				Description: zone2Desc,
			}, testZone2, klog.TODO())
			if err != nil {
				t.Fatalf("Failed to create old NEG: %v", err)
			}

			if tc.attachEndpointsToZone1 {
				err = fakeCloud.AttachNetworkEndpoints(negName, testZone1, []*composite.NetworkEndpoint{
					{IpAddress: "10.0.0.1", Port: 80},
				}, meta.VersionAlpha, klog.TODO())
				if err != nil {
					t.Fatalf("Failed to attach endpoints to zone1: %v", err)
				}
			}
			if tc.attachEndpoints {
				err = fakeCloud.AttachNetworkEndpoints(negName, testZone2, []*composite.NetworkEndpoint{
					{IpAddress: "10.0.0.1", Port: 80},
				}, meta.VersionAlpha, klog.TODO())
				if err != nil {
					t.Fatalf("Failed to attach endpoints: %v", err)
				}
			}

			negSyncerKey := negtypes.NegSyncerKey{
				Namespace:      namespace,
				Name:           "svc-name",
				NegType:        negtypes.VmIpPortEndpointType,
				NEGBindingName: bindingName,
				NegName:        negName,
				PortTuple: negtypes.SvcPortTuple{
					Port:       80,
					TargetPort: "8080",
				},
			}

			negNamer := namer.NewNegBindingNamer(namespace, bindingName, bindingInformer.GetIndexer())

			topoProvider := &fakeTopologyProvider{
				subnets: []nodetopologyv1.SubnetConfig{
					{Name: subnetName, SubnetPath: testSubnetwork},
				},
				zones: map[string]sets.Set[string]{
					subnetName: sets.New(specZones...),
				},
			}

			cloudProvider := fakeCloud
			if tc.getNEGErrZones.Len() > 0 || tc.listEPErrZones.Len() > 0 {
				cloudProvider = &errorInjectingNEGCloud{
					NetworkEndpointGroupCloud: fakeCloud,
					getNEGErrZones:            tc.getNEGErrZones,
					listEPErrZones:            tc.listEPErrZones,
				}
			}

			syncer := &transactionSyncer{
				NegSyncerKey:         negSyncerKey,
				clusterURL:           clusterURL,
				statusHandler:        statusHandler,
				topologyProvider:     topoProvider,
				cloud:                cloudProvider,
				transactions:         NewTransactionTable(),
				logger:               klog.TODO().WithName("TestSyncer"),
				namer:                negNamer,
				customName:           false,
				networkInfo:          network.NetworkInfo{IsDefault: true, NetworkURL: testNetwork, SubnetworkURL: testSubnetwork},
				syncMetricsCollector: metricscollector.FakeSyncerMetrics(),
			}

			if tc.addTransactions {
				syncer.transactions.Put(negtypes.NetworkEndpoint{IP: "10.0.0.2", Port: "80"}, transactionEntry{
					Operation: attachOp,
					Subnet:    subnetName,
					Zone:      testZone2,
				})
			}

			initialChecked := sets.New[negZoneKey]()
			for _, z := range specZones {
				initialChecked.Insert(negZoneKey{negName: negName, zone: z})
			}
			ensuredOldNegs, statusOnlyOldNegs, _ := syncer.getNEGsToKeepInStatus(initialChecked)
			wantEnsuredLen := 0
			wantStatusOnlyLen := 0
			if tc.expectOldInStatus {
				if tc.expectOldEnsured {
					wantEnsuredLen = 1
				} else {
					wantStatusOnlyLen = 1
				}
			}
			if len(ensuredOldNegs) != wantEnsuredLen || len(statusOnlyOldNegs) != wantStatusOnlyLen {
				t.Errorf("getNEGsToKeepInStatus() = (%d ensured, %d statusOnly), want (%d ensured, %d statusOnly)", len(ensuredOldNegs), len(statusOnlyOldNegs), wantEnsuredLen, wantStatusOnlyLen)
			}

			ensuredSubnetZones, err := syncer.ensureNetworkEndpointGroups()
			if (err != nil) != tc.expectErr {
				t.Fatalf("ensureNetworkEndpointGroups() error = %v, expectErr %v", err, tc.expectErr)
			}

			expectedEnsuredZones := shared.ZonesPerSubnetMap{
				subnetName: sets.New(testZone1),
			}
			if tc.expectOldEnsured {
				oldSubnet := subnetName
				if tc.zone2StatusSubnetURL != "" {
					oldSubnetID, parseErr := cloud.ParseResourceURL(tc.zone2StatusSubnetURL)
					if parseErr != nil {
						t.Fatalf("Failed to parse zone2StatusSubnetURL: %v", parseErr)
					}
					oldSubnet = oldSubnetID.Key.Name
				}
				if _, ok := expectedEnsuredZones[oldSubnet]; !ok {
					expectedEnsuredZones[oldSubnet] = sets.New[string]()
				}
				expectedEnsuredZones[oldSubnet].Insert(testZone2)
			}
			if diff := cmp.Diff(expectedEnsuredZones, ensuredSubnetZones); diff != "" {
				t.Errorf("ensureNetworkEndpointGroups() ensuredSubnetZones mismatch (-want +got):\n%s", diff)
			}

			updatedBinding, err := fakeBindingClient.NetworkingV1beta1().NetworkEndpointGroupBindings(namespace).Get(context.TODO(), bindingName, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("Failed to get updated binding: %v", err)
			}

			expectedRefs := sets.New(negbindingv1beta1.StatusNegRef{
				ResourceURL: cloud.NewNetworkEndpointGroupsResourceID("mock-project", testZone1, negName).SelfLink(meta.VersionAlpha),
				SubnetURL:   testSubnetwork,
			})
			if tc.expectOldInStatus {
				if tc.expectedOldStatusRef != nil {
					expectedRefs.Insert(*tc.expectedOldStatusRef)
				} else {
					expectedRefs.Insert(negbindingv1beta1.StatusNegRef{
						ResourceURL: cloud.NewNetworkEndpointGroupsResourceID("mock-project", testZone2, negName).SelfLink(meta.VersionAlpha),
						SubnetURL:   testSubnetwork,
					})
				}
			}

			actualRefs := sets.New(updatedBinding.Status.NetworkEndpointGroups...)

			if len(updatedBinding.Status.NetworkEndpointGroups) != expectedRefs.Len() {
				t.Errorf("Expected %d status NEG entries, got %d: %+v", expectedRefs.Len(), len(updatedBinding.Status.NetworkEndpointGroups), updatedBinding.Status.NetworkEndpointGroups)
			}
			if !actualRefs.Equal(expectedRefs) {
				t.Errorf("Expected status NEGs to be %v, but got %v", expectedRefs.UnsortedList(), actualRefs.UnsortedList())
			}
		})
	}
}

func TestNEGBindingSyncerClusterURLValidation(t *testing.T) {
	oldEnableMultiSubnet := flags.F.EnableMultiSubnetClusterPhase1
	flags.F.EnableMultiSubnetClusterPhase1 = true
	defer func() {
		flags.F.EnableMultiSubnetClusterPhase1 = oldEnableMultiSubnet
	}()

	testNetwork := cloud.ResourcePath("network", &meta.Key{Name: "test-network"})
	testSubnetwork := defaultTestSubnetURL
	bindingName := "test-binding"
	namespace := "test-ns"
	subnetName := "default"
	negName := "neg-default"
	syncerClusterURL := "https://container.googleapis.com/v1/projects/mock-project/locations/us-central1/clusters/cluster-1"

	testCases := []struct {
		desc       string
		negDesc    string
		expectPass bool
	}{
		{
			desc: "matching cluster URL passes validation",
			negDesc: utils.BoundNEGDescription{
				ClusterURL: syncerClusterURL,
				Namespace:  namespace,
				BackendRef: "svc-name",
			}.String(),
			expectPass: true,
		},
		{
			desc: "mismatching cluster URL fails validation",
			negDesc: utils.BoundNEGDescription{
				ClusterURL: "https://container.googleapis.com/v1/projects/mock-project/locations/us-central1/clusters/other-cluster",
				Namespace:  namespace,
				BackendRef: "svc-name",
			}.String(),
			expectPass: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			fakeCloud := negtypes.NewFakeNetworkEndpointGroupCloud(testSubnetwork, testNetwork)
			fakeBindingClient := fakenegbinding.NewSimpleClientset()
			bindingInformer := informernegbinding.NewNetworkEndpointGroupBindingInformer(fakeBindingClient, "", 0, utils.NewNamespaceIndexer())

			binding := &negbindingv1beta1.NetworkEndpointGroupBinding{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace,
					Name:      bindingName,
				},
				Spec: negbindingv1beta1.NetworkEndpointGroupBindingSpec{
					BackendRef: &negbindingv1beta1.BackendRefConfig{
						Kind: "Service",
						Name: "svc-name",
						Port: 80,
					},
					NetworkEndpointGroups: []negbindingv1beta1.SpecNegRef{
						{
							Name:   negName,
							Subnet: subnetName,
							Zones:  []string{testZone1},
						},
					},
				},
			}
			bindingInformer.GetIndexer().Add(binding)
			_, err := fakeBindingClient.NetworkingV1beta1().NetworkEndpointGroupBindings(namespace).Create(context.TODO(), binding, metav1.CreateOptions{})
			if err != nil {
				t.Fatalf("Failed to create NEGBinding: %v", err)
			}

			registry := &testNegBindingRegistry{
				owners: map[string]string{
					negName: fmt.Sprintf("%s/%s", namespace, bindingName),
				},
			}
			statusHandler := negstatushandler.NewNEGBindingStatusHandler(
				bindingName,
				namespace,
				fakeBindingClient,
				bindingInformer.GetIndexer(),
				metrics.FakeNegMetrics(),
				registry,
				klog.TODO(),
			)

			err = fakeCloud.CreateNetworkEndpointGroup(&composite.NetworkEndpointGroup{
				Name:        negName,
				Network:     testNetwork,
				Subnetwork:  testSubnetwork,
				Description: tc.negDesc,
			}, testZone1, klog.TODO())
			if err != nil {
				t.Fatalf("Failed to create NEG: %v", err)
			}

			syncer := &transactionSyncer{
				NegSyncerKey: negtypes.NegSyncerKey{
					Namespace:      namespace,
					Name:           "svc-name",
					NegType:        negtypes.VmIpPortEndpointType,
					NEGBindingName: bindingName,
					NegName:        negName,
					PortTuple: negtypes.SvcPortTuple{
						Port:       80,
						TargetPort: "8080",
					},
				},
				clusterURL:    syncerClusterURL,
				statusHandler: statusHandler,
				topologyProvider: &fakeTopologyProvider{
					subnets: []nodetopologyv1.SubnetConfig{
						{Name: subnetName, SubnetPath: testSubnetwork},
					},
					zones: map[string]sets.Set[string]{
						subnetName: sets.New(testZone1),
					},
				},
				cloud:                fakeCloud,
				transactions:         NewTransactionTable(),
				logger:               klog.TODO().WithName("TestSyncer"),
				namer:                namer.NewNegBindingNamer(namespace, bindingName, bindingInformer.GetIndexer()),
				networkInfo:          network.NetworkInfo{IsDefault: true, NetworkURL: testNetwork, SubnetworkURL: testSubnetwork},
				syncMetricsCollector: metricscollector.FakeSyncerMetrics(),
			}

			_, err = syncer.ensureNetworkEndpointGroups()
			if tc.expectPass && err != nil {
				t.Errorf("ensureNetworkEndpointGroups() unexpected error: %v", err)
			} else if !tc.expectPass && err == nil {
				t.Errorf("ensureNetworkEndpointGroups() = nil, want error for mismatching cluster URL")
			}
		})
	}
}

func TestNEGBindingSyncerPartialValidationFailure(t *testing.T) {
	oldEnableMultiSubnet := flags.F.EnableMultiSubnetClusterPhase1
	flags.F.EnableMultiSubnetClusterPhase1 = true
	defer func() {
		flags.F.EnableMultiSubnetClusterPhase1 = oldEnableMultiSubnet
	}()

	testNetwork := cloud.ResourcePath("network", &meta.Key{Name: "test-network"})
	testSubnetwork := defaultTestSubnetURL
	bindingName := "test-binding"
	syncerClusterURL := "https://container.googleapis.com/v1/projects/test-project/locations/us-central1/clusters/test-cluster"

	nodeInformer := zonegetter.FakeNodeInformer()
	zonegetter.PopulateFakeNodeInformer(nodeInformer, false)
	fakeCloud := negtypes.NewFakeNetworkEndpointGroupCloud(testSubnetwork, testNetwork)

	testContext := negtypes.NewTestContext()
	testContext.NodeInformer = nodeInformer
	testContext.ServiceInformer.GetIndexer().Add(&corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testServiceName,
			Namespace: testServiceNamespace,
		},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{
				"run": "foo",
			},
			Ports: []corev1.ServicePort{
				{
					Name:       "",
					Port:       80,
					TargetPort: intstr.FromInt(80),
				},
			},
		},
	})

	_, s, err := newTestTransactionSyncerWithCustomContext(fakeCloud, negtypes.VmIpPortEndpointType, "", testContext)
	if err != nil {
		t.Fatalf("failed to initialize transaction syncer: %v", err)
	}

	fakeBindingClient := fakenegbinding.NewSimpleClientset()
	bindingInformer := informernegbinding.NewNetworkEndpointGroupBindingInformer(fakeBindingClient, "", 0, utils.NewNamespaceIndexer())
	binding := &negbindingv1beta1.NetworkEndpointGroupBinding{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testServiceNamespace,
			Name:      bindingName,
		},
		Spec: negbindingv1beta1.NetworkEndpointGroupBindingSpec{
			BackendRef: &negbindingv1beta1.BackendRefConfig{
				Kind: "Service",
				Name: testServiceName,
				Port: 80,
			},
			NetworkEndpointGroups: []negbindingv1beta1.SpecNegRef{
				{
					Name:   testNegName,
					Subnet: defaultTestSubnet,
					Zones:  []string{negtypes.TestZone1, negtypes.TestZone2},
				},
			},
		},
	}
	bindingInformer.GetIndexer().Add(binding)
	if _, err := fakeBindingClient.NetworkingV1beta1().NetworkEndpointGroupBindings(testServiceNamespace).Create(context.TODO(), binding, metav1.CreateOptions{}); err != nil {
		t.Fatalf("failed to create NEGBinding: %v", err)
	}

	registry := &testNegBindingRegistry{
		owners: map[string]string{
			testNegName: fmt.Sprintf("%s/%s", testServiceNamespace, bindingName),
		},
	}
	s.NegSyncerKey.NEGBindingName = bindingName
	s.clusterURL = syncerClusterURL
	s.statusHandler = negstatushandler.NewNEGBindingStatusHandler(
		bindingName,
		testServiceNamespace,
		fakeBindingClient,
		bindingInformer.GetIndexer(),
		metrics.FakeNegMetrics(),
		registry,
		klog.TODO(),
	)
	s.namer = namer.NewNegBindingNamer(testServiceNamespace, bindingName, bindingInformer.GetIndexer())
	s.topologyProvider = &fakeTopologyProvider{
		subnets: []nodetopologyv1.SubnetConfig{
			{Name: defaultTestSubnet, SubnetPath: testSubnetwork},
		},
		zones: map[string]sets.Set[string]{
			defaultTestSubnet: sets.New(negtypes.TestZone1, negtypes.TestZone2),
		},
	}

	validDesc := utils.BoundNEGDescription{
		ClusterURL: syncerClusterURL,
		Namespace:  testServiceNamespace,
		BackendRef: testServiceName,
	}.String()
	invalidDesc := utils.BoundNEGDescription{
		ClusterURL: "https://container.googleapis.com/v1/projects/test-project/locations/us-central1/clusters/other-cluster",
		Namespace:  testServiceNamespace,
		BackendRef: testServiceName,
	}.String()

	if err := fakeCloud.CreateNetworkEndpointGroup(&composite.NetworkEndpointGroup{
		Name:                testNegName,
		Version:             meta.VersionAlpha,
		Network:             testNetwork,
		Subnetwork:          testSubnetwork,
		NetworkEndpointType: string(negtypes.VmIpPortEndpointType),
		Description:         validDesc,
	}, negtypes.TestZone1, klog.TODO()); err != nil {
		t.Fatalf("failed to create NEG in zone1: %v", err)
	}
	if err := fakeCloud.CreateNetworkEndpointGroup(&composite.NetworkEndpointGroup{
		Name:                testNegName,
		Version:             meta.VersionAlpha,
		Network:             testNetwork,
		Subnetwork:          testSubnetwork,
		NetworkEndpointType: string(negtypes.VmIpPortEndpointType),
		Description:         invalidDesc,
	}, negtypes.TestZone2, klog.TODO()); err != nil {
		t.Fatalf("failed to create NEG in zone2: %v", err)
	}
	preExistingEndpoint := &composite.NetworkEndpoint{
		Instance:  negtypes.TestInstance3,
		IpAddress: "10.200.0.1",
		Port:      80,
	}
	if err := fakeCloud.AttachNetworkEndpoints(testNegName, negtypes.TestZone2, []*composite.NetworkEndpoint{preExistingEndpoint}, meta.VersionAlpha, klog.TODO()); err != nil {
		t.Fatalf("failed to attach pre-existing endpoint in zone2: %v", err)
	}

	for _, eps := range getDefaultEndpointSlices() {
		s.endpointSliceLister.Add(eps)
	}
	addPodsToLister(s.podLister, getDefaultEndpointSlices())
	(s.syncer.(*syncer)).stopped = false

	if err := s.syncInternal(); err == nil {
		t.Errorf("syncInternal() = nil, expected error for zone2 description mismatch")
	}
	if err := waitForTransactions(s); err != nil {
		t.Fatalf("waitForTransactions() = %v, want nil", err)
	}

	endpointsZone1, err := s.cloud.ListNetworkEndpoints(testNegName, negtypes.TestZone1, false, meta.VersionAlpha, klog.TODO())
	if err != nil {
		t.Fatalf("failed to list endpoints in zone1: %v", err)
	}
	gotZone1 := negtypes.NewNetworkEndpointSet()
	for _, ep := range endpointsZone1 {
		gotZone1.Insert(negtypes.NetworkEndpoint{IP: ep.NetworkEndpoint.IpAddress, Node: ep.NetworkEndpoint.Instance, Port: strconv.Itoa(int(ep.NetworkEndpoint.Port))})
	}
	expectedZone1 := negtypes.NewNetworkEndpointSet(
		negtypes.NetworkEndpoint{IP: "10.100.1.1", Node: negtypes.TestInstance1, Port: "80"},
		negtypes.NetworkEndpoint{IP: "10.100.1.2", Node: negtypes.TestInstance1, Port: "80"},
		negtypes.NetworkEndpoint{IP: "10.100.1.3", Node: negtypes.TestInstance1, Port: "80"},
		negtypes.NetworkEndpoint{IP: "10.100.1.4", Node: negtypes.TestInstance1, Port: "80"},
		negtypes.NetworkEndpoint{IP: "10.100.2.1", Node: negtypes.TestInstance2, Port: "80"},
	)
	if diff := cmp.Diff(expectedZone1, gotZone1); diff != "" {
		t.Errorf("unexpected endpoints in zone1 (-want +got):\n%s", diff)
	}

	endpointsZone2, err := s.cloud.ListNetworkEndpoints(testNegName, negtypes.TestZone2, false, meta.VersionAlpha, klog.TODO())
	if err != nil {
		t.Fatalf("failed to list endpoints in zone2: %v", err)
	}
	gotZone2 := negtypes.NewNetworkEndpointSet()
	for _, ep := range endpointsZone2 {
		gotZone2.Insert(negtypes.NetworkEndpoint{IP: ep.NetworkEndpoint.IpAddress, Node: ep.NetworkEndpoint.Instance, Port: strconv.Itoa(int(ep.NetworkEndpoint.Port))})
	}
	expectedZone2 := negtypes.NewNetworkEndpointSet(
		negtypes.NetworkEndpoint{IP: "10.200.0.1", Node: negtypes.TestInstance3, Port: "80"},
	)
	if diff := cmp.Diff(expectedZone2, gotZone2); diff != "" {
		t.Errorf("unexpected endpoints in zone2 (-want +got):\n%s", diff)
	}
}

func TestTransactionSyncerCleanOldNEGs(t *testing.T) {
	t.Parallel()

	// Setup fake GCE and syncer
	fakeGCE := gce.NewFakeGCECloud(test.DefaultTestClusterValues())
	negtypes.MockNetworkEndpointAPIs(fakeGCE)
	fakeCloud := negtypes.NewAdapter(fakeGCE, negtypes.NewTestContext().NegMetrics)

	_, syncer, err := newTestTransactionSyncer(fakeCloud, negtypes.VmIpPortEndpointType, "")
	if err != nil {
		t.Fatalf("failed to initialize transaction syncer: %v", err)
	}

	// Define desired zones
	desiredZones := shared.ZonesPerSubnetMap{
		"subnet-desired": sets.New("zone-a", "zone-b"),
		"subnet-mixed":   sets.New("zone-a"),
	}

	fakeTP := &fakeTopologyProvider{
		zones: desiredZones,
	}
	syncer.topologyProvider = fakeTP

	// Define targetMap (inputs)
	locDesired1 := negtypes.NEGLocation{Subnet: "subnet-desired", Zone: "zone-a"}
	epsDesired1 := negtypes.NewNetworkEndpointSet(negtypes.NetworkEndpoint{IP: "1.1.1.1"})

	locDesired2 := negtypes.NEGLocation{Subnet: "subnet-desired", Zone: "zone-b"}
	epsDesired2 := negtypes.NewNetworkEndpointSet(negtypes.NetworkEndpoint{IP: "1.1.1.2"})

	locUndesiredSubnet := negtypes.NEGLocation{Subnet: "subnet-undesired", Zone: "zone-a"}
	epsUndesiredSubnet := negtypes.NewNetworkEndpointSet(negtypes.NetworkEndpoint{IP: "2.1.1.1"})

	locUndesiredZone := negtypes.NEGLocation{Subnet: "subnet-mixed", Zone: "zone-b"}
	epsUndesiredZone := negtypes.NewNetworkEndpointSet(negtypes.NetworkEndpoint{IP: "3.1.1.1"})

	targetMap := map[negtypes.NEGLocation]negtypes.NetworkEndpointSet{
		locDesired1:        epsDesired1,
		locDesired2:        epsDesired2,
		locUndesiredSubnet: epsUndesiredSubnet,
		locUndesiredZone:   epsUndesiredZone,
	}

	resultMap := syncer.cleanOldNEGs(targetMap)

	if len(resultMap) != len(targetMap) {
		t.Errorf("Expected result map to have same length as target map (%d), got %d", len(targetMap), len(resultMap))
	}

	if !resultMap[locDesired1].Equal(epsDesired1) {
		t.Errorf("Expected %v to be kept as %v, got %v", locDesired1, epsDesired1, resultMap[locDesired1])
	}
	if !resultMap[locDesired2].Equal(epsDesired2) {
		t.Errorf("Expected %v to be kept as %v, got %v", locDesired2, epsDesired2, resultMap[locDesired2])
	}

	eps, ok := resultMap[locUndesiredSubnet]
	if !ok {
		t.Errorf("Expected key %v to be present in result map", locUndesiredSubnet)
	} else if eps.Len() != 0 {
		t.Errorf("Expected %v to be cleared (0 endpoints), got %d", locUndesiredSubnet, eps.Len())
	}

	eps, ok = resultMap[locUndesiredZone]
	if !ok {
		t.Errorf("Expected key %v to be present in result map", locUndesiredZone)
	} else if eps.Len() != 0 {
		t.Errorf("Expected %v to be cleared (0 endpoints), got %d", locUndesiredZone, eps.Len())
	}

	if targetMap[locUndesiredSubnet].Len() == 0 {
		t.Errorf("Original targetMap was modified in-place for %v", locUndesiredSubnet)
	}
	if targetMap[locUndesiredZone].Len() == 0 {
		t.Errorf("Original targetMap was modified in-place for %v", locUndesiredZone)
	}
}

func TestNEGBindingSyncStatusVerification(t *testing.T) {
	oldEnableMultiSubnet := flags.F.EnableMultiSubnetClusterPhase1
	flags.F.EnableMultiSubnetClusterPhase1 = true
	defer func() {
		flags.F.EnableMultiSubnetClusterPhase1 = oldEnableMultiSubnet
	}()

	testNetwork := cloud.ResourcePath("network", &meta.Key{Name: "test-network"})
	testSubnetwork := defaultTestSubnetURL
	bindingName := "test-binding"
	syncerClusterURL := "https://container.googleapis.com/v1/projects/test-project/locations/us-central1/clusters/test-cluster"

	validDesc := utils.BoundNEGDescription{
		ClusterURL: syncerClusterURL,
		Namespace:  testServiceNamespace,
		BackendRef: testServiceName,
	}.String()
	invalidDesc := utils.BoundNEGDescription{
		ClusterURL: "https://container.googleapis.com/v1/projects/test-project/locations/us-central1/clusters/other-cluster",
		Namespace:  testServiceNamespace,
		BackendRef: testServiceName,
	}.String()

	expectedZone1Endpoints := negtypes.NewNetworkEndpointSet(
		negtypes.NetworkEndpoint{IP: "10.100.1.1", Node: negtypes.TestInstance1, Port: "80"},
		negtypes.NetworkEndpoint{IP: "10.100.1.2", Node: negtypes.TestInstance1, Port: "80"},
		negtypes.NetworkEndpoint{IP: "10.100.1.3", Node: negtypes.TestInstance1, Port: "80"},
		negtypes.NetworkEndpoint{IP: "10.100.1.4", Node: negtypes.TestInstance1, Port: "80"},
		negtypes.NetworkEndpoint{IP: "10.100.2.1", Node: negtypes.TestInstance2, Port: "80"},
	)

	testCases := []struct {
		desc                   string
		specZones              []string
		statusZones            []string
		cloudNEGDescs          map[string]string
		initialEndpoints       map[string][]*composite.NetworkEndpoint
		getNEGErrZones         sets.Set[string]
		expectErr              bool
		expectedEndpoints      map[string]negtypes.NetworkEndpointSet
		expectedStatusNegZones []string
	}{
		{
			desc:        "non-init sync drains valid old status NEG and leaves invalid status NEG untouched",
			specZones:   []string{negtypes.TestZone1},
			statusZones: []string{negtypes.TestZone1, negtypes.TestZone2, negtypes.TestZone3},
			cloudNEGDescs: map[string]string{
				negtypes.TestZone1: validDesc,
				negtypes.TestZone2: validDesc,
				negtypes.TestZone3: invalidDesc,
			},
			initialEndpoints: map[string][]*composite.NetworkEndpoint{
				negtypes.TestZone2: {
					{Instance: negtypes.TestInstance3, IpAddress: "10.200.0.1", Port: 80},
				},
				negtypes.TestZone3: {
					{Instance: negtypes.TestInstance4, IpAddress: "10.200.0.2", Port: 80},
				},
			},
			expectErr: false,
			expectedEndpoints: map[string]negtypes.NetworkEndpointSet{
				negtypes.TestZone1: expectedZone1Endpoints,
				negtypes.TestZone2: negtypes.NewNetworkEndpointSet(),
				negtypes.TestZone3: negtypes.NewNetworkEndpointSet(
					negtypes.NetworkEndpoint{IP: "10.200.0.2", Node: negtypes.TestInstance4, Port: "80"},
				),
			},
			expectedStatusNegZones: []string{negtypes.TestZone1, negtypes.TestZone2},
		},
		{
			desc:        "non-init sync keeps old status NEG with non-404 Get error in status only without draining it",
			specZones:   []string{negtypes.TestZone1},
			statusZones: []string{negtypes.TestZone1, negtypes.TestZone2},
			cloudNEGDescs: map[string]string{
				negtypes.TestZone1: validDesc,
				negtypes.TestZone2: validDesc,
			},
			initialEndpoints: map[string][]*composite.NetworkEndpoint{
				negtypes.TestZone2: {
					{Instance: negtypes.TestInstance3, IpAddress: "10.200.0.1", Port: 80},
				},
			},
			getNEGErrZones: sets.New(negtypes.TestZone2),
			expectErr:      true,
			expectedEndpoints: map[string]negtypes.NetworkEndpointSet{
				negtypes.TestZone1: expectedZone1Endpoints,
				negtypes.TestZone2: negtypes.NewNetworkEndpointSet(
					negtypes.NetworkEndpoint{IP: "10.200.0.1", Node: negtypes.TestInstance3, Port: "80"},
				),
			},
			expectedStatusNegZones: []string{negtypes.TestZone1, negtypes.TestZone2},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			nodeInformer := zonegetter.FakeNodeInformer()
			zonegetter.PopulateFakeNodeInformer(nodeInformer, false)
			fakeCloud := negtypes.NewFakeNetworkEndpointGroupCloud(testSubnetwork, testNetwork)

			testContext := negtypes.NewTestContext()
			testContext.NodeInformer = nodeInformer
			testContext.ServiceInformer.GetIndexer().Add(&corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testServiceName,
					Namespace: testServiceNamespace,
				},
				Spec: corev1.ServiceSpec{
					Selector: map[string]string{
						"run": "foo",
					},
					Ports: []corev1.ServicePort{
						{
							Name:       "",
							Port:       80,
							TargetPort: intstr.FromInt(80),
						},
					},
				},
			})

			var cloudProvider negtypes.NetworkEndpointGroupCloud = fakeCloud
			if tc.getNEGErrZones.Len() > 0 {
				cloudProvider = &errorInjectingNEGCloud{
					NetworkEndpointGroupCloud: fakeCloud,
					getNEGErrZones:            tc.getNEGErrZones,
				}
			}

			_, s, err := newTestTransactionSyncerWithCustomContext(cloudProvider, negtypes.VmIpPortEndpointType, "", testContext)
			if err != nil {
				t.Fatalf("failed to initialize transaction syncer: %v", err)
			}

			var statusRefs []negbindingv1beta1.StatusNegRef
			for _, z := range tc.statusZones {
				statusRefs = append(statusRefs, negbindingv1beta1.StatusNegRef{
					ResourceURL: cloud.NewNetworkEndpointGroupsResourceID("mock-project", z, testNegName).SelfLink(meta.VersionAlpha),
					SubnetURL:   testSubnetwork,
				})
			}

			fakeBindingClient := fakenegbinding.NewSimpleClientset()
			bindingInformer := informernegbinding.NewNetworkEndpointGroupBindingInformer(fakeBindingClient, "", 0, utils.NewNamespaceIndexer())
			binding := &negbindingv1beta1.NetworkEndpointGroupBinding{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: testServiceNamespace,
					Name:      bindingName,
				},
				Spec: negbindingv1beta1.NetworkEndpointGroupBindingSpec{
					BackendRef: &negbindingv1beta1.BackendRefConfig{
						Kind: "Service",
						Name: testServiceName,
						Port: 80,
					},
					NetworkEndpointGroups: []negbindingv1beta1.SpecNegRef{
						{
							Name:   testNegName,
							Subnet: defaultTestSubnet,
							Zones:  tc.specZones,
						},
					},
				},
				Status: negbindingv1beta1.NetworkEndpointGroupBindingStatus{
					NetworkEndpointGroups: statusRefs,
				},
			}
			bindingInformer.GetIndexer().Add(binding)
			if _, err := fakeBindingClient.NetworkingV1beta1().NetworkEndpointGroupBindings(testServiceNamespace).Create(context.TODO(), binding, metav1.CreateOptions{}); err != nil {
				t.Fatalf("failed to create NEGBinding: %v", err)
			}

			registry := &testNegBindingRegistry{
				owners: map[string]string{
					testNegName: fmt.Sprintf("%s/%s", testServiceNamespace, bindingName),
				},
			}
			s.NegSyncerKey.NEGBindingName = bindingName
			s.clusterURL = syncerClusterURL
			s.needInit = false
			s.statusHandler = negstatushandler.NewNEGBindingStatusHandler(
				bindingName,
				testServiceNamespace,
				fakeBindingClient,
				bindingInformer.GetIndexer(),
				metrics.FakeNegMetrics(),
				registry,
				klog.TODO(),
			)
			s.namer = namer.NewNegBindingNamer(testServiceNamespace, bindingName, bindingInformer.GetIndexer())
			s.topologyProvider = &fakeTopologyProvider{
				subnets: []nodetopologyv1.SubnetConfig{
					{Name: defaultTestSubnet, SubnetPath: testSubnetwork},
				},
				zones: map[string]sets.Set[string]{
					defaultTestSubnet: sets.New(tc.specZones...),
				},
			}

			for zone, desc := range tc.cloudNEGDescs {
				if err := fakeCloud.CreateNetworkEndpointGroup(&composite.NetworkEndpointGroup{
					Name:                testNegName,
					Version:             meta.VersionAlpha,
					Network:             testNetwork,
					Subnetwork:          testSubnetwork,
					NetworkEndpointType: string(negtypes.VmIpPortEndpointType),
					Description:         desc,
				}, zone, klog.TODO()); err != nil {
					t.Fatalf("failed to create NEG in %s: %v", zone, err)
				}
			}
			for zone, eps := range tc.initialEndpoints {
				if err := fakeCloud.AttachNetworkEndpoints(testNegName, zone, eps, meta.VersionAlpha, klog.TODO()); err != nil {
					t.Fatalf("failed to attach initial endpoints in %s: %v", zone, err)
				}
			}

			for _, eps := range getDefaultEndpointSlices() {
				s.endpointSliceLister.Add(eps)
			}
			addPodsToLister(s.podLister, getDefaultEndpointSlices())
			(s.syncer.(*syncer)).stopped = false

			err = s.syncInternal()
			if (err != nil) != tc.expectErr {
				t.Errorf("syncInternal() error = %v, expectErr %v", err, tc.expectErr)
			}
			if err := waitForTransactions(s); err != nil {
				t.Fatalf("waitForTransactions() = %v, want nil", err)
			}

			for zone, wantEndpoints := range tc.expectedEndpoints {
				endpoints, err := fakeCloud.ListNetworkEndpoints(testNegName, zone, false, meta.VersionAlpha, klog.TODO())
				if err != nil {
					t.Fatalf("failed to list endpoints in %s: %v", zone, err)
				}
				gotEndpoints := negtypes.NewNetworkEndpointSet()
				for _, ep := range endpoints {
					gotEndpoints.Insert(negtypes.NetworkEndpoint{
						IP:   ep.NetworkEndpoint.IpAddress,
						Node: ep.NetworkEndpoint.Instance,
						Port: strconv.Itoa(int(ep.NetworkEndpoint.Port)),
					})
				}
				if diff := cmp.Diff(wantEndpoints, gotEndpoints); diff != "" {
					t.Errorf("unexpected endpoints in %s (-want +got):\n%s", zone, diff)
				}
			}

			updatedBinding, err := fakeBindingClient.NetworkingV1beta1().NetworkEndpointGroupBindings(testServiceNamespace).Get(context.TODO(), bindingName, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("failed to get updated binding: %v", err)
			}
			gotStatusZones := sets.New[string]()
			for _, ref := range updatedBinding.Status.NetworkEndpointGroups {
				negID, err := cloud.ParseResourceURL(ref.ResourceURL)
				if err != nil {
					t.Fatalf("failed to parse status ResourceURL %q: %v", ref.ResourceURL, err)
				}
				gotStatusZones.Insert(negID.Key.Zone)
			}
			wantStatusZones := sets.New(tc.expectedStatusNegZones...)
			if diff := cmp.Diff(wantStatusZones, gotStatusZones); diff != "" {
				t.Errorf("unexpected status NEG zones (-want +got):\n%s", diff)
			}
		})
	}
}

// TestEnsureNetworkEndpointGroupsDeterministicOrder verifies that ensureNetworkEndpointGroups
// deterministically sorts both the ensured NEG references reported in status and the aggregated
// error list, even though target zones are iterated over from a Go map with randomized order.
func TestEnsureNetworkEndpointGroupsDeterministicOrder(t *testing.T) {
	oldEnableMultiSubnet := flags.F.EnableMultiSubnetClusterPhase1
	flags.F.EnableMultiSubnetClusterPhase1 = true
	defer func() {
		flags.F.EnableMultiSubnetClusterPhase1 = oldEnableMultiSubnet
	}()

	testNetwork := cloud.ResourcePath("network", &meta.Key{Name: "test-network"})
	testSubnetwork := defaultTestSubnetURL
	bindingName := "test-binding"
	namespace := "test-ns"
	subnetName := "default"
	negName := "neg-default"
	clusterURL := "https://container.googleapis.com/v1/projects/mock-project/locations/us-central1/clusters/cluster-1"

	// Define 3 valid zones (which will succeed) and 3 failing zones (which will fail validation).
	validZones := []string{"us-central1-a", "us-central1-b", "us-central1-c"}
	failingZones := []string{"us-central1-d", "us-central1-e", "us-central1-f"}
	allZones := append(append([]string{}, validZones...), failingZones...)

	fakeCloud := negtypes.NewFakeNetworkEndpointGroupCloud(testSubnetwork, testNetwork)
	fakeBindingClient := fakenegbinding.NewSimpleClientset()
	bindingInformer := informernegbinding.NewNetworkEndpointGroupBindingInformer(fakeBindingClient, "", 0, utils.NewNamespaceIndexer())

	// Step 1: Create the NEGBinding resource referencing all 6 zones and register NEG ownership.
	binding := &negbindingv1beta1.NetworkEndpointGroupBinding{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      bindingName,
		},
		Spec: negbindingv1beta1.NetworkEndpointGroupBindingSpec{
			BackendRef: &negbindingv1beta1.BackendRefConfig{
				Kind: "Service",
				Name: "svc-name",
				Port: 80,
			},
			NetworkEndpointGroups: []negbindingv1beta1.SpecNegRef{
				{
					Name:   negName,
					Subnet: subnetName,
					Zones:  allZones,
				},
			},
		},
	}
	bindingInformer.GetIndexer().Add(binding)
	if _, err := fakeBindingClient.NetworkingV1beta1().NetworkEndpointGroupBindings(namespace).Create(context.TODO(), binding, metav1.CreateOptions{}); err != nil {
		t.Fatalf("Failed to create NEGBinding: %v", err)
	}

	registry := &testNegBindingRegistry{
		owners: map[string]string{
			negName: fmt.Sprintf("%s/%s", namespace, bindingName),
		},
	}
	statusHandler := negstatushandler.NewNEGBindingStatusHandler(
		bindingName,
		namespace,
		fakeBindingClient,
		bindingInformer.GetIndexer(),
		metrics.FakeNegMetrics(),
		registry,
		klog.TODO(),
	)

	// Step 2: Pre-create NEGs in fake GCE:
	// - validZones get a matching BoundNEGDescription so ensureNetworkEndpointGroup succeeds.
	// - failingZones get a conflicting cluster URL in their description so each zone produces a distinct error.
	negDesc := utils.BoundNEGDescription{
		ClusterURL: clusterURL,
		Namespace:  namespace,
		BackendRef: "svc-name",
	}.String()
	invalidDesc := utils.BoundNEGDescription{
		ClusterURL: "https://container.googleapis.com/v1/projects/mock-project/locations/us-central1/clusters/other-cluster",
		Namespace:  namespace,
		BackendRef: "svc-name",
	}.String()

	var wantStatusNegs []negbindingv1beta1.StatusNegRef
	for _, zone := range validZones {
		if err := fakeCloud.CreateNetworkEndpointGroup(&composite.NetworkEndpointGroup{
			Name:        negName,
			Network:     testNetwork,
			Subnetwork:  testSubnetwork,
			Description: negDesc,
		}, zone, klog.TODO()); err != nil {
			t.Fatalf("Failed to create NEG in zone %s: %v", zone, err)
		}
		wantStatusNegs = append(wantStatusNegs, negbindingv1beta1.StatusNegRef{
			ResourceURL: cloud.NewNetworkEndpointGroupsResourceID("mock-project", zone, negName).SelfLink(meta.VersionAlpha),
			SubnetURL:   testSubnetwork,
		})
	}
	for _, zone := range failingZones {
		if err := fakeCloud.CreateNetworkEndpointGroup(&composite.NetworkEndpointGroup{
			Name:        negName,
			Network:     testNetwork,
			Subnetwork:  testSubnetwork,
			Description: invalidDesc,
		}, zone, klog.TODO()); err != nil {
			t.Fatalf("Failed to create failing NEG in zone %s: %v", zone, err)
		}
	}

	// Step 3: Initialize transactionSyncer with a topology provider returning allZones as a map-backed Set.
	syncer := &transactionSyncer{
		NegSyncerKey: negtypes.NegSyncerKey{
			Namespace:      namespace,
			Name:           "svc-name",
			NegType:        negtypes.VmIpPortEndpointType,
			NEGBindingName: bindingName,
			NegName:        negName,
			PortTuple: negtypes.SvcPortTuple{
				Port:       80,
				TargetPort: "8080",
			},
		},
		clusterURL:    clusterURL,
		statusHandler: statusHandler,
		topologyProvider: &fakeTopologyProvider{
			subnets: []nodetopologyv1.SubnetConfig{
				{Name: subnetName, SubnetPath: testSubnetwork},
			},
			zones: map[string]sets.Set[string]{
				subnetName: sets.New(allZones...),
			},
		},
		cloud:                fakeCloud,
		transactions:         NewTransactionTable(),
		logger:               klog.TODO().WithName("TestSyncer"),
		namer:                namer.NewNegBindingNamer(namespace, bindingName, bindingInformer.GetIndexer()),
		manageLifecycle:      false,
		networkInfo:          network.NetworkInfo{IsDefault: true, NetworkURL: testNetwork, SubnetworkURL: testSubnetwork},
		syncMetricsCollector: metricscollector.FakeSyncerMetrics(),
		negMetrics:           metrics.FakeNegMetrics(),
	}

	// Step 4: Run ensureNetworkEndpointGroups repeatedly to exercise randomized map iteration order,
	// verifying that both the aggregated error message and Status.NetworkEndpointGroups remain sorted.
	var firstErrMsg string
	for i := 0; i < 10; i++ {
		_, err := syncer.ensureNetworkEndpointGroups()
		if err == nil {
			t.Fatalf("iteration %d: expected error for failing zones, got nil", i)
		}
		if i == 0 {
			firstErrMsg = err.Error()
			idxD := strings.Index(firstErrMsg, "us-central1-d")
			idxE := strings.Index(firstErrMsg, "us-central1-e")
			idxF := strings.Index(firstErrMsg, "us-central1-f")
			if !(0 <= idxD && idxD < idxE && idxE < idxF) {
				t.Fatalf("expected error message to have sorted zones (d < e < f), got: %s", firstErrMsg)
			}
		} else if err.Error() != firstErrMsg {
			t.Fatalf("iteration %d: non-deterministic error message:\ngot:  %s\nwant: %s", i, err.Error(), firstErrMsg)
		}

		updatedBinding, err := fakeBindingClient.NetworkingV1beta1().NetworkEndpointGroupBindings(namespace).Get(context.TODO(), bindingName, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("iteration %d: failed to get updated binding: %v", i, err)
		}
		if diff := cmp.Diff(wantStatusNegs, updatedBinding.Status.NetworkEndpointGroups); diff != "" {
			t.Fatalf("iteration %d: unexpected Status.NetworkEndpointGroups order (-want +got):\n%s", i, diff)
		}
	}
}

// TestIsTopologyChangeWithInactiveNEGs verifies that INACTIVE NEG references in
// SvcNEG status are not treated as ensured zones:
//   - while the zone has no nodes, the INACTIVE ref must not cause a topology change;
//   - once nodes appear in the zone again, a topology change must be detected so
//     that NEGs are re-ensured and the ref is flipped back to ACTIVE.
//
// Refs without state (written when multi-subnet cluster phase 1 is disabled) are
// treated as active for backward compatibility.
func TestIsTopologyChangeWithInactiveNEGs(t *testing.T) {
	prevEnableMultiSubnetClusterPhase1 := flags.F.EnableMultiSubnetClusterPhase1
	prevNodeTopologyCRName := flags.F.NodeTopologyCRName
	defer func() {
		flags.F.EnableMultiSubnetClusterPhase1 = prevEnableMultiSubnetClusterPhase1
		flags.F.NodeTopologyCRName = prevNodeTopologyCRName
	}()
	flags.F.EnableMultiSubnetClusterPhase1 = true
	flags.F.NodeTopologyCRName = "default"

	testNetwork := cloud.ResourcePath("network", &meta.Key{Name: "test-network"})
	fakeCloud := negtypes.NewFakeNetworkEndpointGroupCloud(defaultTestSubnetURL, testNetwork)
	_, ts, err := newTestTransactionSyncer(fakeCloud, negtypes.VmIpPortEndpointType, "")
	if err != nil {
		t.Fatalf("failed to initialize transaction syncer: %v", err)
	}
	zoneGetter := ts.topologyProvider.(*zonegetter.ZoneGetter)
	for _, zone := range []string{negtypes.TestZone1, negtypes.TestZone2, negtypes.TestZone3, negtypes.TestZone4} {
		zonegetter.DeleteFakeNodesInZone(t, zone, zoneGetter)
	}
	if err := zonegetter.AddFakeNodes(zoneGetter, negtypes.TestZone1, "node-zone1"); err != nil {
		t.Fatalf("failed to add fake node: %v", err)
	}

	// zone1: legacy ref without state (treated as ACTIVE), zone2: INACTIVE ref.
	refs := getNegObjectReferences(createNEGs(t, ts, fakeCloud, ts.NegName, defaultTestSubnetURL, sets.NewString(negtypes.TestZone1)), "")
	refs = append(refs, getNegObjectReferences(createNEGs(t, ts, fakeCloud, ts.NegName, defaultTestSubnetURL, sets.NewString(negtypes.TestZone2)), negv1beta1.InactiveState)...)

	svcNegClient := ts.statusHandler.(*negstatushandler.TestSvcNegStatusHandler).SvcNEGClient()
	svcNegLister := ts.statusHandler.(*negstatushandler.TestSvcNegStatusHandler).SvcNEGLister()
	svcNeg, err := svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(ts.Namespace).Create(context.Background(), createNegCR(ts.NegName, metav1.Now(), true, true, refs), metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("failed to create test NEG CR: %v", err)
	}
	if err := svcNegLister.Add(svcNeg); err != nil {
		t.Fatalf("failed to add NEG CR to lister: %v", err)
	}

	defaultSubnet, err := utils.KeyName(defaultTestSubnetURL)
	if err != nil {
		t.Fatalf("failed to parse default subnet: %v", err)
	}
	gotZones, err := ts.statusHandler.SubnetToZonesMap()
	if err != nil {
		t.Fatalf("SubnetToZonesMap() failed: %v", err)
	}
	wantZones := shared.ZonesPerSubnetMap{defaultSubnet: sets.New(negtypes.TestZone1)}
	if !gotZones.Equal(wantZones) {
		t.Errorf("SubnetToZonesMap() = %v, want %v (INACTIVE refs must be excluded)", gotZones, wantZones)
	}

	if ts.isTopologyChange() {
		t.Errorf("isTopologyChange() = true while zone2 has no nodes, want false (INACTIVE ref must not cause perpetual topology change)")
	}

	// Nodes appear in zone2 again.
	if err := zonegetter.AddFakeNodes(zoneGetter, negtypes.TestZone2, "node-zone2"); err != nil {
		t.Fatalf("failed to add fake node: %v", err)
	}
	if !ts.isTopologyChange() {
		t.Errorf("isTopologyChange() = false after nodes returned to zone2 with INACTIVE NEG ref, want true (ref would be stuck INACTIVE)")
	}
}

// TestSvcNegStatusStateTransitionsOnZoneChanges drives the transaction syncer
// through full syncs and verifies the state of NEG refs in the SvcNEG status:
//
//  1. Nodes in zone1 and zone2         -> zone1=ACTIVE, zone2=ACTIVE
//  2. All nodes in zone2 removed       -> zone1=ACTIVE, zone2=INACTIVE
//  3. Node added back to zone2         -> zone1=ACTIVE, zone2=ACTIVE
//
// Step 3 is a regression test for the bug where an INACTIVE ref was counted as
// an ensured zone, so no topology change was detected and the ref stayed
// INACTIVE forever.
func TestSvcNegStatusStateTransitionsOnZoneChanges(t *testing.T) {
	prevEnableMultiSubnetClusterPhase1 := flags.F.EnableMultiSubnetClusterPhase1
	prevNodeTopologyCRName := flags.F.NodeTopologyCRName
	defer func() {
		flags.F.EnableMultiSubnetClusterPhase1 = prevEnableMultiSubnetClusterPhase1
		flags.F.NodeTopologyCRName = prevNodeTopologyCRName
	}()
	flags.F.EnableMultiSubnetClusterPhase1 = true
	flags.F.NodeTopologyCRName = "default"

	testNetwork := cloud.ResourcePath("network", &meta.Key{Name: "test-network"})
	fakeCloud := negtypes.NewFakeNetworkEndpointGroupCloud(defaultTestSubnetURL, testNetwork)
	_, ts, err := newTestTransactionSyncer(fakeCloud, negtypes.VmIpPortEndpointType, "")
	if err != nil {
		t.Fatalf("failed to initialize transaction syncer: %v", err)
	}
	// Mark syncer as started without starting the syncer routine.
	(ts.syncer.(*syncer)).stopped = false

	zoneGetter := ts.topologyProvider.(*zonegetter.ZoneGetter)
	for _, zone := range []string{negtypes.TestZone1, negtypes.TestZone2, negtypes.TestZone3, negtypes.TestZone4} {
		zonegetter.DeleteFakeNodesInZone(t, zone, zoneGetter)
	}
	if err := zonegetter.AddFakeNodes(zoneGetter, negtypes.TestZone1, "node-zone1"); err != nil {
		t.Fatalf("failed to add fake node: %v", err)
	}
	if err := zonegetter.AddFakeNodes(zoneGetter, negtypes.TestZone2, "node-zone2"); err != nil {
		t.Fatalf("failed to add fake node: %v", err)
	}

	svcNegClient := ts.statusHandler.(*negstatushandler.TestSvcNegStatusHandler).SvcNEGClient()
	svcNegLister := ts.statusHandler.(*negstatushandler.TestSvcNegStatusHandler).SvcNEGLister()
	svcNeg, err := svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(ts.Namespace).Create(context.Background(), createNegCR(ts.NegName, metav1.Now(), false, false, nil), metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("failed to create test NEG CR: %v", err)
	}
	if err := svcNegLister.Add(svcNeg); err != nil {
		t.Fatalf("failed to add NEG CR to lister: %v", err)
	}

	// syncAndGetStates runs a full sync, propagates the patched SvcNEG into the
	// lister (no informer is running in unit tests) and returns zone -> state.
	syncAndGetStates := func(step string) map[string]negv1beta1.NegState {
		t.Helper()
		if err := ts.syncInternal(); err != nil {
			t.Fatalf("%s: syncInternal() failed: %v", step, err)
		}
		cr, err := svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(ts.Namespace).Get(context.Background(), ts.NegName, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("%s: failed to get NEG CR: %v", step, err)
		}
		if err := svcNegLister.Update(cr); err != nil {
			t.Fatalf("%s: failed to update NEG CR in lister: %v", step, err)
		}
		states := make(map[string]negv1beta1.NegState)
		for _, ref := range cr.Status.NetworkEndpointGroups {
			id, err := cloud.ParseResourceURL(ref.SelfLink)
			if err != nil {
				t.Fatalf("%s: failed to parse NEG selfLink %q: %v", step, ref.SelfLink, err)
			}
			if _, dup := states[id.Key.Zone]; dup {
				t.Errorf("%s: duplicate NEG ref for zone %q in status: %+v", step, id.Key.Zone, cr.Status.NetworkEndpointGroups)
			}
			states[id.Key.Zone] = ref.State
		}
		return states
	}

	steps := []struct {
		desc       string
		mutate     func(t *testing.T)
		wantStates map[string]negv1beta1.NegState
	}{
		{
			desc:   "initial sync with nodes in zone1 and zone2",
			mutate: func(t *testing.T) {},
			wantStates: map[string]negv1beta1.NegState{
				negtypes.TestZone1: negv1beta1.ActiveState,
				negtypes.TestZone2: negv1beta1.ActiveState,
			},
		},
		{
			desc: "all nodes removed from zone2",
			mutate: func(t *testing.T) {
				zonegetter.DeleteFakeNodesInZone(t, negtypes.TestZone2, zoneGetter)
			},
			wantStates: map[string]negv1beta1.NegState{
				negtypes.TestZone1: negv1beta1.ActiveState,
				negtypes.TestZone2: negv1beta1.InactiveState,
			},
		},
		{
			desc:   "sync again without changes keeps zone2 INACTIVE",
			mutate: func(t *testing.T) {},
			wantStates: map[string]negv1beta1.NegState{
				negtypes.TestZone1: negv1beta1.ActiveState,
				negtypes.TestZone2: negv1beta1.InactiveState,
			},
		},
		{
			desc: "node added back to zone2",
			mutate: func(t *testing.T) {
				if err := zonegetter.AddFakeNodes(zoneGetter, negtypes.TestZone2, "node-zone2-new"); err != nil {
					t.Fatalf("failed to add fake node: %v", err)
				}
			},
			wantStates: map[string]negv1beta1.NegState{
				negtypes.TestZone1: negv1beta1.ActiveState,
				negtypes.TestZone2: negv1beta1.ActiveState,
			},
		},
	}

	for i, step := range steps {
		stepName := fmt.Sprintf("step %d (%s)", i+1, step.desc)
		step.mutate(t)
		gotStates := syncAndGetStates(stepName)
		if diff := cmp.Diff(step.wantStates, gotStates); diff != "" {
			t.Errorf("%s: unexpected SvcNEG NEG ref states (-want +got):\n%s", stepName, diff)
		}
	}
}

func TestTransactionSyncerExpectedNEGDescription(t *testing.T) {
	t.Parallel()
	const (
		kubeSystemUID = "kube-system-uid"
		clusterURL    = "https://container.googleapis.com/v1/projects/p/locations/l/clusters/c"
		namespace     = "test-ns"
		svcName       = "test-svc"
	)
	standardDesc := func(port string) utils.StandardNEGDescription {
		return utils.StandardNEGDescription{ClusterUID: kubeSystemUID, Namespace: namespace, ServiceName: svcName, Port: port}
	}

	testCases := []struct {
		desc       string
		key        negtypes.NegSyncerKey
		customName bool
		want       utils.NEGDescription
	}{
		{
			desc:       "custom named GCE_VM_IP NEG uses the strict description",
			key:        negtypes.NegSyncerKey{Namespace: namespace, Name: svcName, NegType: negtypes.VmIpEndpointType},
			customName: true,
			want:       utils.CustomL4PassthroughNEGDescription{Desc: standardDesc("0")},
		},
		{
			desc: "generated name GCE_VM_IP NEG uses the standard description",
			key:  negtypes.NegSyncerKey{Namespace: namespace, Name: svcName, NegType: negtypes.VmIpEndpointType},
			want: standardDesc("0"),
		},
		{
			desc:       "custom named GCE_VM_IP_PORT NEG uses the standard description",
			key:        negtypes.NegSyncerKey{Namespace: namespace, Name: svcName, NegType: negtypes.VmIpPortEndpointType, PortTuple: negtypes.SvcPortTuple{Port: 80}},
			customName: true,
			want:       standardDesc("80"),
		},
		{
			desc:       "binding NEG uses the bound description",
			key:        negtypes.NegSyncerKey{Namespace: namespace, Name: "backend", NEGBindingName: "binding", NegType: negtypes.VmIpPortEndpointType},
			customName: true,
			want:       utils.BoundNEGDescription{ClusterURL: clusterURL, Namespace: namespace, BackendRef: "backend"},
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()
			s := &transactionSyncer{
				NegSyncerKey:  tc.key,
				kubeSystemUID: kubeSystemUID,
				clusterURL:    clusterURL,
				customName:    tc.customName,
			}
			if got := s.expectedNEGDescription(); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("expectedNEGDescription() = %#v, want %#v", got, tc.want)
			}
		})
	}
}

type erroringZonesCloud struct {
	negtypes.NetworkEndpointGroupCloud
	zonesErr error
}

func (e *erroringZonesCloud) Zones() ([]string, error) {
	return nil, e.zonesErr
}

func TestL4StandaloneNEGPreprovisioning(t *testing.T) {
	prevEnableL4StandaloneNEGs := flags.F.EnableL4StandaloneNEGs
	prevEnableL4StandaloneNEGPreprovisioning := flags.F.EnableL4StandaloneNEGPreprovisioning
	prevEnableNEGPreprovisioning := flags.F.EnableNEGPreprovisioning
	prevEnableMSCPhase1 := flags.F.EnableMultiSubnetClusterPhase1
	prevNodeTopologyCRName := flags.F.NodeTopologyCRName
	defer func() {
		flags.F.EnableL4StandaloneNEGs = prevEnableL4StandaloneNEGs
		flags.F.EnableL4StandaloneNEGPreprovisioning = prevEnableL4StandaloneNEGPreprovisioning
		flags.F.EnableNEGPreprovisioning = prevEnableNEGPreprovisioning
		flags.F.EnableMultiSubnetClusterPhase1 = prevEnableMSCPhase1
		flags.F.NodeTopologyCRName = prevNodeTopologyCRName
	}()

	flags.F.EnableMultiSubnetClusterPhase1 = true
	flags.F.NodeTopologyCRName = "default"

	standaloneClass := l4annotations.StandalonePassthroughNegLoadBalancerClass
	ilbClass := l4annotations.RegionalInternalLoadBalancerClass
	netLBClass := l4annotations.RegionalExternalLoadBalancerClass
	testNetwork := cloud.ResourcePath("network", &meta.Key{Name: "test-network"})

	type negExpectation struct {
		name  string
		zone  string
		state negv1beta1.NegState
	}

	testCases := []struct {
		desc                     string
		enableL4StandaloneNEGs   bool
		enableL4Preprov          bool
		enableL7Preprov          bool
		nodeZones                []string
		additionalSubnet         bool
		customName               string
		negBindingName           string
		svcType                  corev1.ServiceType
		lbClass                  *string
		annotations              map[string]string
		zonesErr                 error
		wantNEGs                 []negExpectation
		wantWarningEventContains string
	}{
		{
			desc:                   "union of node zones and pre-provisioning zones creates empty ACTIVE NEGs",
			enableL4StandaloneNEGs: true,
			enableL4Preprov:        true,
			nodeZones:              []string{negtypes.TestZone1},
			lbClass:                &standaloneClass,
			annotations: map[string]string{
				l4annotations.StandalonePassthroughLBNegZonesKey: fmt.Sprintf("%s,%s", negtypes.TestZone2, negtypes.TestZone3),
			},
			wantNEGs: []negExpectation{
				{name: testL4NegName, zone: negtypes.TestZone1, state: negv1beta1.ActiveState},
				{name: testL4NegName, zone: negtypes.TestZone2, state: negv1beta1.ActiveState},
				{name: testL4NegName, zone: negtypes.TestZone3, state: negv1beta1.ActiveState},
			},
		},
		{
			desc:                   "zero-node cluster still creates pre-provisioned ACTIVE NEGs",
			enableL4StandaloneNEGs: true,
			enableL4Preprov:        true,
			nodeZones:              nil,
			lbClass:                &standaloneClass,
			annotations: map[string]string{
				l4annotations.StandalonePassthroughLBNegZonesKey: fmt.Sprintf("%s,%s", negtypes.TestZone1, negtypes.TestZone2),
			},
			wantNEGs: []negExpectation{
				{name: testL4NegName, zone: negtypes.TestZone1, state: negv1beta1.ActiveState},
				{name: testL4NegName, zone: negtypes.TestZone2, state: negv1beta1.ActiveState},
			},
		},
		{
			desc:                   "zonal cluster with wildcard expands to all regional zones",
			enableL4StandaloneNEGs: true,
			enableL4Preprov:        true,
			nodeZones:              []string{negtypes.TestZone1},
			lbClass:                &standaloneClass,
			annotations: map[string]string{
				l4annotations.StandalonePassthroughLBNegZonesKey: "*",
			},
			wantNEGs: []negExpectation{
				{name: testL4NegName, zone: negtypes.TestZone1, state: negv1beta1.ActiveState},
				{name: testL4NegName, zone: negtypes.TestZone2, state: negv1beta1.ActiveState},
				{name: testL4NegName, zone: negtypes.TestZone3, state: negv1beta1.ActiveState},
				{name: testL4NegName, zone: negtypes.TestZone4, state: negv1beta1.ActiveState},
			},
		},
		{
			desc:                   "multi-subnet cluster creates NEGs for effective zones x cluster subnets",
			enableL4StandaloneNEGs: true,
			enableL4Preprov:        true,
			nodeZones:              []string{negtypes.TestZone1},
			additionalSubnet:       true,
			lbClass:                &standaloneClass,
			annotations: map[string]string{
				l4annotations.StandalonePassthroughLBNegZonesKey: fmt.Sprintf("%s,%s", negtypes.TestZone2, negtypes.TestZone3),
			},
			// Populated dynamically for the non-default subnet NEG name in test body.
		},
		{
			desc:                   "custom NEG name with pre-provisioning and MSC",
			enableL4StandaloneNEGs: true,
			enableL4Preprov:        true,
			nodeZones:              []string{negtypes.TestZone1},
			additionalSubnet:       true,
			customName:             "my-custom-l4-neg",
			lbClass:                &standaloneClass,
			annotations: map[string]string{
				l4annotations.StandalonePassthroughLBNegZonesKey: negtypes.TestZone2,
			},
		},
		{
			desc:                   "invalid cross-region zone falls back to node zones and emits Warning event",
			enableL4StandaloneNEGs: true,
			enableL4Preprov:        true,
			nodeZones:              []string{negtypes.TestZone1},
			lbClass:                &standaloneClass,
			annotations: map[string]string{
				l4annotations.StandalonePassthroughLBNegZonesKey: fmt.Sprintf("%s,other-region-a", negtypes.TestZone2),
			},
			wantNEGs: []negExpectation{
				{name: testL4NegName, zone: negtypes.TestZone1, state: negv1beta1.ActiveState},
			},
			wantWarningEventContains: "IgnoreZonePreprovisioningAnnotation",
		},
		{
			desc:                   "malformed annotation falls back to node zones and emits Warning event",
			enableL4StandaloneNEGs: true,
			enableL4Preprov:        true,
			nodeZones:              []string{negtypes.TestZone1},
			lbClass:                &standaloneClass,
			annotations: map[string]string{
				l4annotations.StandalonePassthroughLBNegZonesKey: fmt.Sprintf("%s,,%s", negtypes.TestZone2, negtypes.TestZone3),
			},
			wantNEGs: []negExpectation{
				{name: testL4NegName, zone: negtypes.TestZone1, state: negv1beta1.ActiveState},
			},
			wantWarningEventContains: "IgnoreZonePreprovisioningAnnotation",
		},
		{
			desc:                   "cloud zone-list error falls back to node zones and emits Warning event",
			enableL4StandaloneNEGs: true,
			enableL4Preprov:        true,
			nodeZones:              []string{negtypes.TestZone1},
			lbClass:                &standaloneClass,
			annotations: map[string]string{
				l4annotations.StandalonePassthroughLBNegZonesKey: "*",
			},
			zonesErr: errors.New("gce list zones unavailable"),
			wantNEGs: []negExpectation{
				{name: testL4NegName, zone: negtypes.TestZone1, state: negv1beta1.ActiveState},
			},
			wantWarningEventContains: "IgnoreZonePreprovisioningAnnotation",
		},
		{
			desc:                   "feature flag disabled ignores pre-provisioning annotation",
			enableL4StandaloneNEGs: true,
			enableL4Preprov:        false,
			enableL7Preprov:        true,
			nodeZones:              []string{negtypes.TestZone1},
			lbClass:                &standaloneClass,
			annotations: map[string]string{
				l4annotations.StandalonePassthroughLBNegZonesKey: "*",
			},
			wantNEGs: []negExpectation{
				{name: testL4NegName, zone: negtypes.TestZone1, state: negv1beta1.ActiveState},
			},
		},
		{
			desc:                   "non-standalone ILB service ignores standalone zones annotation",
			enableL4StandaloneNEGs: true,
			enableL4Preprov:        true,
			enableL7Preprov:        true,
			nodeZones:              []string{negtypes.TestZone1},
			lbClass:                &ilbClass,
			annotations: map[string]string{
				l4annotations.StandalonePassthroughLBNegZonesKey: "*",
			},
			wantNEGs: []negExpectation{
				{name: testL4NegName, zone: negtypes.TestZone1, state: negv1beta1.ActiveState},
			},
		},
		{
			desc:                   "non-standalone NetLB service ignores standalone zones annotation",
			enableL4StandaloneNEGs: true,
			enableL4Preprov:        true,
			enableL7Preprov:        true,
			nodeZones:              []string{negtypes.TestZone1},
			lbClass:                &netLBClass,
			annotations: map[string]string{
				l4annotations.StandalonePassthroughLBNegZonesKey: "*",
			},
			wantNEGs: []negExpectation{
				{name: testL4NegName, zone: negtypes.TestZone1, state: negv1beta1.ActiveState},
			},
		},
		{
			desc:                   "GCE_VM_IP syncer ignores L7 cloud.google.com/neg zones",
			enableL4StandaloneNEGs: true,
			enableL4Preprov:        true,
			enableL7Preprov:        true,
			nodeZones:              []string{negtypes.TestZone1},
			lbClass:                &standaloneClass,
			annotations: map[string]string{
				negannotation.NEGAnnotationKey: fmt.Sprintf(`{"exposed_ports":{"80":{}},"zones":[%q]}`, negtypes.TestZone2),
			},
			wantNEGs: []negExpectation{
				{name: testL4NegName, zone: negtypes.TestZone1, state: negv1beta1.ActiveState},
			},
		},
		{
			desc:                   "NEGBinding syncer ignores standalone zones annotation",
			enableL4StandaloneNEGs: true,
			enableL4Preprov:        true,
			nodeZones:              []string{negtypes.TestZone1},
			negBindingName:         "test-binding",
			lbClass:                &standaloneClass,
			annotations: map[string]string{
				l4annotations.StandalonePassthroughLBNegZonesKey: "*",
			},
			wantNEGs: []negExpectation{
				{name: testL4NegName, zone: negtypes.TestZone1, state: negv1beta1.ActiveState},
			},
		},
		{
			desc:                   "non-LoadBalancer service with standalone class ignores standalone zones annotation",
			enableL4StandaloneNEGs: true,
			enableL4Preprov:        true,
			nodeZones:              []string{negtypes.TestZone1},
			svcType:                corev1.ServiceTypeClusterIP,
			lbClass:                &standaloneClass,
			annotations: map[string]string{
				l4annotations.StandalonePassthroughLBNegZonesKey: "*",
			},
			wantNEGs: []negExpectation{
				{name: testL4NegName, zone: negtypes.TestZone1, state: negv1beta1.ActiveState},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			flags.F.EnableL4StandaloneNEGs = tc.enableL4StandaloneNEGs
			flags.F.EnableL4StandaloneNEGPreprovisioning = tc.enableL4Preprov
			flags.F.EnableNEGPreprovisioning = tc.enableL7Preprov

			var testCloud negtypes.NetworkEndpointGroupCloud = negtypes.NewFakeNetworkEndpointGroupCloud(defaultTestSubnetURL, testNetwork)
			if tc.zonesErr != nil {
				testCloud = &erroringZonesCloud{NetworkEndpointGroupCloud: testCloud, zonesErr: tc.zonesErr}
			}

			_, ts, err := newTestTransactionSyncer(testCloud, negtypes.VmIpEndpointType, tc.customName)
			if err != nil {
				t.Fatalf("failed to initialize transaction syncer: %v", err)
			}
			recorder := record.NewFakeRecorder(10)
			ts.recorder = recorder

			zg := ts.topologyProvider.(*zonegetter.ZoneGetter)
			for _, z := range []string{negtypes.TestZone1, negtypes.TestZone2, negtypes.TestZone3, negtypes.TestZone4} {
				zonegetter.DeleteFakeNodesInZone(t, z, zg)
			}
			for i, z := range tc.nodeZones {
				if err := zonegetter.AddFakeNodes(zg, z, fmt.Sprintf("node-%d", i)); err != nil {
					t.Fatalf("failed to add fake node in %s: %v", z, err)
				}
			}

			if tc.additionalSubnet {
				nodeTopologyCR := &nodetopologyv1.NodeTopology{
					ObjectMeta: metav1.ObjectMeta{Name: flags.F.NodeTopologyCRName},
					Status: nodetopologyv1.NodeTopologyStatus{
						Subnets: []nodetopologyv1.SubnetConfig{
							{Name: defaultTestSubnet, SubnetPath: defaultTestSubnetURL},
							{Name: additionalTestSubnet, SubnetPath: fmt.Sprintf("projects/mock-project/regions/test-region/subnetworks/%s", additionalTestSubnet)},
						},
					},
				}
				if err := zonegetter.AddNodeTopologyCR(zg, nodeTopologyCR); err != nil {
					t.Fatalf("failed to add NodeTopology CR: %v", err)
				}
				zonegetter.SetNodeTopologyHasSynced(zg, func() bool { return true })
			}

			svcType := tc.svcType
			if svcType == "" {
				svcType = corev1.ServiceTypeLoadBalancer
			}
			svc := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:        ts.Name,
					Namespace:   ts.Namespace,
					Annotations: tc.annotations,
				},
				Spec: corev1.ServiceSpec{
					Type:              svcType,
					LoadBalancerClass: tc.lbClass,
				},
			}
			ts.serviceLister.Add(svc)

			svcNegClient := ts.statusHandler.(*negstatushandler.TestSvcNegStatusHandler).SvcNEGClient()
			svcNegLister := ts.statusHandler.(*negstatushandler.TestSvcNegStatusHandler).SvcNEGLister()
			origCR := createNegCR(ts.NegName, metav1.Now(), false, false, nil)
			svcNeg, err := svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(ts.Namespace).Create(context.Background(), origCR, metav1.CreateOptions{})
			if err != nil {
				t.Fatalf("failed to create test NEG CR: %v", err)
			}
			svcNegLister.Add(svcNeg)

			if tc.negBindingName != "" {
				ts.NegSyncerKey.NEGBindingName = tc.negBindingName
				zonesMap, err := ts.listTargetZonesPerSubnet()
				if err != nil {
					t.Fatalf("listTargetZonesPerSubnet() failed: %v", err)
				}
				wantZones := sets.New(tc.nodeZones...)
				if !zonesMap[defaultTestSubnet].Equal(wantZones) {
					t.Errorf("listTargetZonesPerSubnet() = %v, want %v", zonesMap[defaultTestSubnet].UnsortedList(), wantZones.UnsortedList())
				}
				return
			}

			if _, err := ts.ensureNetworkEndpointGroups(); err != nil {
				t.Fatalf("ensureNetworkEndpointGroups() failed: %v", err)
			}

			wantNEGs := tc.wantNEGs
			if tc.additionalSubnet {
				nonDefaultNegName, err := ts.getNonDefaultSubnetNEGName(additionalTestSubnet)
				if err != nil {
					t.Fatalf("getNonDefaultSubnetNEGName() failed: %v", err)
				}
				baseName := ts.NegName
				zones := []string{negtypes.TestZone1, negtypes.TestZone2}
				if tc.customName == "" {
					zones = append(zones, negtypes.TestZone3)
				}
				for _, z := range zones {
					wantNEGs = append(wantNEGs,
						negExpectation{name: baseName, zone: z, state: negv1beta1.ActiveState},
						negExpectation{name: nonDefaultNegName, zone: z, state: negv1beta1.ActiveState},
					)
				}
			}

			// Verify GCE NEGs created
			cloudNEGs, err := ts.cloud.AggregatedListNetworkEndpointGroup(ts.NegSyncerKey.GetAPIVersion(), klog.TODO())
			if err != nil {
				t.Fatalf("AggregatedListNetworkEndpointGroup() failed: %v", err)
			}
			gotCloudNEGs := sets.New[negZoneKey]()
			for key, neg := range cloudNEGs {
				gotCloudNEGs.Insert(negZoneKey{negName: neg.Name, zone: key.Zone})
				if tc.customName != "" {
					expectedDesc := utils.CustomL4PassthroughNEGDescription{
						Desc: utils.StandardNEGDescription{
							ClusterUID:  string(kubeSystemUID),
							Namespace:   ts.Namespace,
							ServiceName: ts.Name,
							Port:        "0",
						},
					}
					if neg.Description != expectedDesc.String() {
						t.Errorf("NEG %s in %s description = %q, want %q", neg.Name, key.Zone, neg.Description, expectedDesc.String())
					}
				}
			}
			wantCloudNEGs := sets.New[negZoneKey]()
			for _, w := range wantNEGs {
				wantCloudNEGs.Insert(negZoneKey{negName: w.name, zone: w.zone})
			}
			if !gotCloudNEGs.Equal(wantCloudNEGs) {
				t.Errorf("GCE NEGs = %v, want %v", gotCloudNEGs.UnsortedList(), wantCloudNEGs.UnsortedList())
			}

			// Verify SvcNEG status refs are ACTIVE
			negCR, err := svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(ts.Namespace).Get(context.Background(), ts.NegName, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("failed to get SvcNEG CR: %v", err)
			}
			gotStatus := make(map[negZoneKey]negv1beta1.NegState)
			for _, ref := range negCR.Status.NetworkEndpointGroups {
				id, err := cloud.ParseResourceURL(ref.SelfLink)
				if err != nil {
					t.Fatalf("failed to parse ref selfLink %q: %v", ref.SelfLink, err)
				}
				gotStatus[negZoneKey{negName: id.Key.Name, zone: id.Key.Zone}] = ref.State
			}
			wantStatus := make(map[negZoneKey]negv1beta1.NegState)
			for _, w := range wantNEGs {
				wantStatus[negZoneKey{negName: w.name, zone: w.zone}] = w.state
			}
			if diff := cmp.Diff(wantStatus, gotStatus); diff != "" {
				t.Errorf("SvcNEG status mismatch (-want +got):\n%s", diff)
			}

			// Verify Warning event if expected
			var events []string
			for len(recorder.Events) > 0 {
				events = append(events, <-recorder.Events)
			}
			if tc.wantWarningEventContains != "" {
				found := false
				for _, e := range events {
					if strings.Contains(e, corev1.EventTypeWarning) && strings.Contains(e, tc.wantWarningEventContains) {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("expected Warning event containing %q, got events: %v", tc.wantWarningEventContains, events)
				}
			}
		})
	}
}

// TestL4StandaloneNEGPreprovisioningLifecycleAndScaleOut tests the end-to-end syncInternal lifecycle:
//  1. Initial sync with nodes in zone1 and pre-provisioning zones "zone2,zone3":
//     NEGs created in zone1 (populated with node1), zone2 (empty), zone3 (empty); all ACTIVE.
//  2. Scale-out: add a node in zone2 -> syncInternal populates the existing pre-provisioned zone2 NEG.
//  3. Shrink annotation to "zone2": zone1 & zone2 stay ACTIVE, zone3 becomes INACTIVE (not deleted from GCE).
//  4. Remove annotation: zone1 & zone2 stay ACTIVE (both now have nodes), zone3 remains INACTIVE (not deleted).
func TestL4StandaloneNEGPreprovisioningLifecycleAndScaleOut(t *testing.T) {
	prevEnableL4StandaloneNEGs := flags.F.EnableL4StandaloneNEGs
	prevEnableL4StandaloneNEGPreprovisioning := flags.F.EnableL4StandaloneNEGPreprovisioning
	prevEnableMSCPhase1 := flags.F.EnableMultiSubnetClusterPhase1
	prevNodeTopologyCRName := flags.F.NodeTopologyCRName
	defer func() {
		flags.F.EnableL4StandaloneNEGs = prevEnableL4StandaloneNEGs
		flags.F.EnableL4StandaloneNEGPreprovisioning = prevEnableL4StandaloneNEGPreprovisioning
		flags.F.EnableMultiSubnetClusterPhase1 = prevEnableMSCPhase1
		flags.F.NodeTopologyCRName = prevNodeTopologyCRName
	}()

	flags.F.EnableL4StandaloneNEGs = true
	flags.F.EnableL4StandaloneNEGPreprovisioning = true
	flags.F.EnableMultiSubnetClusterPhase1 = true
	flags.F.NodeTopologyCRName = "default"

	testNetwork := cloud.ResourcePath("network", &meta.Key{Name: "test-network"})
	fakeCloud := negtypes.NewFakeNetworkEndpointGroupCloud(defaultTestSubnetURL, testNetwork)
	_, ts, err := newTestTransactionSyncer(fakeCloud, negtypes.VmIpEndpointType, "")
	if err != nil {
		t.Fatalf("failed to initialize transaction syncer: %v", err)
	}
	(ts.syncer.(*syncer)).stopped = false

	// Use ClusterL4EndpointsCalculator (externalTrafficPolicy: Cluster) so any ready node becomes an endpoint.
	zg := ts.topologyProvider.(*zonegetter.ZoneGetter)
	ts.EpCalculatorMode = negtypes.L4ClusterMode
	ts.endpointsCalculator = NewClusterL4EndpointsCalculator(ClusterL4EndpointsCalculatorParams{
		ZoneGetter:  zg,
		SvcId:       ts.Name + "/" + ts.Namespace,
		NetworkInfo: &ts.networkInfo,
		LbType:      negtypes.L4ExternalLB,
		NegMetrics:  ts.negMetrics,
	}, klog.TODO())

	for _, z := range []string{negtypes.TestZone1, negtypes.TestZone2, negtypes.TestZone3, negtypes.TestZone4} {
		zonegetter.DeleteFakeNodesInZone(t, z, zg)
	}
	if err := zonegetter.AddFakeNodes(zg, negtypes.TestZone1, "node-zone1"); err != nil {
		t.Fatalf("failed to add node in zone1: %v", err)
	}

	standaloneClass := l4annotations.StandalonePassthroughNegLoadBalancerClass
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ts.Name,
			Namespace: ts.Namespace,
			Annotations: map[string]string{
				l4annotations.StandalonePassthroughLBNegZonesKey: fmt.Sprintf("%s,%s", negtypes.TestZone2, negtypes.TestZone3),
			},
		},
		Spec: corev1.ServiceSpec{
			Type:              corev1.ServiceTypeLoadBalancer,
			LoadBalancerClass: &standaloneClass,
		},
	}
	ts.serviceLister.Add(svc)

	eps := &discovery.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ts.Name + "-eps",
			Namespace: ts.Namespace,
			Labels:    map[string]string{discovery.LabelServiceName: ts.Name},
		},
		AddressType: discovery.AddressTypeIPv4,
	}
	ts.endpointSliceLister.Add(eps)

	svcNegClient := ts.statusHandler.(*negstatushandler.TestSvcNegStatusHandler).SvcNEGClient()
	svcNegLister := ts.statusHandler.(*negstatushandler.TestSvcNegStatusHandler).SvcNEGLister()
	svcNeg, err := svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(ts.Namespace).Create(context.Background(), createNegCR(ts.NegName, metav1.Now(), false, false, nil), metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("failed to create SvcNEG CR: %v", err)
	}
	svcNegLister.Add(svcNeg)

	runSync := func(step string) map[string]negv1beta1.NegState {
		t.Helper()
		if err := ts.syncInternal(); err != nil {
			t.Fatalf("%s: syncInternal() failed: %v", step, err)
		}
		// Wait for any async attach/detach transactions to finish.
		if err := wait.PollUntilContextTimeout(context.Background(), 10*time.Millisecond, 5*time.Second, true, func(ctx context.Context) (bool, error) {
			return len(ts.transactions.Keys()) == 0, nil
		}); err != nil {
			t.Fatalf("%s: timed out waiting for transactions to complete: %v", step, err)
		}
		cr, err := svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(ts.Namespace).Get(context.Background(), ts.NegName, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("%s: failed to get SvcNEG CR: %v", step, err)
		}
		svcNegLister.Update(cr)
		states := make(map[string]negv1beta1.NegState)
		for _, ref := range cr.Status.NetworkEndpointGroups {
			id, err := cloud.ParseResourceURL(ref.SelfLink)
			if err != nil {
				t.Fatalf("%s: failed to parse selfLink %q: %v", step, ref.SelfLink, err)
			}
			states[id.Key.Zone] = ref.State
		}
		return states
	}

	// Step 1: Initial sync -> zone1 has endpoint, zone2 & zone3 are empty ACTIVE NEGs.
	gotStates := runSync("step 1 (initial pre-provisioning)")
	wantStates := map[string]negv1beta1.NegState{
		negtypes.TestZone1: negv1beta1.ActiveState,
		negtypes.TestZone2: negv1beta1.ActiveState,
		negtypes.TestZone3: negv1beta1.ActiveState,
	}
	if diff := cmp.Diff(wantStates, gotStates); diff != "" {
		t.Fatalf("step 1 SvcNEG states mismatch (-want +got):\n%s", diff)
	}
	epsZone1, err := fakeCloud.ListNetworkEndpoints(ts.NegName, negtypes.TestZone1, false, meta.VersionGA, klog.TODO())
	if err != nil || len(epsZone1) != 1 {
		t.Fatalf("step 1: expected 1 endpoint in zone1 NEG, got %d (err=%v)", len(epsZone1), err)
	}
	epsZone2, err := fakeCloud.ListNetworkEndpoints(ts.NegName, negtypes.TestZone2, false, meta.VersionGA, klog.TODO())
	if err != nil || len(epsZone2) != 0 {
		t.Fatalf("step 1: expected 0 endpoints in pre-provisioned zone2 NEG, got %d (err=%v)", len(epsZone2), err)
	}
	epsZone3, err := fakeCloud.ListNetworkEndpoints(ts.NegName, negtypes.TestZone3, false, meta.VersionGA, klog.TODO())
	if err != nil || len(epsZone3) != 0 {
		t.Fatalf("step 1: expected 0 endpoints in pre-provisioned zone3 NEG, got %d (err=%v)", len(epsZone3), err)
	}

	// Step 2: Scale out into pre-provisioned zone2 -> zone2 NEG gets populated.
	if err := zonegetter.AddFakeNodes(zg, negtypes.TestZone2, "node-zone2"); err != nil {
		t.Fatalf("failed to add node in zone2: %v", err)
	}
	gotStates = runSync("step 2 (scale-out into zone2)")
	if diff := cmp.Diff(wantStates, gotStates); diff != "" {
		t.Fatalf("step 2 SvcNEG states mismatch (-want +got):\n%s", diff)
	}
	epsZone2, err = fakeCloud.ListNetworkEndpoints(ts.NegName, negtypes.TestZone2, false, meta.VersionGA, klog.TODO())
	if err != nil || len(epsZone2) != 1 || epsZone2[0].NetworkEndpoint.Instance != "node-zone2" {
		t.Fatalf("step 2: expected node-zone2 endpoint in pre-provisioned zone2 NEG, got %+v (err=%v)", epsZone2, err)
	}

	// Step 3: Shrink annotation to "zone2" -> zone3 becomes INACTIVE, NOT deleted from GCE.
	svc.Annotations[l4annotations.StandalonePassthroughLBNegZonesKey] = negtypes.TestZone2
	ts.serviceLister.Update(svc)
	gotStates = runSync("step 3 (shrink annotation)")
	wantStatesStep3 := map[string]negv1beta1.NegState{
		negtypes.TestZone1: negv1beta1.ActiveState,
		negtypes.TestZone2: negv1beta1.ActiveState,
		negtypes.TestZone3: negv1beta1.InactiveState,
	}
	if diff := cmp.Diff(wantStatesStep3, gotStates); diff != "" {
		t.Fatalf("step 3 SvcNEG states mismatch (-want +got):\n%s", diff)
	}
	if _, err := fakeCloud.GetNetworkEndpointGroup(ts.NegName, negtypes.TestZone3, meta.VersionGA, klog.TODO()); err != nil {
		t.Fatalf("step 3: expected zone3 NEG to remain on GCE after shrinking annotation, got err: %v", err)
	}

	// Step 4: Remove annotation completely -> node zones (zone1, zone2) stay ACTIVE, zone3 stays INACTIVE and exists on GCE.
	delete(svc.Annotations, l4annotations.StandalonePassthroughLBNegZonesKey)
	ts.serviceLister.Update(svc)
	gotStates = runSync("step 4 (remove annotation)")
	if diff := cmp.Diff(wantStatesStep3, gotStates); diff != "" {
		t.Fatalf("step 4 SvcNEG states mismatch (-want +got):\n%s", diff)
	}
	if _, err := fakeCloud.GetNetworkEndpointGroup(ts.NegName, negtypes.TestZone3, meta.VersionGA, klog.TODO()); err != nil {
		t.Fatalf("step 4: expected zone3 NEG to remain on GCE after removing annotation, got err: %v", err)
	}
}
