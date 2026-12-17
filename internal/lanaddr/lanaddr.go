// Package lanaddr enumerates and prioritizes LAN IPv4 addresses for Hub
// pairing and display. Real private LAN ranges come before generic addresses,
// which come before CGNAT/VPN/proxy TUN ranges; within the same priority,
// physical non-point-to-point interfaces are preferred.
package lanaddr

import (
	"net"
	"sort"
	"strings"
)

// Candidate is one IPv4 address on a network interface.
type Candidate struct {
	IP           string
	Interface    string
	PointToPoint bool
}

var virtualInterfacePrefixes = []string{
	"utun", "tun", "tap", "tailscale", "wg", "bridge", "docker", "veth",
	"awdl", "llw", "anpi",
}

// IsVirtualInterface reports whether the interface name looks like a
// tunnel/container/Apple virtual network interface.
func IsVirtualInterface(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	for _, prefix := range virtualInterfacePrefixes {
		if strings.HasPrefix(n, prefix) {
			return true
		}
	}
	return false
}

// Priority ranks an IPv4 address: lower is better.
// 0: 192.168.0.0/16, 1: 10.0.0.0/8, 2: 172.16.0.0/12, 3: other normal
// non-loopback/non-link-local IPv4, 4: 100.64.0.0/10 (CGNAT/Tailscale/VPN)
// and 198.18.0.0/15 (RFC 2544/proxy TUN).
func Priority(ipStr string) int {
	ip := net.ParseIP(strings.TrimSpace(ipStr))
	if ip == nil {
		return 5
	}
	v4 := ip.To4()
	if v4 == nil {
		return 5
	}
	switch {
	case v4[0] == 192 && v4[1] == 168:
		return 0
	case v4[0] == 10:
		return 1
	case v4[0] == 172 && v4[1] >= 16 && v4[1] <= 31:
		return 2
	case v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127:
		return 4
	case v4[0] == 198 && (v4[1] == 18 || v4[1] == 19):
		return 4
	default:
		return 3
	}
}

func less(a, b Candidate) bool {
	pa, pb := Priority(a.IP), Priority(b.IP)
	if pa != pb {
		return pa < pb
	}
	paPenalty := 0
	if a.PointToPoint || IsVirtualInterface(a.Interface) {
		paPenalty = 1
	}
	pbPenalty := 0
	if b.PointToPoint || IsVirtualInterface(b.Interface) {
		pbPenalty = 1
	}
	if paPenalty != pbPenalty {
		return paPenalty < pbPenalty
	}
	if a.IP != b.IP {
		return a.IP < b.IP
	}
	return a.Interface < b.Interface
}

// SortCandidates returns candidates in display priority order.
func SortCandidates(in []Candidate) []Candidate {
	out := append([]Candidate(nil), in...)
	sort.SliceStable(out, func(i, j int) bool { return less(out[i], out[j]) })
	return out
}

// URLs enumerates active interfaces and returns prioritized http://host:port
// URLs for non-loopback, non-link-local IPv4 addresses.
func URLs(port string) []string {
	if strings.TrimSpace(port) == "" {
		port = "8787"
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return []string{}
	}
	seen := map[string]bool{}
	candidates := []Candidate{}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil || ip.IsLoopback() {
				continue
			}
			v4 := ip.To4()
			if v4 == nil || v4.IsLinkLocalUnicast() {
				continue
			}
			ipStr := v4.String()
			if seen[ipStr] {
				continue
			}
			seen[ipStr] = true
			candidates = append(candidates, Candidate{
				IP:           ipStr,
				Interface:    iface.Name,
				PointToPoint: iface.Flags&net.FlagPointToPoint != 0,
			})
		}
	}
	sorted := SortCandidates(candidates)
	out := make([]string, 0, len(sorted))
	for _, c := range sorted {
		out = append(out, "http://"+net.JoinHostPort(c.IP, port))
	}
	return out
}
