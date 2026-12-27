package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"log"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Pure-Go RFC 6762 / RFC 6763 mDNS (Bonjour / DNS-SD) Responder
// Makes the Kobra S1 appear automatically in OrcaSlicer's "Browse..." Network Lookup
// under Octo/Klipper (_octoprint._tcp.local), Moonraker (_moonraker._tcp.local),
// HTTP (_http._tcp.local), and resolves http://opens1.local on the LAN!

const (
	mdnsAddrStr = "224.0.0.251:5353"
	mdnsHost    = "opens1.local."
	mdnsInst    = "Kobra S1 (OpenS1)"

	dnsTypeA   = 1
	dnsTypePTR = 12
	dnsTypeTXT = 16
	dnsTypeSRV = 33
	dnsTypeANY = 255

	dnsClassIN         = 1
	dnsClassCacheFlush = 0x8001
)

type mdnsService struct {
	Service  string // e.g. "_octoprint._tcp.local."
	Instance string // e.g. "Kobra S1 (OpenS1)._octoprint._tcp.local."
	Port     uint16
	TXT      []string
}

type mdnsStats struct {
	mu              sync.RWMutex
	Active          bool     `json:"active"`
	LocalIP         string   `json:"local_ip"`
	SockNotes       string   `json:"sock_notes"`
	RxPackets       uint64   `json:"rx_packets"`
	RxQueries       uint64   `json:"rx_queries"`
	TxReplies       uint64   `json:"tx_replies"`
	TxAnnouncements uint64   `json:"tx_announcements"`
	TxErrors        uint64   `json:"tx_errors"`
	LastError       string   `json:"last_error"`
	RecentQueries   []string `json:"recent_queries"`
}

var globalMDNSStats mdnsStats

func getMDNSStatus() map[string]any {
	globalMDNSStats.mu.RLock()
	out := map[string]any{
		"active":           globalMDNSStats.Active,
		"local_ip":         globalMDNSStats.LocalIP,
		"sock_notes":       globalMDNSStats.SockNotes,
		"rx_packets":       globalMDNSStats.RxPackets,
		"rx_queries":       globalMDNSStats.RxQueries,
		"tx_replies":       globalMDNSStats.TxReplies,
		"tx_announcements": globalMDNSStats.TxAnnouncements,
		"tx_errors":        globalMDNSStats.TxErrors,
		"last_error":       globalMDNSStats.LastError,
		"recent_queries":   append([]string(nil), globalMDNSStats.RecentQueries...),
	}
	globalMDNSStats.mu.RUnlock()
	if runtime.GOOS == "linux" {
		if b, err := os.ReadFile("/proc/net/igmp"); err == nil {
			out["proc_igmp"] = string(b)
		}
		if b, err := os.ReadFile("/proc/net/udp"); err == nil {
			out["proc_udp"] = string(b)
		}
		if b, err := os.ReadFile("/proc/net/route"); err == nil {
			out["proc_route"] = string(b)
		}
	}
	return out
}

func getMDNSServices() []mdnsService {
	return []mdnsService{
		{
			Service:  "_octoprint._tcp.local.",
			Instance: mdnsInst + "._octoprint._tcp.local.",
			Port:     80,
			TXT: []string{
				"version=1.9.0 (OpenS1 " + OpenS1Version + ")",
				"path=/",
				"api=0.1",
				"product=Anycubic Kobra S1",
			},
		},
		{
			Service:  "_moonraker._tcp.local.",
			Instance: mdnsInst + "._moonraker._tcp.local.",
			Port:     7125,
			TXT: []string{
				"version=" + OpenS1Version,
				"path=/",
				"product=Anycubic Kobra S1",
			},
		},
		{
			Service:  "_http._tcp.local.",
			Instance: mdnsInst + "._http._tcp.local.",
			Port:     80,
			TXT: []string{
				"path=/",
				"product=OpenS1 Kobra S1",
			},
		},
	}
}

func StartMDNS(ctx context.Context) {
	go func() {
		mcastAddr, err := net.ResolveUDPAddr("udp4", mdnsAddrStr)
		if err != nil {
			return
		}
		var conn *net.UDPConn
		var notes string
		var localIPStr string
		// Wait until Wi-Fi has an IPv4 address so IP_ADD_MEMBERSHIP binds to wlan0
		for {
			select {
			case <-ctx.Done():
				return
			default:
			}
			localIPStr = getLocalIP()
			ip := net.ParseIP(localIPStr)
			if ip != nil {
				conn, notes, err = openMDNSUnifiedConn(ip)
				if err == nil {
					break
				}
				globalMDNSStats.mu.Lock()
				globalMDNSStats.LastError = err.Error()
				globalMDNSStats.mu.Unlock()
			}
			time.Sleep(2 * time.Second)
		}
		defer conn.Close()

		globalMDNSStats.mu.Lock()
		globalMDNSStats.Active = true
		globalMDNSStats.LocalIP = localIPStr
		globalMDNSStats.SockNotes = notes
		globalMDNSStats.mu.Unlock()

		log.Printf("[mdns] Bonjour responder active (%s -> %s, IP=%s, notes=%q)",
			mdnsHost, mdnsInst, localIPStr, notes)

		go func() {
			<-ctx.Done()
			conn.Close()
		}()

		// Send periodic unsolicited mDNS announcements so OrcaSlicer discovers immediately
		go func() {
			for i := 0; i < 4; i++ {
				sendAllAnnouncements(conn, mcastAddr)
				time.Sleep(2 * time.Second)
			}
			t := time.NewTicker(30 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					sendAllAnnouncements(conn, mcastAddr)
				}
			}
		}()

		buf := make([]byte, 4096)
		for {
			n, src, err := conn.ReadFromUDP(buf)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				time.Sleep(200 * time.Millisecond)
				continue
			}
			if n < 12 {
				continue
			}
			globalMDNSStats.mu.Lock()
			globalMDNSStats.RxPackets++
			globalMDNSStats.mu.Unlock()
			handleMDNSPacket(conn, mcastAddr, src, buf[:n])
		}
	}()
}

func getLocalIPv4Bytes() [4]byte {
	ip := net.ParseIP(getLocalIP()).To4()
	if ip == nil {
		return [4]byte{}
	}
	return [4]byte{ip[0], ip[1], ip[2], ip[3]}
}

func writeMDNS(conn *net.UDPConn, pkt []byte, dst *net.UDPAddr, isAnnounce bool) {
	if len(pkt) == 0 || dst == nil {
		return
	}
	if _, err := conn.WriteToUDP(pkt, dst); err != nil {
		globalMDNSStats.mu.Lock()
		globalMDNSStats.TxErrors++
		globalMDNSStats.LastError = err.Error()
		globalMDNSStats.mu.Unlock()
		return
	}
	globalMDNSStats.mu.Lock()
	if isAnnounce {
		globalMDNSStats.TxAnnouncements++
	} else {
		globalMDNSStats.TxReplies++
	}
	globalMDNSStats.mu.Unlock()
}

func sendAllAnnouncements(conn *net.UDPConn, dst *net.UDPAddr) {
	ip4 := getLocalIPv4Bytes()
	if ip4 == ([4]byte{}) {
		return
	}
	for _, svc := range getMDNSServices() {
		pkt := buildServiceResponse(0, svc, ip4, true)
		writeMDNS(conn, pkt, dst, true)
	}
}

func handleMDNSPacket(conn *net.UDPConn, mcastAddr, src *net.UDPAddr, pkt []byte) {
	id := binary.BigEndian.Uint16(pkt[0:2])
	flags := binary.BigEndian.Uint16(pkt[2:4])
	if (flags & 0x8000) != 0 {
		return // Ignore DNS responses (only handle queries)
	}
	qdCount := int(binary.BigEndian.Uint16(pkt[4:6]))
	if qdCount == 0 || qdCount > 32 {
		return
	}
	ip4 := getLocalIPv4Bytes()
	if ip4 == ([4]byte{}) {
		return
	}
	// Ignore packets originating from our own IP to avoid self-loops
	if src != nil {
		if src4 := src.IP.To4(); src4 != nil && bytes.Equal(src4, ip4[:]) {
			return
		}
	}

	svcs := getMDNSServices()
	off := 12
	for i := 0; i < qdCount && off < len(pkt); i++ {
		qname, nextOff, ok := decodeDNSName(pkt, off)
		if !ok || nextOff+4 > len(pkt) {
			break
		}
		qtype := binary.BigEndian.Uint16(pkt[nextOff : nextOff+2])
		_ = binary.BigEndian.Uint16(pkt[nextOff+2 : nextOff+4])
		off = nextOff + 4

		qn := strings.ToLower(qname)
		globalMDNSStats.mu.Lock()
		globalMDNSStats.RxQueries++
		entry := ""
		if src != nil {
			entry = src.String() + " " + qn
		} else {
			entry = qn
		}
		globalMDNSStats.RecentQueries = append(globalMDNSStats.RecentQueries, entry)
		if len(globalMDNSStats.RecentQueries) > 15 {
			globalMDNSStats.RecentQueries = globalMDNSStats.RecentQueries[len(globalMDNSStats.RecentQueries)-15:]
		}
		globalMDNSStats.mu.Unlock()

		sendReply := func(resp []byte) {
			if len(resp) == 0 {
				return
			}
			// Reply BOTH directly (unicast to querier — bypasses flaky Wi-Fi multicast buffering
			// and hits OrcaSlicer's bound UDP:5353 socket immediately!) AND multicast to 224.0.0.251:5353.
			if src != nil && src.IP != nil && src.Port > 0 {
				writeMDNS(conn, resp, src, false)
			}
			writeMDNS(conn, resp, mcastAddr, false)
		}

		// Service enumeration query
		if qn == "_services._dns-sd._udp.local." && (qtype == dnsTypePTR || qtype == dnsTypeANY) {
			sendReply(buildServiceEnumResponse(id, svcs))
			continue
		}

		// Direct host A query (opens1.local.)
		if qn == strings.ToLower(mdnsHost) && (qtype == dnsTypeA || qtype == dnsTypeANY) {
			respID := uint16(0)
			if src != nil && src.Port != 5353 {
				respID = id
			}
			sendReply(buildHostAResponse(respID, ip4))
			continue
		}

		// Service PTR / Instance SRV / TXT queries
		for _, svc := range svcs {
			if qn == strings.ToLower(svc.Service) || qn == strings.ToLower(svc.Instance) {
				respID := uint16(0)
				if src != nil && src.Port != 5353 {
					respID = id
				}
				sendReply(buildServiceResponse(respID, svc, ip4, false))
			}
		}
	}
}

func encodeDNSName(name string) []byte {
	var buf bytes.Buffer
	for _, lbl := range strings.Split(strings.TrimSuffix(name, "."), ".") {
		if len(lbl) == 0 || len(lbl) > 63 {
			continue
		}
		buf.WriteByte(byte(len(lbl)))
		buf.WriteString(lbl)
	}
	buf.WriteByte(0)
	return buf.Bytes()
}

func decodeDNSName(pkt []byte, off int) (string, int, bool) {
	var parts []string
	origNext := -1
	jumped := false
	for steps := 0; steps < 64 && off < len(pkt); steps++ {
		l := int(pkt[off])
		if l == 0 {
			if !jumped {
				origNext = off + 1
			}
			return strings.Join(parts, ".") + ".", origNext, true
		}
		if (l & 0xC0) == 0xC0 {
			if off+1 >= len(pkt) {
				return "", 0, false
			}
			ptr := int(binary.BigEndian.Uint16(pkt[off:off+2]) & 0x3FFF)
			if !jumped {
				origNext = off + 2
				jumped = true
			}
			off = ptr
			continue
		}
		off++
		if off+l > len(pkt) {
			return "", 0, false
		}
		parts = append(parts, string(pkt[off:off+l]))
		off += l
	}
	return "", 0, false
}

func writeRR(buf *bytes.Buffer, name string, rtype, rclass uint16, ttl uint32, rdata []byte) {
	buf.Write(encodeDNSName(name))
	_ = binary.Write(buf, binary.BigEndian, rtype)
	_ = binary.Write(buf, binary.BigEndian, rclass)
	_ = binary.Write(buf, binary.BigEndian, ttl)
	_ = binary.Write(buf, binary.BigEndian, uint16(len(rdata)))
	buf.Write(rdata)
}

func buildTXTRData(kvs []string) []byte {
	var b bytes.Buffer
	for _, kv := range kvs {
		if len(kv) > 255 {
			kv = kv[:255]
		}
		b.WriteByte(byte(len(kv)))
		b.WriteString(kv)
	}
	if b.Len() == 0 {
		b.WriteByte(0)
	}
	return b.Bytes()
}

func buildSRVRData(port uint16, target string) []byte {
	var b bytes.Buffer
	_ = binary.Write(&b, binary.BigEndian, uint16(0)) // priority
	_ = binary.Write(&b, binary.BigEndian, uint16(0)) // weight
	_ = binary.Write(&b, binary.BigEndian, port)
	b.Write(encodeDNSName(target))
	return b.Bytes()
}

// Builds a complete DNS-SD response with PTR in Answers and SRV + TXT + A in Additionals
// (OrcaSlicer's Bonjour.cpp DnsMessage::decode parses PTR + SRV + TXT + A from a single packet!)
func buildServiceResponse(id uint16, svc mdnsService, ip4 [4]byte, cacheFlush bool) []byte {
	var buf bytes.Buffer
	// Header: ID, Flags=0x8400 (Response + Authoritative), QD=0, AN=1, NS=0, AR=3
	_ = binary.Write(&buf, binary.BigEndian, id)
	_ = binary.Write(&buf, binary.BigEndian, uint16(0x8400))
	_ = binary.Write(&buf, binary.BigEndian, uint16(0))
	_ = binary.Write(&buf, binary.BigEndian, uint16(1))
	_ = binary.Write(&buf, binary.BigEndian, uint16(0))
	_ = binary.Write(&buf, binary.BigEndian, uint16(3))

	cls := uint16(dnsClassIN)
	if cacheFlush {
		cls = dnsClassCacheFlush
	}
	// Answer: PTR _octoprint._tcp.local. -> Kobra S1 (OpenS1)._octoprint._tcp.local.
	writeRR(&buf, svc.Service, dnsTypePTR, dnsClassIN, 120, encodeDNSName(svc.Instance))
	// Additional 1: SRV
	writeRR(&buf, svc.Instance, dnsTypeSRV, cls, 120, buildSRVRData(svc.Port, mdnsHost))
	// Additional 2: TXT (version=..., path=/, api=0.1)
	writeRR(&buf, svc.Instance, dnsTypeTXT, cls, 120, buildTXTRData(svc.TXT))
	// Additional 3: A (opens1.local. -> IPv4)
	writeRR(&buf, mdnsHost, dnsTypeA, cls, 120, ip4[:])
	return buf.Bytes()
}

func buildServiceEnumResponse(id uint16, svcs []mdnsService) []byte {
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.BigEndian, id)
	_ = binary.Write(&buf, binary.BigEndian, uint16(0x8400))
	_ = binary.Write(&buf, binary.BigEndian, uint16(0))
	_ = binary.Write(&buf, binary.BigEndian, uint16(len(svcs)))
	_ = binary.Write(&buf, binary.BigEndian, uint16(0))
	_ = binary.Write(&buf, binary.BigEndian, uint16(0))
	for _, svc := range svcs {
		writeRR(&buf, "_services._dns-sd._udp.local.", dnsTypePTR, dnsClassIN, 120, encodeDNSName(svc.Service))
	}
	return buf.Bytes()
}

func buildHostAResponse(id uint16, ip4 [4]byte) []byte {
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.BigEndian, id)
	_ = binary.Write(&buf, binary.BigEndian, uint16(0x8400))
	_ = binary.Write(&buf, binary.BigEndian, uint16(0))
	_ = binary.Write(&buf, binary.BigEndian, uint16(1))
	_ = binary.Write(&buf, binary.BigEndian, uint16(0))
	_ = binary.Write(&buf, binary.BigEndian, uint16(0))
	writeRR(&buf, mdnsHost, dnsTypeA, dnsClassCacheFlush, 120, ip4[:])
	return buf.Bytes()
}
