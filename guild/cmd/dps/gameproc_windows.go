//go:build windows

package main

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// 找游戏进程、它的安装目录、它正在用的 UDP 端口,以及本机开着的代理 / 加速器。
//
// 按游戏自己的端口抓包是这个程序能在代理下工作的关键:开了代理之后,游戏发出去的包
// 可能被转给本机代理的另一个端口(回环网卡上看得到)、或者进了代理的虚拟网卡,
// 目的端口不再是服务器的 5056,只按 5056 过滤就一个都抓不到。但不管被转到哪,
// 游戏自己那一头的端口不变,游戏和代理之间那一段也一定是明文。

// gameExe 是真正连游戏服务器的进程;Albion-Online_BE.exe 是 BattlEye 启动器,
// 它的路径读得到,用来找安装目录(游戏本体进程受保护,读不了路径)
const (
	gameExe     = "albion-online.exe"
	launcherExe = "albion-online_be.exe"
)

// proxyNames 是常见代理 / 加速器的进程名(小写、去掉 .exe)→ 显示名。
// accelerators 里的是游戏加速器:它们用自己的内核驱动截走游戏流量,Npcap 在哪张网卡上都看不到
// (2026-12-06 实测 GearUP Booster:驱动 gunetfilter,放宽到全部 UDP 也一个游戏包都没有)
var proxyNames = map[string]string{
	"clash": "Clash", "clash-verge": "Clash Verge", "verge-mihomo": "Clash Verge(mihomo)",
	"clash-meta": "Clash Meta", "mihomo": "mihomo", "clashx": "ClashX", "clash for windows": "Clash for Windows",
	"v2rayn": "v2rayN", "xray": "Xray", "v2ray": "V2Ray", "sing-box": "sing-box", "nekoray": "NekoRay",
	"hiddify": "Hiddify", "shadowsocks": "Shadowsocks", "trojan": "Trojan",
	"exitlag": "ExitLag", "gearup_booster": "GearUP Booster", "uu": "UU 加速器", "uuacc": "UU 加速器", "gameviewer": "UU 远程",
	"xunyou": "迅游", "leigod": "雷神加速器", "nn": "NN 加速器", "qiyou": "奇游",
	"wireguard": "WireGuard", "openvpn": "OpenVPN",
}

var accelerators = map[string]bool{
	"ExitLag": true, "GearUP Booster": true, "UU 加速器": true, "迅游": true, "雷神加速器": true,
	"NN 加速器": true, "奇游": true,
}

type procInfo struct {
	gamePIDs []uint32
	gameDir  string
	proxies  []string
}

func scanProcesses() procInfo {
	var out procInfo
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return out
	}
	defer windows.CloseHandle(snap)
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	seen := map[string]bool{}
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		name := strings.ToLower(windows.UTF16ToString(e.ExeFile[:]))
		switch name {
		case gameExe:
			out.gamePIDs = append(out.gamePIDs, e.ProcessID)
		case launcherExe:
			if p := imagePath(e.ProcessID); p != "" {
				out.gameDir = filepath.Dir(p)
			}
		}
		if d, ok := proxyNames[strings.TrimSuffix(name, ".exe")]; ok && !seen[d] {
			seen[d] = true
			out.proxies = append(out.proxies, d)
		}
	}
	sort.Strings(out.proxies)
	if out.gameDir == "" {
		out.gameDir = defaultGameDir()
	}
	return out
}

func imagePath(pid uint32) string {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n := uint32(len(buf))
	if windows.QueryFullProcessImageName(h, 0, &buf[0], &n) != nil {
		return ""
	}
	return windows.UTF16ToString(buf[:n])
}

// defaultGameDir 是官方启动器的默认安装位置,游戏没开时用它找技能表
func defaultGameDir() string {
	if la := os.Getenv("LOCALAPPDATA"); la != "" {
		d := filepath.Join(la, "AlbionOnline", "game")
		if _, err := os.Stat(filepath.Join(d, "Albion-Online_Data")); err == nil {
			return d
		}
	}
	return ""
}

var (
	iphlpapi                = windows.NewLazySystemDLL("iphlpapi.dll")
	procGetExtendedUdpTable = iphlpapi.NewProc("GetExtendedUdpTable")
)

// gameUDPPorts 是这些进程正在用的本地 UDP 端口(IPv4 和 IPv6)
func gameUDPPorts(pids []uint32) []uint16 {
	if len(pids) == 0 {
		return nil
	}
	want := map[uint32]bool{}
	for _, p := range pids {
		want[p] = true
	}
	set := map[uint16]bool{}
	const udpTableOwnerPID = 1
	for _, af := range []struct {
		family uint32
		rowLen int
		port   int // 行内 dwLocalPort 的偏移
		pid    int // 行内 dwOwningPid 的偏移
	}{
		{windows.AF_INET, 12, 4, 8},
		{windows.AF_INET6, 28, 20, 24},
	} {
		size := uint32(16 << 10)
		var buf []byte
		for range 4 {
			buf = make([]byte, size)
			r, _, _ := procGetExtendedUdpTable.Call(uintptr(unsafe.Pointer(&buf[0])),
				uintptr(unsafe.Pointer(&size)), 0, uintptr(af.family), udpTableOwnerPID, 0)
			if r == uintptr(windows.ERROR_INSUFFICIENT_BUFFER) {
				continue
			}
			if r != 0 {
				buf = nil
			}
			break
		}
		if len(buf) < 4 {
			continue
		}
		n := int(binary.LittleEndian.Uint32(buf))
		for i := range n {
			row := 4 + i*af.rowLen
			if row+af.rowLen > len(buf) {
				break
			}
			if !want[binary.LittleEndian.Uint32(buf[row+af.pid:])] {
				continue
			}
			// 端口是网络字节序,放在 DWORD 的低两个字节
			p := binary.BigEndian.Uint16(buf[row+af.port:])
			set[p] = true
		}
	}
	ports := make([]uint16, 0, len(set))
	for p := range set {
		ports = append(ports, p)
	}
	sort.Slice(ports, func(i, j int) bool { return ports[i] < ports[j] })
	return ports
}
