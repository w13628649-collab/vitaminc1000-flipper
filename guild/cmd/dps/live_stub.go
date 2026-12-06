//go:build !pcap

package main

import "context"

// 不带 -tags pcap 编出来的只能跑离线回放(-replay),测试和 Linux 上用

type liveCapture struct{}

const liveAvailable = false

func newLiveCapture(chan<- rawPacket) *liveCapture { return &liveCapture{} }
func (c *liveCapture) setPorts([]uint16, bool)     {}
func (c *liveCapture) devices() []*devState        { return nil }
func (c *liveCapture) run(context.Context)         {}
