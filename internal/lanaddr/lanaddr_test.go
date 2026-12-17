package lanaddr

import (
	"reflect"
	"testing"
)

func TestSortCandidatesPrefersRealLAN(t *testing.T) {
	in := []Candidate{
		{IP: "198.18.0.1", Interface: "utun4", PointToPoint: true},
		{IP: "100.64.0.5", Interface: "utun3", PointToPoint: true},
		{IP: "172.16.0.2", Interface: "en2"},
		{IP: "10.0.0.5", Interface: "en1"},
		{IP: "192.168.1.188", Interface: "en0"},
	}
	got := SortCandidates(in)
	want := []string{"192.168.1.188", "10.0.0.5", "172.16.0.2", "100.64.0.5", "198.18.0.1"}
	ips := make([]string, len(got))
	for i, c := range got {
		ips[i] = c.IP
	}
	if !reflect.DeepEqual(ips, want) {
		t.Fatalf("order=%v want=%v", ips, want)
	}
}

func TestSortCandidatesPhysicalBeforeVirtualAndPointToPoint(t *testing.T) {
	in := []Candidate{
		{IP: "10.0.0.2", Interface: "utun0", PointToPoint: true},
		{IP: "10.0.0.9", Interface: "en0"},
		{IP: "10.0.0.5", Interface: "en1", PointToPoint: true},
		{IP: "10.0.0.4", Interface: "en2"},
		{IP: "10.0.0.1", Interface: "en3"},
	}
	got := SortCandidates(in)
	want := []string{"10.0.0.1", "10.0.0.4", "10.0.0.9", "10.0.0.2", "10.0.0.5"}
	ips := make([]string, len(got))
	for i, c := range got {
		ips[i] = c.IP
	}
	if !reflect.DeepEqual(ips, want) {
		t.Fatalf("order=%v want=%v", ips, want)
	}
}

func TestPriorityAndVirtualNames(t *testing.T) {
	if Priority("192.168.1.10") != 0 || Priority("10.1.2.3") != 1 || Priority("172.31.0.1") != 2 ||
		Priority("8.8.8.8") != 3 || Priority("100.64.0.5") != 4 || Priority("198.18.0.1") != 4 {
		t.Fatal("priority mismatch")
	}
	for _, name := range []string{"utun3", "tun0", "tap1", "tailscale0", "wg0", "bridge0", "docker0", "veth12", "awdl0", "llw0", "anpi0"} {
		if !IsVirtualInterface(name) {
			t.Fatalf("%s should be virtual", name)
		}
	}
	if IsVirtualInterface("en0") || IsVirtualInterface("eth0") {
		t.Fatal("physical interfaces should not be virtual")
	}
}
