//go:build !linux

package main

import "net"

func openMDNSUnifiedConn(localIP net.IP) (*net.UDPConn, string, error) {
	mcast, err := net.ResolveUDPAddr("udp4", mdnsAddrStr)
	if err != nil {
		return nil, "", err
	}
	c, err := net.ListenMulticastUDP("udp4", nil, mcast)
	return c, "non-linux-mcast", err
}
