//go:build windows && pcap

package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// 第二路抓包:Windows 自带的原始套接字(SIO_RCVALL)。
//
// Npcap 挂在网卡驱动那一层(NDIS);原始套接字从 Windows 自己的 IP 协议栈里拷包,位置更高。
// 加速器在 Npcap 上面截走游戏包时(2026-12-06 实测 GearUP Booster 就是这样),这一路有可能
// 还看得到;StatisticsAnalysis 和 AlbionMeter 也都用它。要管理员权限,不需要装任何东西。
// 每个本机 IPv4 地址一个套接字,收到的是整个 IP 包(进出两个方向),UDP 载荷交给同一个
// 消费者,和 Npcap 那一路重复的包由 dedupe 去掉

const sioRcvall = 0x98000001 // _WSAIOW(IOC_VENDOR, 1)

func (c *liveCapture) rescanRaw(ctx context.Context) {
	ifs, err := net.Interfaces()
	if err != nil {
		return
	}
	for _, ifc := range ifs {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok || ipn.IP.To4() == nil || ipn.IP.IsLinkLocalUnicast() {
				continue
			}
			ip := ipn.IP.To4()
			ds := c.addDev("raw:"+ip.String(), "原始套接字 "+ip.String()+"("+ifc.Name+")", "rawsocket")
			if ds != nil {
				go c.listenRaw(ctx, ds, ip)
			}
		}
	}
}

func (c *liveCapture) listenRaw(ctx context.Context, ds *devState, ip net.IP) {
	s, err := windows.Socket(windows.AF_INET, windows.SOCK_RAW, windows.IPPROTO_IP)
	if err != nil {
		ds.setErr(rawErr("建套接字", err))
		return
	}
	sa := &windows.SockaddrInet4{}
	copy(sa.Addr[:], ip)
	if err := windows.Bind(s, sa); err != nil {
		windows.Closesocket(s)
		ds.setErr(rawErr("绑定地址", err))
		return
	}
	on, ret := uint32(1), uint32(0)
	if err := windows.WSAIoctl(s, sioRcvall, (*byte)(unsafe.Pointer(&on)), 4, nil, 0, &ret, nil, 0); err != nil {
		windows.Closesocket(s)
		ds.setErr(rawErr("打开全收模式", err))
		return
	}
	// Recvfrom 阻塞;退出时关掉套接字把它叫醒
	go func() {
		<-ctx.Done()
		windows.Closesocket(s)
	}()
	slog.Info("开始抓包", "device", ds.Desc, "category", ds.Category)
	buf := make([]byte, 65535)
	for {
		n, _, err := windows.Recvfrom(s, buf, 0)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if errors.Is(err, windows.WSAEMSGSIZE) {
				continue
			}
			ds.setErr(rawErr("读包", err))
			return
		}
		pl := ipv4UDPPayload(buf[:n], c.accept.Load())
		if pl == nil {
			continue
		}
		ds.Packets.Add(1)
		p := rawPacket{dev: ds, at: time.Now(), payload: append([]byte(nil), pl...)}
		select {
		case c.out <- p:
		case <-ctx.Done():
			return
		}
	}
}

func rawErr(step string, err error) string {
	if errors.Is(err, windows.WSAEACCES) {
		return "要以管理员身份运行(" + step + "被拒)"
	}
	return step + "失败: " + err.Error()
}
