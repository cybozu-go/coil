package netfilter

import (
	"errors"
	"fmt"
	"net"
	"syscall"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"github.com/vishvananda/netlink"

	"github.com/cybozu-go/coil/v2/pkg/fou"
)

// NAT servers verify the source addresses of packets from clients to prevent
// clients from spoofing the source address of the tunneled packets.
//
// The pairs of the FoU tunnel link and the IP address of clients are kept in
// an nftables set, and a single rule in each chain looks up the set.  Do not
// add rules for each client; rules are evaluated one by one for every packet,
// so the cost per packet would grow with the number of clients.
//
// This is used for both iptables and nftables backends.  The objects are in a
// dedicated table to keep them apart from the tables managed by iptables-nft.
//
//	table ip coil-egress {
//		set peers {
//			type ifname . ipv4_addr
//			elements = { "fou4_0a000001" . 10.0.0.1 }
//		}
//		chain forward {
//			type filter hook forward priority filter; policy accept;
//			iifname "fou4_*" iifname . ip saddr != @peers counter drop
//		}
//		chain input {
//			type filter hook input priority filter; policy accept;
//			iifname "fou4_*" iifname . ip saddr != @peers counter drop
//		}
//	}
const (
	// PeerSrcTable is the name of the nftables table for the source address verification.
	PeerSrcTable = "coil-egress"
	// PeerSrcForwardChain is the name of the chain to verify packets forwarded by the egress Pod.
	PeerSrcForwardChain = "forward"
	// PeerSrcInputChain is the name of the chain to verify packets delivered to the egress Pod.
	PeerSrcInputChain = "input"

	peerSrcSet = "peers"

	// peerSrcIPRegister follows nftRegister, which holds the interface name,
	// so that both are looked up as a concatenated key.
	peerSrcIPRegister = nftRegister + 1
)

// setupPeerSrcVerification sets up the rules to drop packets from the FoU
// tunnel links unless the pair of the link and the source address is
// registered by addPeerSrc.  This is idempotent and keeps the registered pairs.
func setupPeerSrcVerification(family int) error {
	conn, err := nftables.New()
	if err != nil {
		return fmt.Errorf("failed to create nftables connection: %w", err)
	}

	set, err := newPeerSrcSet(family)
	if err != nil {
		return err
	}

	linkPrefix := fou.FoU4LinkPrefix
	var offset, length uint32 = ipv4SrcOffset, ipv4SrcLen
	if family == netlink.FAMILY_V6 {
		linkPrefix = fou.FoU6LinkPrefix
		offset, length = ipv6SrcOffset, ipv6SrcLen
	}

	conn.AddTable(set.Table)
	if err := conn.AddSet(set, nil); err != nil {
		return fmt.Errorf("failed to add set %s: %w", set.Name, err)
	}

	chains := []*nftables.Chain{
		{
			Name:     PeerSrcForwardChain,
			Table:    set.Table,
			Type:     nftables.ChainTypeFilter,
			Hooknum:  nftables.ChainHookForward,
			Priority: nftables.ChainPriorityFilter,
		},
		{
			Name:     PeerSrcInputChain,
			Table:    set.Table,
			Type:     nftables.ChainTypeFilter,
			Hooknum:  nftables.ChainHookInput,
			Priority: nftables.ChainPriorityFilter,
		},
	}
	for _, c := range chains {
		conn.AddChain(c)
		conn.FlushChain(c)
		conn.AddRule(&nftables.Rule{
			Table:    c.Table,
			Chain:    c,
			UserData: []byte(RuleTagPeerSrc),
			Exprs: []expr.Any{
				&expr.Meta{
					Key:      expr.MetaKeyIIFNAME,
					Register: nftRegister,
				},
				// Without the trailing NUL, this matches any name with the prefix.
				&expr.Cmp{
					Op:       expr.CmpOpEq,
					Register: nftRegister,
					Data:     []byte(linkPrefix),
				},
				&expr.Payload{
					DestRegister: peerSrcIPRegister,
					Base:         expr.PayloadBaseNetworkHeader,
					Offset:       offset,
					Len:          length,
				},
				&expr.Lookup{
					SourceRegister: nftRegister,
					SetName:        set.Name,
					SetID:          set.ID,
					Invert:         true,
				},
				&expr.Counter{},
				&expr.Verdict{
					Kind: expr.VerdictDrop,
				},
			},
		})
	}

	if err := conn.Flush(); err != nil {
		return fmt.Errorf("failed to flush nftables rules: %w", err)
	}
	return nil
}

// addPeerSrc accepts packets from the FoU tunnel link of a client if their
// source address is the client's address.  This is idempotent.
func addPeerSrc(family int, linkName string, ip net.IP) error {
	conn, err := nftables.New()
	if err != nil {
		return fmt.Errorf("failed to create nftables connection: %w", err)
	}

	set, err := newPeerSrcSet(family)
	if err != nil {
		return err
	}

	if err := conn.SetAddElements(set, peerSrcElements(linkName, ip)); err != nil {
		return fmt.Errorf("failed to add %s on %s to set %s: %w", ip, linkName, set.Name, err)
	}
	if err := conn.Flush(); err != nil {
		return fmt.Errorf("failed to add %s on %s to set %s: %w", ip, linkName, set.Name, err)
	}
	return nil
}

// removePeerSrc reverts addPeerSrc.  This is idempotent.
func removePeerSrc(family int, linkName string, ip net.IP) error {
	conn, err := nftables.New()
	if err != nil {
		return fmt.Errorf("failed to create nftables connection: %w", err)
	}

	set, err := newPeerSrcSet(family)
	if err != nil {
		return err
	}

	if err := conn.SetDeleteElements(set, peerSrcElements(linkName, ip)); err != nil {
		return fmt.Errorf("failed to delete %s on %s from set %s: %w", ip, linkName, set.Name, err)
	}
	if err := conn.Flush(); err != nil && !errors.Is(err, syscall.ENOENT) {
		return fmt.Errorf("failed to delete %s on %s from set %s: %w", ip, linkName, set.Name, err)
	}
	return nil
}

func newPeerSrcSet(family int) (*nftables.Set, error) {
	nf, err := netlinkToNFTablesFamily(family)
	if err != nil {
		return nil, err
	}

	addrType := nftables.TypeIPAddr
	if nf == nftables.TableFamilyIPv6 {
		addrType = nftables.TypeIP6Addr
	}
	keyType, err := nftables.ConcatSetType(nftables.TypeIFName, addrType)
	if err != nil {
		return nil, fmt.Errorf("failed to create the key type of set %s: %w", peerSrcSet, err)
	}

	return &nftables.Set{
		Table: &nftables.Table{Family: nf, Name: PeerSrcTable},
		Name:  peerSrcSet,
		// ID identifies the set within a transaction, and we use only one set.
		// If this is zero, AddSet updates a global variable without locking.
		ID:            1,
		KeyType:       keyType,
		Concatenation: true,
	}, nil
}

func peerSrcElements(linkName string, ip net.IP) []nftables.SetElement {
	addr := ip.To4()
	if addr == nil {
		addr = ip.To16()
	}
	return []nftables.SetElement{{Key: append(ifname(linkName), addr...)}}
}
