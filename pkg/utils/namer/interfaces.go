/*
Copyright 2019 The Kubernetes Authors.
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

package namer

import v1 "k8s.io/api/networking/v1"

// IngressFrontendNamer is an interface to name GCE frontend resources.
type IngressFrontendNamer interface {
	// ForwardingRule returns the name of the gce forwarding rule for given protocol.
	ForwardingRule(protocol NamerProtocol) string
	// TargetProxy returns the name of the gce target proxy for given protocol.
	TargetProxy(protocol NamerProtocol) string
	// UrlMap returns the name of the URL Map.
	UrlMap() string
	// RedirectUrlMap returns the name of the URL Map and if the namer supports naming redirectUrlMap
	RedirectUrlMap() (string, bool)
	// SSLCertName returns the SSL certificate name given secret hash.
	SSLCertName(secretHash string) string
	// IsCertNameForLB returns true if certName belongs to this ingress.
	IsCertNameForLB(certName string) bool
	// IsLegacySSLCert returns true if certName follows the older naming convention
	// and cert is managed by this ingress.
	// old naming convention is of the form k8s-ssl-<lbName> or k8s-ssl-1-<lbName>.
	IsLegacySSLCert(certName string) bool
	// LoadBalancer returns load-balancer name for the ingress.
	LoadBalancer() LoadBalancerName
	// IsValidLoadBalancer returns if the derived loadbalancer is valid.
	IsValidLoadBalancer() bool
}

// IngressFrontendNamerFactory is an interface to create a front namer for an Ingress
// a load balancer.
type IngressFrontendNamerFactory interface {
	// Namer returns IngressFrontendNamer for given ingress.
	Namer(ing *v1.Ingress) IngressFrontendNamer
	// NamerForLoadBalancer returns IngressFrontendNamer given a load-balancer
	// name. This used only for v1 naming scheme.
	NamerForLoadBalancer(loadBalancer LoadBalancerName) IngressFrontendNamer
}

// BackendNamer is an interface to name GCE backend resources. It wraps backend
// naming policy of namer.Namer.
type BackendNamer interface {
	NonDefaultSubnetNEGNamer

	// IGBackend constructs the name for a backend service targeting instance groups.
	IGBackend(nodePort int64) string
	// NEG returns the gce neg name based on the service namespace, name
	// and target port.
	NEG(namespace, name string, Port int32) string
	// RXLBBackendName returns the Regional External Ingress backend name,
	// based on the service namespace, name and target port.
	RXLBBackendName(namespace, name string, port int32) string
	// L4Backend returns the name for L4 LB backend resources, based on the service namespace and name.
	// It supports ILB with subsetting enabled (VM_IP_NEGs) and NetLB with RBS enabled.
	// The second output parameter indicates if the namer is supported.
	L4Backend(namespace, name string) string
	// InstanceGroup constructs the name for an Instance Group.
	InstanceGroup() string
	// NamedPort returns the name for a named port.
	NamedPort(port int64) string
	// NameBelongsToEntity checks if a given backend resource name is tagged with
	// this principal entity's UID.
	NameBelongsToEntity(resourceName string) bool
}

type NonDefaultSubnetNEGNamer interface {
	// NonDefaultSubnetNEG returns the gce neg name for NEGs created in non-default
	// subnet.
	NonDefaultSubnetNEG(namespace, name, subnetName string, port int32) (string, error)
	// NonDefaultSubnetCustomNEG returns the gce neg name for custom NEGs created
	// in non-default subnets.
	NonDefaultSubnetCustomNEG(customNEGName, subnetName string) (string, error)
}

// V1FrontendNamer wraps frontend naming policy helper functions of namer.Namer.
type V1FrontendNamer interface {
	// LoadBalancer constructs a loadbalancer name from the given ingress key.
	LoadBalancer(ingKey string) LoadBalancerName
	// LoadBalancerForURLMap returns the loadbalancer name for given URL map.
	LoadBalancerForURLMap(urlMap string) LoadBalancerName
	// NameBelongsToEntity checks if a given frontend resource name is tagged with
	// this principal entity's UID.
	NameBelongsToEntity(resourceName string) bool
}

// L4ResourcesNamer is an interface to name L4 LoadBalancing resources.
type L4ResourcesNamer interface {
	// BackendNamer is included so implementations of this interface can be used along with backendPools for linking VM_IP_NEGs.
	BackendNamer
	// L4ForwardingRule returns the name of the forwarding rule for the given service and protocol.
	L4ForwardingRule(namespace, name, protocol string) string
	// L4NetLBPrimaryForwardingRule returns the primary single-protocol NetLB
	// forwarding rule (and controller-managed static IP address) name for a
	// service with the given UID.
	L4NetLBPrimaryForwardingRule(serviceUID string) string
	// L4Firewall returns the name of the firewall rule for the given service
	L4Firewall(namespace, name string) string
	// L4FirewallDeny returns the name of the Deny Firewall Rule for given namespace/name
	L4FirewallDeny(namespace, name string) string
	// L4IPv6Firewall returns the name of the ipv6 firewall rule for the given service
	L4IPv6Firewall(namespace, name string) string
	// L4IPv6FirewallDeny returns the name of the IPv6 Deny Firewall Rule for given namespace/name
	L4IPv6FirewallDeny(namespace, name string) string
	// L4HealthCheck returns the names of the Healthcheck
	L4HealthCheck(namespace, name string, shared bool) string
	// L4HealthCheckFirewall returns the names of the Healthcheck Firewall
	L4HealthCheckFirewall(namespace, name string, shared bool) string
	// L4IPv6ForwardingRule returns the name of the IPv6 forwarding rule for the given service and protocol.
	L4IPv6ForwardingRule(namespace, name, protocol string) string
	// L4IPv6HealthCheckFirewall returns the name of the IPv6 L4 LB health check firewall rule.
	L4IPv6HealthCheckFirewall(namespace, name string, shared bool) string
	// L4IPv6HealthCheckFirewallLong returns the name of the IPv6 L4 LB health check
	// firewall rule that stays unique for long namespace/name combinations.
	L4IPv6HealthCheckFirewallLong(namespace, name string, shared bool) string
	// IsNEG returns if the given name is a VM_IP_NEG name.
	IsNEG(name string) bool
}

type ServiceAttachmentNamer interface {
	// ServiceAttachment returns the name of the GCE Service Attachment resource for the given namespace,
	// name, and Service Attachment CR UID
	ServiceAttachment(namespace, name, saUID string) string
}
