package main

import (
	"net"
	"testing"

	"github.com/miekg/dns"
)

func TestResponder(t *testing.T) {
	r := newResponder("Example's Label Printer (2.0)", "mailing-label-printer", "_ipp._tcp", "_universal", 8631, []string{"rp=ipp/print"},
		func() []net.IP { return []net.IP{net.IPv4(192, 0, 2, 1)} })
	for _, c := range []struct {
		name   string
		qtype  uint16
		answer uint16 // 0 means no reply
	}{
		{"_ipp._tcp.local.", dns.TypePTR, dns.TypePTR},
		{"_universal._sub._ipp._tcp.local.", dns.TypePTR, dns.TypePTR},
		{"_services._dns-sd._udp.local.", dns.TypePTR, dns.TypePTR},
		{r.instance, dns.TypeSRV, dns.TypeSRV},
		{r.instance, dns.TypeTXT, dns.TypeTXT},
		{"mailing-label-printer.local.", dns.TypeA, dns.TypeA},
		{"MAILING-LABEL-PRINTER.local.", dns.TypeA, dns.TypeA},
		{"mailing-label-printer.local.", dns.TypeAAAA, dns.TypeNSEC},
		{"other.local.", dns.TypeA, 0},
		{"_http._tcp.local.", dns.TypePTR, 0},
	} {
		// Go through wire format, which is where name escaping goes wrong.
		wire, err := new(dns.Msg).SetQuestion(c.name, c.qtype).Pack()
		if err != nil {
			t.Fatal(err)
		}
		q := new(dns.Msg)
		if err := q.Unpack(wire); err != nil {
			t.Fatal(err)
		}
		m := r.answer(q)
		if c.answer == 0 {
			if m != nil {
				t.Errorf("%s: unexpected reply %v", c.name, m)
			}
			continue
		}
		if m == nil || m.Answer[0].Header().Rrtype != c.answer {
			t.Errorf("%s type %d: got %v", c.name, c.qtype, m)
			continue
		}
		if _, err := m.Pack(); err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

func TestOnLink(t *testing.T) {
	_, lan, _ := net.ParseCIDR("192.168.7.20/24")
	addrs := []net.Addr{lan, &net.IPAddr{IP: net.IPv4(10, 0, 0, 1)}}
	for ip, want := range map[string]bool{"192.168.7.99": true, "192.168.8.1": false, "10.0.0.1": false, "100.64.0.5": false} {
		if got := onLink(addrs, net.ParseIP(ip)); got != want {
			t.Errorf("onLink(%s) = %v, want %v", ip, got, want)
		}
	}
}
