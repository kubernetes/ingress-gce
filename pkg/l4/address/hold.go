package address

import (
	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud"
	api_v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/ingress-gce/pkg/composite"
	"k8s.io/ingress-gce/pkg/l4/annotations"
	"k8s.io/ingress-gce/pkg/utils"
	"k8s.io/klog/v2"

	"k8s.io/cloud-provider-gcp/providers/gce"
)

// HoldConfig configures HoldExternalIPv4.
type HoldConfig struct {
	Cloud   *gce.Cloud
	Logger  klog.Logger
	Service *api_v1.Service
	// ExistingRules are the external IPv4 forwarding rules of the Service. With a network
	// tier annotation, the ones in another network tier are deleted with
	// ForwardingRuleDeleter before the address is reserved.
	ExistingRules         []*composite.ForwardingRule
	ForwardingRuleDeleter ForwardingRuleDeleter

	// IP is the IPv4 address to hold, as returned by ExternalIPv4ToUse. If it is empty,
	// the reservation picks the IP: the one of the controller's existing address, or a
	// new one.
	IP string
	// AddressName is the name of the static address in the
	// networking.gke.io/load-balancer-ip-addresses annotation that IP comes from, as
	// returned by ExternalIPv4ToUse. It is empty otherwise, also for a
	// .Spec.LoadBalancerIP that belongs to a named address.
	AddressName string
}

// ForwardingRuleDeleter deletes forwarding rules by name.
type ForwardingRuleDeleter interface {
	Delete(name string) error
}

// HoldResult is the result of reserving an address: of HoldExternalIPv4, of the hold
// function of a Holder, and of Holder.Hold.
type HoldResult struct {
	// IP is the held IP. For HoldExternalIPv4 it is HoldConfig.IP, or the IP that the
	// reservation picked when it was empty; in legacy networks, where nothing is reserved,
	// it is HoldConfig.IP unchanged.
	IP string
	// Managed is IPAddrManaged when the controller's address reserves the IP,
	// IPAddrUnmanaged when the user's does (or the single protocol rule of the Service
	// already uses the IP), and IPAddrUndefined in legacy networks.
	Managed IPAddressType
	// Release deletes the controller's address unless a user address reserves the IP.
	// It never deletes the user's address, and does nothing in legacy networks.
	// HoldExternalIPv4 always returns a non-nil Release. The hold function of a Holder
	// may return a nil Release when there is nothing to release; Holder.Hold always
	// returns a nil Release, because only Holder.Release releases.
	Release func() error
}

// IPv4ManagementTypeFromSpec reports whether the IPv4 address of the Service is managed by
// the controller (IPAddrManaged) or brought by the user (IPAddrUnmanaged), judging from
// the Service spec only: a static address in the annotation (addressName, as returned by
// ExternalIPv4ToUse) or .Spec.LoadBalancerIP means brought by the user. Unlike
// Manager.HoldAddress it calls no API, so it differs when the spec and the cloud disagree:
// an IP the user reserved without referencing it in the spec is reported as managed, and
// a .Spec.LoadBalancerIP the user didn't reserve as unmanaged.
func IPv4ManagementTypeFromSpec(svc *api_v1.Service, addressName string) IPAddressType {
	if addressName != "" || svc.Spec.LoadBalancerIP != "" {
		return IPAddrUnmanaged
	}
	return IPAddrManaged
}

// HoldExternalIPv4 reserves cfg.IP for the external IPv4 forwarding rules of the
// Service, with a controller address named after the single protocol rule, unless
// a user address already reserves it (by cfg.AddressName or by IP) or the single
// protocol rule of the Service already uses it. If cfg.IP is empty, the reservation
// picks the IP. It fails if the user's address is in another network tier.
//
// With a network tier annotation, HoldExternalIPv4 first deletes the forwarding
// rules of cfg.ExistingRules and the controller address that are in another network
// tier. In legacy networks it reserves nothing. Call Release once the forwarding
// rules use the IP, or when they won't be created, so that the controller's address
// doesn't leak.
func HoldExternalIPv4(cfg HoldConfig) (HoldResult, error) {
	var err error
	res := HoldResult{
		IP:      cfg.IP,
		Release: func() error { return nil },
	}
	log := cfg.Logger.WithName("HoldIPv4")

	// external specific
	subnet := ""
	name := utils.LegacyForwardingRuleName(cfg.Service)

	// We can't use manager for legacy networks
	if cfg.Cloud.IsLegacyNetwork() {
		return res, nil
	}

	netTier, isFromAnnotation := annotations.NetworkTier(cfg.Service)
	nm := types.NamespacedName{
		Namespace: cfg.Service.Namespace,
		Name:      cfg.Service.Name,
	}.String()

	addrMgr := NewManager(
		cfg.Cloud, nm, cfg.Cloud.Region(),
		subnet, name, cfg.AddressName, cfg.IP,
		cloud.SchemeExternal, netTier, IPv4Version, cfg.Logger,
	)

	// If network tier annotation in Service Spec is present
	// check if it matches network tiers from forwarding rule and external ip Address.
	// If they do not match, tear down the existing resources with the wrong tier.
	if isFromAnnotation {
		if err := tearDownRulesIfNetworkTierMismatch(cfg.ForwardingRuleDeleter, cfg.ExistingRules, netTier); err != nil {
			log.Error(err, "TearDownRulesIfNetworkTierMismatch returned error")
			return res, err
		}

		if err := addrMgr.TearDownAddressIPIfNetworkTierMismatch(); err != nil {
			log.Error(err, "TearDownAddressIPIfNetworkTierMismatch returned error")
			return res, err
		}
	}

	res.IP, res.Managed, err = addrMgr.HoldAddress()
	if err != nil {
		log.Error(err, "HoldAddress returned error")
		return res, err
	}

	res.Release = func() error {
		return addrMgr.ReleaseAddress()
	}
	return res, nil
}

func tearDownRulesIfNetworkTierMismatch(deleter ForwardingRuleDeleter, existingRules []*composite.ForwardingRule, tier cloud.NetworkTier) error {
	for _, rule := range existingRules {
		if rule == nil {
			continue
		}
		tierMatches := rule.NetworkTier == tier.ToGCEValue()
		if tierMatches {
			continue
		}

		if err := deleter.Delete(rule.Name); err != nil {
			return err
		}
	}
	return nil
}
