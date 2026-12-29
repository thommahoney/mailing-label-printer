package main

import (
	"bytes"
	"context"
	"log"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/miekg/dns"
	"golang.org/x/net/ipv4"
)

// responder answers mDNS (Bonjour) queries for one service. It exists because
// the common Go libraries don't answer address lookups for the name they
// announce, and macOS and iOS connect by that name.
type responder struct {
	instance, host string // full DNS names
	types          []string
	port           uint16
	txt            []string
	ips            func() []net.IP
}

const (
	// Seconds, as RFC 6762 recommends: short for records that name an address,
	// long for the rest, so the printer stays listed between searches.
	hostTTL    = 120
	serviceTTL = 4500
	cacheFlush = 1 << 15
)

// maxServiceName is the longest name DNS can carry in one label.
const maxServiceName = 63

var mdnsGroup = &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}

func newResponder(name, host, service, subtype string, port uint16, txt []string, ips func() []net.IP) *responder {
	var label strings.Builder
	for _, b := range []byte(name) {
		if strings.IndexByte(`. '@;()"\`, b) >= 0 {
			label.WriteByte('\\')
		}
		label.WriteByte(b)
	}
	return &responder{
		instance: label.String() + "." + service + ".local.",
		host:     host + ".local.",
		types:    []string{service + ".local.", subtype + "._sub." + service + ".local."},
		port:     port, txt: txt, ips: ips,
	}
}

// sameName compares names as they appear on the wire, ignoring case.
func sameName(a, b string) bool {
	pack := func(s string) []byte {
		buf := make([]byte, 256)
		n, err := dns.PackDomainName(s, buf, 0, nil, false)
		if err != nil {
			return nil
		}
		return bytes.ToLower(buf[:n])
	}
	x := pack(a)
	return x != nil && bytes.Equal(x, pack(b))
}

func header(name string, rrtype, class uint16, ttl uint32) dns.RR_Header {
	return dns.RR_Header{Name: name, Rrtype: rrtype, Class: class, Ttl: ttl}
}

func (r *responder) pointers(ttl uint32) []dns.RR {
	var out []dns.RR
	for _, t := range r.types {
		out = append(out, &dns.PTR{Hdr: header(t, dns.TypePTR, dns.ClassINET, ttl), Ptr: r.instance})
	}
	return out
}

func (r *responder) srv(ttl uint32) dns.RR {
	return &dns.SRV{Hdr: header(r.instance, dns.TypeSRV, dns.ClassINET|cacheFlush, ttl), Port: r.port, Target: r.host}
}

func (r *responder) text(ttl uint32) dns.RR {
	return &dns.TXT{Hdr: header(r.instance, dns.TypeTXT, dns.ClassINET|cacheFlush, ttl), Txt: r.txt}
}

func (r *responder) addresses(ttl uint32) []dns.RR {
	var out []dns.RR
	for _, ip := range r.ips() {
		out = append(out, &dns.A{Hdr: header(r.host, dns.TypeA, dns.ClassINET|cacheFlush, ttl), A: ip})
	}
	return out
}

// all is every record, for announcing or, with zero lifetimes, saying goodbye.
func (r *responder) all(service, host uint32) *dns.Msg {
	m := new(dns.Msg)
	m.Response, m.Authoritative = true, true
	m.Answer = append(r.pointers(service), r.srv(host), r.text(service))
	m.Answer = append(m.Answer, r.addresses(host)...)
	return m
}

// answer returns the reply to a query, or nil if it isn't about this service.
func (r *responder) answer(q *dns.Msg) *dns.Msg {
	m := new(dns.Msg)
	m.Response, m.Authoritative = true, true
	for _, question := range q.Question {
		is := func(t uint16) bool { return question.Qtype == t || question.Qtype == dns.TypeANY }
		switch {
		case sameName(question.Name, "_services._dns-sd._udp.local.") && is(dns.TypePTR):
			m.Answer = append(m.Answer, &dns.PTR{Hdr: header(question.Name, dns.TypePTR, dns.ClassINET, serviceTTL), Ptr: r.types[0]})
		case sameName(question.Name, r.instance):
			if is(dns.TypeSRV) {
				m.Answer = append(m.Answer, r.srv(hostTTL))
			}
			if is(dns.TypeTXT) {
				m.Answer = append(m.Answer, r.text(serviceTTL))
			}
			m.Extra = append(m.Extra, r.addresses(hostTTL)...)
		case sameName(question.Name, r.host):
			// Say outright that only IPv4 exists, so nobody waits for IPv6.
			only4 := &dns.NSEC{Hdr: header(r.host, dns.TypeNSEC, dns.ClassINET|cacheFlush, hostTTL), NextDomain: r.host, TypeBitMap: []uint16{dns.TypeA}}
			if is(dns.TypeA) {
				m.Answer = append(m.Answer, r.addresses(hostTTL)...)
				m.Extra = append(m.Extra, only4)
			} else {
				m.Answer = append(m.Answer, only4)
			}
		default:
			for i, t := range r.types {
				if sameName(question.Name, t) && is(dns.TypePTR) && !knows(q, t, r.instance) {
					m.Answer = append(m.Answer, r.pointers(serviceTTL)[i])
					m.Extra = append(m.Extra, r.srv(hostTTL), r.text(serviceTTL))
					m.Extra = append(m.Extra, r.addresses(hostTTL)...)
				}
			}
		}
	}
	if len(m.Answer) == 0 {
		return nil
	}
	return m
}

// knows reports whether the asker already listed this pointer as known.
func knows(q *dns.Msg, name, target string) bool {
	return slices.ContainsFunc(q.Answer, func(rr dns.RR) bool {
		p, ok := rr.(*dns.PTR)
		return ok && p.Hdr.Ttl >= serviceTTL/2 && sameName(p.Hdr.Name, name) && sameName(p.Ptr, target)
	})
}

// legacy adapts a reply for ordinary DNS clients, which expect their question
// echoed and don't understand the cache-flush bit.
func legacy(reply, q *dns.Msg) {
	reply.Id, reply.Question = q.Id, q.Question
	for _, rr := range append(slices.Clone(reply.Answer), reply.Extra...) {
		rr.Header().Class &^= cacheFlush
		rr.Header().Ttl = min(rr.Header().Ttl, 10)
	}
}

// onLink reports whether ip is inside one of an interface's own networks.
func onLink(addrs []net.Addr, ip net.IP) bool {
	return slices.ContainsFunc(addrs, func(a net.Addr) bool {
		n, ok := a.(*net.IPNet)
		return ok && n.Contains(ip)
	})
}

// run announces the service on ifc and answers queries until ctx ends.
func (r *responder) run(ctx context.Context, ifc *net.Interface) error {
	conn, err := net.ListenMulticastUDP("udp4", ifc, mdnsGroup)
	if err != nil {
		return err
	}
	defer conn.Close()
	pc := ipv4.NewPacketConn(conn)
	if err := pc.SetMulticastInterface(ifc); err != nil {
		return err
	}
	_ = pc.SetMulticastTTL(255)
	_ = pc.SetMulticastLoopback(true) // other programs on this host look too

	send := func(m *dns.Msg, to *net.UDPAddr) {
		m.Compress = true
		if b, err := m.Pack(); err != nil {
			log.Printf("mdns: %v", err)
		} else if _, err := conn.WriteToUDP(b, to); err != nil && ctx.Err() == nil {
			log.Printf("mdns: %v", err)
		}
	}

	go func() {
		buf := make([]byte, 9000)
		for {
			n, from, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			// Only neighbours get answers: this socket also hears queries
			// sent straight to the host's other addresses, such as a VPN's.
			if addrs, err := ifc.Addrs(); err != nil || !onLink(addrs, from.IP) {
				continue
			}
			q := new(dns.Msg)
			if q.Unpack(buf[:n]) != nil || q.Response {
				continue
			}
			reply := r.answer(q)
			if reply == nil {
				continue
			}
			if from.Port != mdnsGroup.Port {
				legacy(reply, q)
				send(reply, from)
			} else {
				send(reply, mdnsGroup)
			}
		}
	}()

	// Announce a few times at first, then again whenever the address changes.
	var last []net.IP
	for i := 0; ; i++ {
		ips := r.ips()
		if len(ips) > 0 && (i < 3 || !slices.EqualFunc(ips, last, net.IP.Equal)) {
			send(r.all(serviceTTL, hostTTL), mdnsGroup)
			last = ips
		}
		wait := time.Second
		if i >= 3 {
			wait = 15 * time.Second
		}
		select {
		case <-ctx.Done():
			send(r.all(0, 0), mdnsGroup)
			return nil
		case <-time.After(wait):
		}
	}
}

// advertise announces the printer on the LAN so it shows up in print dialogs.
func advertise(ctx context.Context, p *Printer, iface, port string) {
	for len(interfaceHosts(iface)) == 0 {
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
	ifc, err := net.InterfaceByName(iface)
	if err != nil {
		log.Printf("not announcing the printer: %v", err)
		return
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		log.Printf("not announcing the printer: bad port %q", port)
		return
	}
	txt := []string{
		"txtvers=1", "qtotal=1", "rp=" + strings.TrimPrefix(ippPath, "/"), "ty=" + p.name, "product=(" + p.name + ")", "note=",
		"pdl=application/pdf,image/urf,image/pwg-raster,image/jpeg,image/png", "URF=" + urfSupport, "UUID=" + p.uuid,
		"Color=F", "Duplex=F", "Copies=T", "kind=document,label", "PaperMax=legal-A4", "priority=50",
	}
	// The _universal subtype is what iPhones and iPads look for.
	r := newResponder(p.name, "mailing-label-printer", "_ipp._tcp", "_universal", uint16(n), txt, func() []net.IP {
		var ips []net.IP
		for _, h := range interfaceHosts(iface) {
			if ip := net.ParseIP(h).To4(); ip != nil {
				ips = append(ips, ip)
			}
		}
		return ips
	})
	log.Printf("announcing %q on %s", p.name, iface)
	if err := r.run(ctx, ifc); err != nil {
		log.Printf("not announcing the printer: %v", err)
	}
}
