package forwardingrules

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	api_v1 "k8s.io/api/core/v1"
	"k8s.io/ingress-gce/pkg/composite"
	"k8s.io/ingress-gce/pkg/events"
	"k8s.io/ingress-gce/pkg/l4/address"
	"k8s.io/ingress-gce/pkg/l4/annotations"
	"k8s.io/ingress-gce/pkg/utils"

	"k8s.io/cloud-provider-gcp/providers/gce"

	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud"
	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud/meta"
	"github.com/go-logr/logr"
	"k8s.io/client-go/tools/record"
	l4utils "k8s.io/ingress-gce/pkg/l4/utils"
)

const (
	// maxForwardedPorts is the maximum number of ports that can be specified in an Forwarding Rule
	maxForwardedPorts = 5
)

// Namer is used to get names for forwarding rules.
type Namer interface {
	L4ForwardingRule(namespace, name, protocol string) string
}

// Provider is the interface for the ForwardingRules provider.
// We can't use the *ForwardingRules directly, since L4NetLB uses interface.
//
// It is assumed that delete doesn't return 404 errors when forwarding rule doesn't exist.
type Provider interface {
	Get(name string) (*composite.ForwardingRule, error)
	Create(forwardingRule *composite.ForwardingRule) error
	Delete(name string) error
	Patch(forwardingRule *composite.ForwardingRule) error
}

// MixedManagerNetLB is responsible for Ensuring and Deleting Forwarding Rules
// for mixed protocol NetLBs.
type MixedManagerNetLB struct {
	Namer            Namer
	Provider         Provider
	Recorder         record.EventRecorder
	Logger           logr.Logger
	Cloud            *gce.Cloud
	L3DefaultEnabled bool

	Service *api_v1.Service
}

// EnsureNetLBResult contains relevant results for Ensure method
type EnsureNetLBResult struct {
	UDPFwdRule *composite.ForwardingRule
	TCPFwdRule *composite.ForwardingRule
	L3FwdRule  *composite.ForwardingRule
	IPManaged  address.IPAddressType
	SyncStatus l4utils.ResourceSyncStatus
}

// EnsureIPv4 will try to create or update forwarding rules for mixed protocol service.
func (m *MixedManagerNetLB) EnsureIPv4(backendServiceLink string) (EnsureNetLBResult, error) {
	m.Logger = m.Logger.WithName("MixedManagerNetLB")
	svcPorts := m.Service.Spec.Ports
	res := EnsureNetLBResult{
		SyncStatus: l4utils.ResourceResync,
	}

	if !NeedsMixed(svcPorts) {
		return res, fmt.Errorf("MixedManagerELB shouldn't be used to ensure single protocol forwarding rules to be backwards compatible")
	}

	existing, err := m.AllRules()
	if err != nil {
		return res, err
	}
	existingRules := []*composite.ForwardingRule{existing.Legacy, existing.TCP, existing.UDP, existing.L3}

	ipToUse, ipv4AddressName, err := address.ExternalIPv4ToUse(m.Cloud, m.Recorder, m.Service, existingRules)
	if err != nil {
		return res, err
	}

	// The address is only reserved when a forwarding rule is created, changed, or deleted
	// while the sync uses its IP again, and released when EnsureIPv4 returns (see
	// address.Holder). A sync that leaves the rules in place doesn't reserve or release it.
	holder := address.NewHolder(func() (address.HoldResult, error) {
		return address.HoldExternalIPv4(address.HoldConfig{
			Cloud:                 m.Cloud,
			Logger:                m.Logger,
			Service:               m.Service,
			IP:                    ipToUse,
			AddressName:           ipv4AddressName,
			ExistingRules:         existingRules,
			ForwardingRuleDeleter: m.Provider,
		})
	})
	defer func() {
		if err := holder.Release(); err != nil {
			m.Logger.Error(err, "failed to release address reservation, possibly causing an orphan")
		}
	}()
	// ipManagement is whether the controller manages the IP: as observed by the reservation,
	// or, on syncs that don't reserve it, inferred from the Service spec as for the single
	// protocol rule.
	ipManagement := func() address.IPAddressType {
		if held, ok := holder.Held(); ok {
			return held.Managed
		}
		if m.Cloud.IsLegacyNetwork() {
			return address.IPAddrUndefined
		}
		return address.IPv4ManagementTypeFromSpec(m.Service, ipv4AddressName)
	}

	// We need to delete legacy named forwarding rule to avoid port collisions
	if existing.Legacy != nil {
		// The mixed protocol rules take over its IP: hold it first.
		if _, err := holder.Hold(); err != nil {
			return res, err
		}
		res.SyncStatus = l4utils.ResourceUpdate
		if err := m.deleteLegacy(); err != nil {
			return res, err
		}
	}

	if m.L3DefaultEnabled {
		var l3Sync l4utils.ResourceSyncStatus
		res.L3FwdRule, l3Sync, err = m.ensure(existing.L3, backendServiceLink, "L3_DEFAULT", ipToUse, holder)
		if l3Sync == l4utils.ResourceUpdate {
			res.SyncStatus = l4utils.ResourceUpdate
		}
		if err != nil {
			return res, err
		}

		haveToDeleteSplitRules := existing.TCP != nil || existing.UDP != nil
		if haveToDeleteSplitRules {
			m.Logger.Info("TCP and UDP forwarding rules are present, deleting them in favor of L3_DEFAULT rule")
			// The L3_DEFAULT rule uses their IP: hold it while they are deleted.
			if _, err := holder.Hold(); err != nil {
				return res, err
			}
			res.SyncStatus = l4utils.ResourceUpdate
			if err := m.deleteExistingSplit(existing); err != nil {
				return res, err
			}
		}

		res.IPManaged = ipManagement()
		return res, nil
	}

	if existing.L3 != nil {
		m.Logger.Info("L3 forwarding rule is present, deleting it in favor of split TCP and UDP rules")
		// The split rules take over its IP: hold it first.
		if _, err := holder.Hold(); err != nil {
			return res, err
		}
		res.SyncStatus = l4utils.ResourceUpdate
		if err := m.delete("l3"); err != nil {
			return res, err
		}
	}

	var tcpErr, udpErr error
	var tcpSync, udpSync l4utils.ResourceSyncStatus
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		res.TCPFwdRule, tcpSync, tcpErr = m.ensure(existing.TCP, backendServiceLink, "TCP", ipToUse, holder)
	}()
	go func() {
		defer wg.Done()
		res.UDPFwdRule, udpSync, udpErr = m.ensure(existing.UDP, backendServiceLink, "UDP", ipToUse, holder)
	}()

	wg.Wait()
	if tcpSync == l4utils.ResourceUpdate || udpSync == l4utils.ResourceUpdate {
		res.SyncStatus = l4utils.ResourceUpdate
	}
	res.IPManaged = ipManagement()
	// Both rules fail with the same error when the shared reservation fails: report it once.
	if tcpErr != nil && errors.Is(udpErr, tcpErr) {
		udpErr = nil
	}
	err = errors.Join(tcpErr, udpErr)

	return res, err
}

// ensure has similar implementation to the L4NetLB.ensureIPv4ForwardingRule,
// but can use multiple names for fwd rule. If the rule exists, it compares it with the
// wanted one built with ip, and does nothing if they are equal. Otherwise it holds the
// IP with holder, builds the wanted rule with the held IP, and then:
//   - creates the rule if it doesn't exist,
//   - fails with a network tier error if the existing rule is in another network tier,
//   - patches the rule if it can be patched,
//   - deletes and re-creates it otherwise.
//
// holder is shared by the rules of the Service and may be used concurrently.
func (m *MixedManagerNetLB) ensure(existing *composite.ForwardingRule, backendServiceLink, protocol, ip string, holder *address.Holder) (*composite.ForwardingRule, l4utils.ResourceSyncStatus, error) {
	name := m.name(protocol)
	start := time.Now()
	log := m.Logger.
		WithName("ensure").
		WithValues("forwardingRuleName", name).
		WithValues("protocol", protocol)
	log.Info("Ensuring external forwarding rule for L4 NetLB Service", "backendServiceLink", backendServiceLink)
	defer func() {
		log.Info("Finished ensuring external forwarding rule for L4 NetLB Service", "timeTaken", time.Since(start))
	}()

	// Equal
	if existing != nil {
		wantedBeforeHold, err := m.buildWanted(backendServiceLink, name, protocol, ip)
		if err != nil {
			log.Error(err, "buildWanted returned error")
			return nil, l4utils.ResourceResync, err
		}
		equal, err := EqualIPv4(existing, wantedBeforeHold)
		if err != nil {
			log.Error(err, "EqualIPv4 returned error")
			return nil, l4utils.ResourceResync, err
		}
		if equal {
			return existing, l4utils.ResourceResync, nil
		}
	}

	// The forwarding rule is created or changed: hold its IP first (the reservation picks it
	// when ip is empty). With a network tier annotation, the reservation also tears down
	// rules with another network tier, which must happen before the mismatch is reported below:
	// otherwise the rule in the old tier would never be deleted, and every sync would report
	// the mismatch again.
	held, err := holder.Hold()
	if err != nil {
		return nil, l4utils.ResourceResync, err
	}
	wanted, err := m.buildWanted(backendServiceLink, name, protocol, held.IP)
	if err != nil {
		log.Error(err, "buildWanted returned error")
		return nil, l4utils.ResourceResync, err
	}

	// Exists
	if existing == nil {
		if err := m.Provider.Create(wanted); err != nil {
			log.Error(err, "Provider.Create returned error")
			return nil, l4utils.ResourceUpdate, err
		}
		return m.getAfterUpdate(name)
	}

	// Can't update
	if networkMismatch := existing.NetworkTier != wanted.NetworkTier; networkMismatch {
		resource := fmt.Sprintf("Forwarding rule (%v)", name)
		networkTierMismatchErr := l4utils.NewNetworkTierErr(resource, wanted.NetworkTier, wanted.NetworkTier)
		return nil, l4utils.ResourceUpdate, networkTierMismatchErr
	}

	// Patchable
	if patchable, filtered := PatchableIPv4(existing, wanted); patchable {
		if err := m.Provider.Patch(filtered); err != nil {
			return nil, l4utils.ResourceUpdate, err
		}
		m.recordEventf("ForwardingRule %s patched", name)
		return m.getAfterUpdate(name)
	}

	// Recreate
	if err := m.recreate(wanted); err != nil {
		return nil, l4utils.ResourceResync, err
	}
	return m.getAfterUpdate(name)
}

func (m *MixedManagerNetLB) recreate(wanted *composite.ForwardingRule) error {
	if err := m.Provider.Delete(wanted.Name); err != nil {
		return err
	}
	m.recordEventf("ForwardingRule %s deleted", wanted.Name)

	if err := m.Provider.Create(wanted); err != nil {
		return err
	}
	m.recordEventf("ForwardingRule %s re-created", wanted.Name)

	return nil
}

func (m *MixedManagerNetLB) buildWanted(backendServiceLink, name, protocol, ip string) (*composite.ForwardingRule, error) {
	const version = meta.VersionGA
	const scheme = string(cloud.SchemeExternal)
	protocol = strings.ToUpper(protocol)
	if protocol != "TCP" && protocol != "UDP" && protocol != "L3_DEFAULT" {
		return nil, fmt.Errorf("unknown protocol %s, expected TCP, UDP or L3_DEFAULT", protocol)
	}

	svcKey := utils.ServiceKeyFunc(m.Service.Namespace, m.Service.Name)
	desc, err := utils.MakeL4LBServiceDescription(svcKey, ip, version, false, utils.XLB)
	if err != nil {
		return nil, fmt.Errorf("failed to compute description for forwarding rule %s, err: %w", name, err)
	}

	ports := GetPorts(m.Service.Spec.Ports, api_v1.Protocol(protocol))
	var portRange string
	var allPorts bool
	if len(ports) > maxForwardedPorts {
		portRange = utils.MinMaxPortRange(ports)
		ports = nil
	}
	if protocol == "L3_DEFAULT" {
		allPorts = true
		ports = nil
		portRange = ""
	}

	netTier, _ := annotations.NetworkTier(m.Service)

	return &composite.ForwardingRule{
		Name:                name,
		Description:         desc,
		IPAddress:           ip,
		IPProtocol:          protocol,
		Ports:               ports,
		PortRange:           portRange,
		AllPorts:            allPorts,
		LoadBalancingScheme: scheme,
		BackendService:      backendServiceLink,
		NetworkTier:         netTier.ToGCEValue(),
	}, nil
}

func (m *MixedManagerNetLB) getAfterUpdate(name string) (*composite.ForwardingRule, l4utils.ResourceSyncStatus, error) {
	found, err := m.Provider.Get(name)
	if err != nil {
		return nil, l4utils.ResourceUpdate, err
	}
	if found == nil {
		return nil, l4utils.ResourceUpdate, fmt.Errorf("Forwarding rule %s not found", name)
	}

	return found, l4utils.ResourceUpdate, nil
}

// NetLBManagedRules contains rules managed by NetLB loadbalancer.
// Under normal conditions one of three results is possible:
// a) TCP and UDP both present - rules have been created for mixed protocol
// b) Legacy present - rule has been created for single protocol
// c) empty - nothing has been yet created
type NetLBManagedRules struct {
	// TCP forwarding rule with '-tcp-' in a name
	TCP *composite.ForwardingRule
	// UDP forwarding rule with '-udp-' in a name
	UDP *composite.ForwardingRule
	// L3 named forwarding rule with '-l3-' in a name
	L3 *composite.ForwardingRule
	// Legacy named forwarding rule (staring with 'a')
	Legacy *composite.ForwardingRule
}

// AllRules returns all forwarding rules for a service specified in the manager
func (m *MixedManagerNetLB) AllRules() (NetLBManagedRules, error) {
	var wg sync.WaitGroup
	var tcp, udp, l3, legacy *composite.ForwardingRule
	var tcpErr, udpErr, l3Err, legacyErr error

	wg.Add(4)
	go func() {
		defer wg.Done()
		tcp, tcpErr = m.Provider.Get(m.name("tcp"))
	}()
	go func() {
		defer wg.Done()
		udp, udpErr = m.Provider.Get(m.name("udp"))
	}()
	go func() {
		defer wg.Done()
		l3, l3Err = m.Provider.Get(m.name("l3"))
	}()
	go func() {
		defer wg.Done()
		legacy, legacyErr = m.Provider.Get(m.nameLegacy())
	}()
	wg.Wait()

	return NetLBManagedRules{
		TCP: tcp, UDP: udp, L3: l3, Legacy: legacy,
	}, errors.Join(tcpErr, udpErr, l3Err, legacyErr)
}

// DeleteIPv4 will try to delete forwarding rules for mixed protocol NetLB service.
func (m *MixedManagerNetLB) DeleteIPv4() error {
	var wg sync.WaitGroup
	var tcpErr, udpErr, l3Err error
	wg.Add(3)

	go func() {
		defer wg.Done()
		tcpErr = m.delete("tcp")
	}()
	go func() {
		defer wg.Done()
		udpErr = m.delete("udp")
	}()
	go func() {
		defer wg.Done()
		l3Err = m.delete("l3")
	}()

	wg.Wait()
	return errors.Join(tcpErr, udpErr, l3Err)
}

// DeleteExistingIPv4 will try to delete forwarding rules for mixed protocol NetLB service
// only if they have been found. This saves a few GCE calls compared to DeleteIPv4.
func (m *MixedManagerNetLB) DeleteExistingIPv4(haveRules NetLBManagedRules) error {
	var wg sync.WaitGroup
	var tcpErr, udpErr, l3Err error
	wg.Add(3)

	go func() {
		defer wg.Done()
		if haveRules.TCP != nil {
			tcpErr = m.delete("tcp")
		}
	}()
	go func() {
		defer wg.Done()
		if haveRules.UDP != nil {
			udpErr = m.delete("udp")
		}
	}()
	go func() {
		defer wg.Done()
		if haveRules.L3 != nil {
			l3Err = m.delete("l3")
		}
	}()

	wg.Wait()
	return errors.Join(tcpErr, udpErr, l3Err)
}

func (m *MixedManagerNetLB) deleteExistingSplit(haveRules NetLBManagedRules) error {
	var wg sync.WaitGroup
	var tcpErr, udpErr error
	wg.Add(2)

	go func() {
		defer wg.Done()
		if haveRules.TCP != nil {
			tcpErr = m.delete("tcp")
		}
	}()
	go func() {
		defer wg.Done()
		if haveRules.UDP != nil {
			udpErr = m.delete("udp")
		}
	}()

	wg.Wait()
	return errors.Join(tcpErr, udpErr)
}

func (m *MixedManagerNetLB) delete(protocol string) error {
	name := m.name(protocol)
	return m.Provider.Delete(name)
}

// We need to clean up existing forwarding rule so that there isn't a port collision.
// This means deleting forwarding rule with legacy name - starting with 'a'
// and using protocol specific names identical to those used by ILB.
func (m *MixedManagerNetLB) deleteLegacy() error {
	return m.Provider.Delete(m.nameLegacy())
}

func (m *MixedManagerNetLB) name(protocol string) string {
	if strings.EqualFold(protocol, "L3_DEFAULT") {
		protocol = "l3"
	}

	return m.Namer.L4ForwardingRule(
		m.Service.Namespace, m.Service.Name, strings.ToLower(protocol),
	)
}

func (m *MixedManagerNetLB) nameLegacy() string {
	return utils.LegacyForwardingRuleName(m.Service)
}

func (m *MixedManagerNetLB) recordEventf(messageFmt string, args ...any) {
	m.Recorder.Eventf(m.Service, api_v1.EventTypeNormal, events.SyncIngress, messageFmt, args...)
}
