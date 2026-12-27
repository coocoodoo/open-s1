//go:build linux

package main

import (
	"context"
	"fmt"
	"net"
	"syscall"
)

// openMDNSUnifiedConn binds a single UDPv4 socket on 0.0.0.0:5353 with
// SO_REUSEADDR, SO_REUSEPORT, IP_ADD_MEMBERSHIP (224.0.0.251 on localIP),
// IP_MULTICAST_IF (localIP), and IP_MULTICAST_TTL=255.
// Because it binds 0.0.0.0 (not 224.0.0.251), Linux lets it BOTH receive
// multicast + unicast on port 5353 AND send multicast + unicast replies cleanly.
func openMDNSUnifiedConn(localIP net.IP) (*net.UDPConn, string, error) {
	var notes string
	ip4 := localIP.To4()
	lc := net.ListenConfig{
		Control: func(network, address string, c syscall.RawConn) error {
			return c.Control(func(fd uintptr) {
				if err := syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1); err != nil {
					notes += fmt.Sprintf("REUSEADDR:%v; ", err)
				}
				if err := syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, 15, 1); err != nil {
					notes += fmt.Sprintf("REUSEPORT:%v; ", err)
				}
			})
		},
	}
	pc, err := lc.ListenPacket(context.Background(), "udp4", "0.0.0.0:5353")
	if err != nil {
		return nil, notes, err
	}
	uc, ok := pc.(*net.UDPConn)
	if !ok {
		pc.Close()
		return nil, notes, fmt.Errorf("not a UDPConn")
	}
	raw, err := uc.SyscallConn()
	if err == nil {
		_ = raw.Control(func(fd uintptr) {
			var iface [4]byte
			if ip4 != nil {
				copy(iface[:], ip4)
			}
			mreq := &syscall.IPMreq{
				Multiaddr: [4]byte{224, 0, 0, 251},
				Interface: iface,
			}
			if err := syscall.SetsockoptIPMreq(int(fd), syscall.IPPROTO_IP, syscall.IP_ADD_MEMBERSHIP, mreq); err != nil {
				notes += fmt.Sprintf("ADD_MEM(%v):%v; ", ip4, err)
				// Retry with 0.0.0.0 interface
				mreq.Interface = [4]byte{}
				if err2 := syscall.SetsockoptIPMreq(int(fd), syscall.IPPROTO_IP, syscall.IP_ADD_MEMBERSHIP, mreq); err2 != nil {
					notes += fmt.Sprintf("ADD_MEM(0):%v; ", err2)
				}
			}
			if ip4 != nil {
				if err := syscall.SetsockoptInet4Addr(int(fd), syscall.IPPROTO_IP, syscall.IP_MULTICAST_IF, iface); err != nil {
					notes += fmt.Sprintf("MCAST_IF:%v; ", err)
				}
			}
			if err := syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, syscall.IP_MULTICAST_TTL, 255); err != nil {
				notes += fmt.Sprintf("MCAST_TTL:%v; ", err)
			}
			_ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, syscall.IP_MULTICAST_LOOP, 0)
		})
	}
	return uc, notes, nil
}
