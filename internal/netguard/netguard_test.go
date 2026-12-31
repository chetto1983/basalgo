package netguard

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
)

// One row for each class and IANA block, plus the public neighbours just outside.
func TestClassify(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		ip     string // empty: the zero Addr
		reason string // empty: may be dialed
	}{
		{"invalid zero addr", "", "invalid_target"},

		{"public v4", "8.8.8.8", ""},
		{"public v4 example", "93.184.216.34", ""},
		{"public v6", "2606:4700:4700::1111", ""},
		{"public v6 first block after 2001::/23", "2001:200::1", ""},

		{"loopback v4", "127.0.0.1", "loopback"},
		{"loopback v6", "::1", "loopback"},
		{"link-local metadata v4", "169.254.169.254", "link_local"},
		{"link-local v6", "fe80::1", "link_local"},
		{"link-local v6 with zone", "fe80::1%eth0", "link_local"},
		{"link-local multicast v4", "224.0.0.1", "link_local"},
		{"link-local multicast v6", "ff02::1", "link_local"},
		{"private 10/8", "10.0.0.5", "private"},
		{"private 172.16/12", "172.16.3.4", "private"},
		{"private 192.168/16", "192.168.1.10", "private"},
		{"unique-local v6", "fc00::1", "private"},
		{"v6 metadata range", "fd00:ec2::254", "private"},
		{"multicast v4", "239.0.0.1", "multicast"},
		{"multicast v6", "ff0e::1", "multicast"},
		{"unspecified v4", "0.0.0.0", "unspecified"},
		{"unspecified v6", "::", "unspecified"},
		{"cgnat", "100.64.0.1", "cgnat"},
		{"this network", "0.1.2.3", "this_network"},

		{"mapped metadata", "::ffff:169.254.169.254", "link_local"},
		{"mapped loopback", "::ffff:127.0.0.1", "loopback"},
		{"mapped private", "::ffff:10.0.0.1", "private"},
		{"mapped cgnat", "::ffff:100.64.0.1", "cgnat"},
		{"mapped this network", "::ffff:0.1.2.3", "this_network"},
		{"mapped reserved", "::ffff:198.18.0.1", "reserved"},
		{"mapped public", "::ffff:8.8.8.8", ""},

		{"nat64 metadata", "64:ff9b::a9fe:a9fe", "link_local"},
		{"nat64 loopback", "64:ff9b::7f00:1", "loopback"},
		{"nat64 private", "64:ff9b::a00:1", "private"},
		{"nat64 cgnat", "64:ff9b::6440:1", "cgnat"},
		{"nat64 this network", "64:ff9b::1:203", "this_network"},
		{"nat64 public stays dialable for DNS64", "64:ff9b::808:808", ""},
		{"nat64 local-use prefix", "64:ff9b:1::a9fe:a9fe", "reserved"},

		{"6to4 metadata", "2002:a9fe:a9fe::1", "link_local"},
		{"6to4 loopback", "2002:7f00:1::1", "loopback"},
		{"6to4 private", "2002:c0a8:101::1", "private"},
		{"6to4 public", "2002:808:808::1", ""},

		{"ietf protocol assignments", "192.0.0.1", "reserved"},
		{"nat64 discovery", "192.0.0.170", "reserved"},
		{"test-net-1", "192.0.2.1", "reserved"},
		{"6a44 relay", "192.88.99.2", "reserved"},
		{"deprecated 6to4 relay anycast is not in the table", "192.88.99.1", ""},
		{"benchmarking low", "198.18.0.1", "reserved"},
		{"benchmarking high", "198.19.255.255", "reserved"},
		{"below benchmarking", "198.17.255.255", ""},
		{"above benchmarking", "198.20.0.1", ""},
		{"test-net-2", "198.51.100.1", "reserved"},
		{"test-net-3", "203.0.113.1", "reserved"},
		{"class e", "240.0.0.1", "reserved"},
		{"limited broadcast", "255.255.255.255", "reserved"},

		{"teredo", "2001:0:4136:e378:8000:63bf:3fff:fdd2", "reserved"},
		{"v6 benchmarking", "2001:2::1", "reserved"},
		{"v6 documentation", "2001:db8::1", "reserved"},
		{"v6 documentation 3fff", "3fff::1", "reserved"},

		{"discard-only", "100::1", "reserved"},
		{"dummy prefix", "100:0:0:1::1", "reserved"},
		{"srv6 sids", "5f00::1", "reserved"},
		{"deprecated site-local", "fec0::1", "reserved"},
		{"ipv4-compatible loopback", "::7f00:1", "reserved"},
		{"unallocated 4000::/3", "4000::1", "reserved"},
		{"global v6 with zone", "2606:4700:4700::1111%eth0", "reserved"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var ip netip.Addr
			if tc.ip != "" {
				ip = netip.MustParseAddr(tc.ip)
			}
			reason, blocked := Classify(ip)
			if reason != tc.reason || blocked != (tc.reason != "") {
				t.Fatalf("Classify(%s) = (%q, %v), want (%q, %v)", tc.ip, reason, blocked, tc.reason, tc.reason != "")
			}
		})
	}
}

func TestDialerRefusesWhatANameResolvesTo(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	_, port, _ := net.SplitHostPort(server.Listener.Addr().String())
	if _, err := Dialer().Dial("tcp", net.JoinHostPort("localhost", port)); !errors.Is(err, ErrBlocked) {
		t.Errorf("dial = %v", err)
	}
}
