//go:build pcap

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/gopacket"
	"github.com/google/gopacket/layers"
	"github.com/google/gopacket/pcap"

	"albion-guild/internal/capture"
)

// 实时抓包:每张网卡一个 goroutine,全部汇到一个 channel,由一个消费者喂给同一个
// Photon 解析器(跨网卡去重见 dedupe.go)。
//
// 和公会客户端的两点不同,都是为了代理:
//   - 过滤条件不只是服务器端口 5056,还加上游戏进程自己的 UDP 端口,每几秒按进程刷新一次
//     (gameproc_windows.go)。包被代理转到本机另一个端口、或进了代理的虚拟网卡,都还认得出
//   - 每 10 秒重新枚举网卡。先开本程序、后开代理时,代理新建的虚拟网卡也会被抓上

const (
	readTimeout   = 300 * time.Millisecond
	rescanDevices = 10 * time.Second
)

type liveCapture struct {
	out    chan<- rawPacket
	filter atomic.Pointer[string]
	accept atomic.Pointer[portSet] // 同一份条件给原始套接字用(它收到的是全部 IP 包,在 Go 里滤)

	mu   sync.Mutex
	devs []*devState
	open map[string]bool
}

const liveAvailable = true

func newLiveCapture(out chan<- rawPacket) *liveCapture {
	c := &liveCapture{out: out, open: map[string]bool{}}
	c.setPorts(nil, false)
	return c
}

// setPorts 按游戏当前的 UDP 端口改过滤条件,各网卡的 goroutine 下一次读包前换上。
// wide 时放宽到全部 UDP:游戏开着却一直收不到游戏包,可能是代理把包转到了别的端口上,
// 靠 Photon 包头认(解析器解不开的包直接丢),不管被转到哪都捡得回来
func (c *liveCapture) setPorts(ports []uint16, wide bool) {
	ps := &portSet{ports: map[uint16]bool{5056: true}, wide: wide}
	for _, p := range ports {
		ps.ports[p] = true
	}
	c.accept.Store(ps)
	f := bpfFilter(ports)
	if wide {
		f = "udp or tcp port 5056"
	}
	if old := c.filter.Load(); old == nil || *old != f {
		c.filter.Store(&f)
		slog.Info("抓包过滤条件", "filter", f)
	}
}

func bpfFilter(ports []uint16) string {
	f := "udp port 5056 or tcp port 5056"
	for _, p := range ports {
		if p != 5056 {
			f += fmt.Sprintf(" or udp port %d", p)
		}
	}
	return f
}

func (c *liveCapture) devices() []*devState {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*devState(nil), c.devs...)
}

func (c *liveCapture) run(ctx context.Context) {
	t := time.NewTicker(rescanDevices)
	defer t.Stop()
	for {
		c.rescan(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (c *liveCapture) rescan(ctx context.Context) {
	c.rescanRaw(ctx)
	ifs, err := pcap.FindAllDevs()
	if err != nil {
		slog.Warn("枚举网卡失败", "err", err)
		return
	}
	for _, d := range ifs {
		if len(d.Addresses) == 0 && d.Name != `\Device\NPF_Loopback` {
			continue // 没地址的接口抓不到东西;回环网卡没有地址但要抓
		}
		desc := d.Description
		if desc == "" {
			desc = d.Name
		}
		ds := c.addDev(d.Name, desc, string(capture.Categorize(d.Name, d.Description)))
		if ds == nil {
			continue
		}
		go c.listen(ctx, ds)
	}
}

func (c *liveCapture) listen(ctx context.Context, ds *devState) {
	h, err := openDevice(ds.Name)
	if err != nil {
		ds.setErr(err.Error())
		slog.Warn("这张网卡打不开", "device", ds.Desc, "err", err)
		return
	}
	defer h.Close()
	slog.Info("开始抓包", "device", ds.Desc, "category", ds.Category)
	lt := h.LinkType()
	cur := ""
	for ctx.Err() == nil {
		if f := *c.filter.Load(); f != cur {
			if err := h.SetBPFFilter(f); err != nil {
				ds.setErr("设过滤条件失败: " + err.Error())
				return
			}
			cur = f
		}
		data, ci, err := h.ReadPacketData()
		switch {
		case err == nil:
		case errors.Is(err, pcap.NextErrorTimeoutExpired):
			continue
		default:
			ds.setErr("读包失败: " + err.Error())
			return
		}
		pl := transportPayload(data, lt)
		if len(pl) == 0 {
			continue
		}
		ds.Packets.Add(1)
		select {
		case c.out <- rawPacket{dev: ds, at: ci.Timestamp, payload: pl}:
		case <-ctx.Done():
			return
		}
	}
}

// transportPayload 取出 UDP / TCP 载荷;回环网卡是 DLT_NULL,gopacket 认得
func transportPayload(data []byte, lt layers.LinkType) []byte {
	pkt := gopacket.NewPacket(data, lt, gopacket.DecodeOptions{Lazy: true, NoCopy: true})
	switch t := pkt.TransportLayer().(type) {
	case *layers.UDP:
		return t.Payload
	case *layers.TCP:
		return t.Payload
	}
	return nil
}

// addDev 登记一路抓包源;已经登记过的返回 nil
func (c *liveCapture) addDev(name, desc, category string) *devState {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.open[name] {
		return nil
	}
	c.open[name] = true
	ds := &devState{Name: name, Desc: desc, Category: category}
	c.devs = append(c.devs, ds)
	return ds
}

// openDevice 同公会客户端:immediate mode,读超时真的生效,退出不卡
func openDevice(name string) (*pcap.Handle, error) {
	in, err := pcap.NewInactiveHandle(name)
	if err != nil {
		return nil, err
	}
	defer in.CleanUp()
	for _, f := range []func() error{
		func() error { return in.SetSnapLen(4096) },
		func() error { return in.SetPromisc(false) },
		func() error { return in.SetTimeout(readTimeout) },
		func() error { return in.SetImmediateMode(true) },
	} {
		if err := f(); err != nil {
			return nil, err
		}
	}
	return in.Activate()
}
