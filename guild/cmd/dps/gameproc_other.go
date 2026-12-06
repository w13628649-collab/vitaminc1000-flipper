//go:build !windows

package main

// 非 Windows 只用来跑离线回放和测试,没有游戏进程可找

type procInfo struct {
	gamePIDs []uint32
	gameDir  string
	proxies  []string
}

var accelerators = map[string]bool{}

func scanProcesses() procInfo { return procInfo{} }

func gameUDPPorts([]uint32) []uint16 { return nil }
