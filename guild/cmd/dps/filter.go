package main

import "encoding/binary"

// portSet 是原始套接字那一路的过滤条件,和 BPF 字符串同义
type portSet struct {
	ports map[uint16]bool
	wide  bool
}

func (ps *portSet) match(src, dst uint16) bool {
	return ps.wide || ps.ports[src] || ps.ports[dst]
}

// ipv4UDPPayload 从一个 IPv4 包里取 UDP 载荷,端口不在条件里的返回 nil。
// 只认不分片或分片里的第一片(Photon 包一般不超过 MTU)
func ipv4UDPPayload(b []byte, ps *portSet) []byte {
	if len(b) < 20 || b[0]>>4 != 4 || b[9] != 17 {
		return nil
	}
	ihl := int(b[0]&0x0f) * 4
	if ihl < 20 || len(b) < ihl+8 {
		return nil
	}
	if binary.BigEndian.Uint16(b[6:])&0x1fff != 0 {
		return nil // 不是第一片
	}
	udp := b[ihl:]
	src, dst := binary.BigEndian.Uint16(udp), binary.BigEndian.Uint16(udp[2:])
	if ps == nil || !ps.match(src, dst) {
		return nil
	}
	end := int(binary.BigEndian.Uint16(udp[4:]))
	if end < 8 || end > len(udp) {
		end = len(udp)
	}
	return udp[8:end]
}
