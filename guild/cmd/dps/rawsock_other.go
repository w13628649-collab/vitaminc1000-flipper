//go:build pcap && !windows

package main

import "context"

// 原始套接字那一路只在 Windows 上有(SIO_RCVALL)
func (c *liveCapture) rescanRaw(context.Context) {}
