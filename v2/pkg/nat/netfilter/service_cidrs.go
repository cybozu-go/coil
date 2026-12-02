package netfilter

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ValidateServiceCIDRs checks that the effective cluster networks cover every
// Service CIDR in the selected families. An empty family selection requires no
// coverage. A nil ClusterNetworks receiver uses the configured defaults.
func (cn *ClusterNetworks) ValidateServiceCIDRs(cidrs []string, families []corev1.IPFamily) error {
	if len(families) == 0 {
		return nil
	}
	var checkV4, checkV6 bool
	for _, family := range families {
		if family == corev1.IPv4Protocol {
			checkV4 = true
		}
		if family == corev1.IPv6Protocol {
			checkV6 = true
		}
	}
	if len(cidrs) == 0 {
		return errors.New("no Service CIDRs were discovered")
	}
	effective := effectiveClusterNetworks(cn)
	v4, err := prefixesFromIPNets(effective.v4)
	if err != nil {
		return fmt.Errorf("invalid IPv4 cluster network: %w", err)
	}
	v6, err := prefixesFromIPNets(effective.v6)
	if err != nil {
		return fmt.Errorf("invalid IPv6 cluster network: %w", err)
	}
	for _, original := range cidrs {
		p, err := netip.ParsePrefix(original)
		if err != nil {
			return fmt.Errorf("invalid Service CIDR %q: %w", original, err)
		}
		if p.Addr().Is4In6() {
			return fmt.Errorf("invalid Service CIDR %q: IPv4-mapped IPv6 prefixes are unsupported", original)
		}
		if (p.Addr().Is4() && !checkV4) || (p.Addr().Is6() && !checkV6) {
			continue
		}
		p = p.Masked()
		candidates := v6
		if p.Addr().Is4() {
			candidates = v4
		}
		if !prefixUnionCovers(p, candidates) {
			return fmt.Errorf("service CIDR %q is not covered by --cluster-networks", original)
		}
	}
	return nil
}

// +kubebuilder:rbac:groups=networking.k8s.io,resources=servicecidrs,verbs=list;watch

// ValidateEgressClusterNetworks checks that the ServiceCIDRs in the selected
// families are covered by the configured cluster networks before configuring
// Egress NAT. An empty selection needs no validation; nil networks uses defaults.
func ValidateEgressClusterNetworks(ctx context.Context, reader client.Reader, networks *ClusterNetworks, families []corev1.IPFamily) error {
	if len(families) == 0 {
		return nil
	}
	cidrs, err := ListServiceCIDRs(ctx, reader)
	if err != nil {
		return fmt.Errorf("egress validation: discover ServiceCIDRs: %w", err)
	}

	if err := networks.ValidateServiceCIDRs(cidrs, families); err != nil {
		return fmt.Errorf("egress validation: check ServiceCIDR coverage: %w", err)
	}
	return nil
}

// GatewayFamilies returns the unique IP families of gateways for which the pod
// has an address, IPv4 first and then IPv6. A nil podIPv4 or podIPv6 means the
// pod has no address of that family, so gateways of that family are ignored.
// An empty result means no cluster network validation is needed.
func GatewayFamilies(gateways []net.IP, podIPv4, podIPv6 net.IP) []corev1.IPFamily {
	var hasV4, hasV6 bool
	for _, gw := range gateways {
		if gw.To4() != nil {
			hasV4 = true
		} else if len(gw) == net.IPv6len {
			hasV6 = true
		}
	}
	var families []corev1.IPFamily
	if hasV4 && podIPv4 != nil {
		families = append(families, corev1.IPv4Protocol)
	}
	if hasV6 && podIPv6 != nil {
		families = append(families, corev1.IPv6Protocol)
	}
	return families
}

func prefixesFromIPNets(nets []*net.IPNet) ([]netip.Prefix, error) {
	out := make([]netip.Prefix, 0, len(nets))
	for _, n := range nets {
		if n == nil {
			return nil, errors.New("nil network")
		}
		p, err := netip.ParsePrefix(n.String())
		if err != nil {
			return nil, err
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

// prefixUnionCovers determines whether the union of prefixes contains target.
// It recursively splits only branches intersected by a candidate, so even /0
// inputs cost at most the address width times the number of relevant prefixes.
func prefixUnionCovers(target netip.Prefix, candidates []netip.Prefix) bool {
	relevant := make([]netip.Prefix, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate.Addr().Is4() != target.Addr().Is4() {
			continue
		}
		candidate = candidate.Masked()
		if candidate.Bits() <= target.Bits() && candidate.Contains(target.Addr()) {
			return true
		}
		if target.Contains(candidate.Addr()) {
			relevant = append(relevant, candidate)
		}
	}
	return prefixUnionCoversRelevant(target, relevant)
}

func prefixUnionCoversRelevant(target netip.Prefix, candidates []netip.Prefix) bool {
	if len(candidates) == 0 {
		return false
	}
	for _, candidate := range candidates {
		if candidate.Bits() <= target.Bits() && candidate.Contains(target.Addr()) {
			return true
		}
	}
	width := 128
	if target.Addr().Is4() {
		width = 32
	}
	if target.Bits() >= width {
		return false
	}
	left, right := splitPrefix(target)
	var leftCandidates, rightCandidates []netip.Prefix
	for _, candidate := range candidates {
		if left.Contains(candidate.Addr()) {
			leftCandidates = append(leftCandidates, candidate)
		}
		if right.Contains(candidate.Addr()) {
			rightCandidates = append(rightCandidates, candidate)
		}
	}
	return prefixUnionCoversRelevant(left, leftCandidates) && prefixUnionCoversRelevant(right, rightCandidates)
}

func splitPrefix(p netip.Prefix) (netip.Prefix, netip.Prefix) {
	childBits := p.Bits() + 1
	left := netip.PrefixFrom(p.Masked().Addr(), childBits)
	addr := p.Masked().Addr()
	if addr.Is4() {
		b := addr.As4()
		b[p.Bits()/8] |= byte(1 << (7 - uint(p.Bits()%8)))
		addr = netip.AddrFrom4(b)
	} else {
		b := addr.As16()
		b[p.Bits()/8] |= byte(1 << (7 - uint(p.Bits()%8)))
		addr = netip.AddrFrom16(b)
	}
	return left, netip.PrefixFrom(addr, childBits)
}

// ErrNoServiceCIDRs is returned by ListServiceCIDRs if no ServiceCIDR objects
// were found in the cluster.
var ErrNoServiceCIDRs = errors.New("no ServiceCIDR objects are available")

// ListServiceCIDRs returns the CIDRs of all ServiceCIDR objects visible to
// reader. It returns ErrNoServiceCIDRs for an empty set and an error for an
// object without CIDRs. Pass a cache-backed reader to avoid API server calls.
func ListServiceCIDRs(ctx context.Context, reader client.Reader) ([]string, error) {
	var list networkingv1.ServiceCIDRList
	if err := reader.List(ctx, &list); err != nil {
		return nil, fmt.Errorf("list ServiceCIDRs: %w", err)
	}
	if len(list.Items) == 0 {
		return nil, ErrNoServiceCIDRs
	}

	var cidrs []string
	for _, item := range list.Items {
		if len(item.Spec.CIDRs) == 0 {
			return nil, fmt.Errorf("ServiceCIDR %q has no CIDRs", item.Name)
		}
		cidrs = append(cidrs, item.Spec.CIDRs...)
	}
	return cidrs, nil
}
