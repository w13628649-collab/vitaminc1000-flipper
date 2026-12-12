package main

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"albion-guild/internal/pcapdriver"
	"albion-guild/internal/photon"
)

// rawPacket 是一张网卡上抓到的一个 UDP / TCP 载荷
type rawPacket struct {
	dev     *devState
	at      time.Time
	payload []byte
}

// devState 是一张网卡的抓包情况,状态栏逐张列出来:代理下抓不到时,一眼看出包在哪张卡上
type devState struct {
	Name, Desc, Category string
	Packets              atomic.Int64 // 过了过滤条件的包
	Photon               atomic.Int64 // 其中解得开的游戏包

	mu  sync.Mutex
	err string
}

func (d *devState) setErr(s string) {
	d.mu.Lock()
	d.err = s
	d.mu.Unlock()
}

func (d *devState) Err() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.err
}

// dedupe 去掉几张网卡上抓到的同一个包:游戏 → 代理那一段在回环网卡上,不走代理的部分
// 又在真实网卡上,同一个包可能被看到两次,伤害就会算双份。Photon 包头带发送时刻和
// challenge,两个不同的包逐字节一样的情况可以忽略
type dedupe struct {
	seen  map[uint64]time.Time
	prune time.Time
}

const dedupeWindow = 2 * time.Second

func (d *dedupe) dup(p []byte, at time.Time) bool {
	if d.seen == nil {
		d.seen = map[uint64]time.Time{}
	}
	if at.Sub(d.prune) > 5*time.Second {
		for k, t := range d.seen {
			if at.Sub(t) > dedupeWindow {
				delete(d.seen, k)
			}
		}
		d.prune = at
	}
	k := fnv64a(p) ^ uint64(len(p))<<56
	if t, ok := d.seen[k]; ok && at.Sub(t) < dedupeWindow && t.Sub(at) < dedupeWindow {
		return true
	}
	d.seen[k] = at
	return false
}

func fnv64a(b []byte) uint64 {
	h := uint64(14695981039346656037)
	for _, c := range b {
		h ^= uint64(c)
		h *= 1099511628211
	}
	return h
}

// engine 把抓包、解析、统计和状态串起来
type engine struct {
	meter   *Meter
	dec     *decoder
	parser  *photon.PhotonParser
	live    *liveCapture
	started time.Time
	npcap   pcapdriver.Warning

	mu          sync.Mutex
	proc        procInfo
	ports       []uint16
	lastPhoton  time.Time
	photonTotal int64
	spellDir    string // 已经从这个游戏目录读过技能表
	wide        bool   // 过滤条件已放宽到全部 UDP
}

// quietLocked:开了超过 noPacketsAfter、最近这么久一个游戏包都没有
func (e *engine) quietLocked() bool {
	if e.lastPhoton.IsZero() {
		return time.Since(e.started) > noPacketsAfter
	}
	return time.Since(e.lastPhoton) > noPacketsAfter
}

func newEngine() *engine {
	m := NewMeter()
	d := &decoder{m: m}
	return &engine{meter: m, dec: d, parser: d.parser(), started: time.Now()}
}

// consume 是唯一喂解析器的 goroutine:Photon 解析器和 decoder.now 都不并发安全
func (e *engine) consume(ctx context.Context, ch <-chan rawPacket) {
	var dd dedupe
	for {
		select {
		case <-ctx.Done():
			return
		case p := <-ch:
			if dd.dup(p.payload, p.at) {
				continue
			}
			e.dec.now = p.at
			if e.parser.ReceivePacket(p.payload) {
				p.dev.Photon.Add(1)
				e.mu.Lock()
				e.lastPhoton = time.Now()
				e.photonTotal++
				e.mu.Unlock()
			}
		}
	}
}

// watchProcesses 每 3 秒看一眼游戏进程和它的端口,跟着改抓包的过滤条件;
// 第一次找到游戏目录时从那里读当前版本的技能表
func (e *engine) watchProcesses(ctx context.Context) {
	t := time.NewTicker(3 * time.Second)
	defer t.Stop()
	saved := -1
	for {
		saved = saveParty(e.meter, configDir(), saved, time.Now())
		p := scanProcesses()
		ports := gameUDPPorts(p.gamePIDs)
		e.mu.Lock()
		wide := len(p.gamePIDs) > 0 && e.quietLocked()
		e.live.setPorts(ports, wide)
		e.proc, e.ports, e.wide = p, ports, wide
		load := p.gameDir != "" && p.gameDir != e.spellDir
		if load {
			e.spellDir = p.gameDir
		}
		e.mu.Unlock()
		if load {
			go loadGameDataFrom(p.gameDir)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func loadGameDataFrom(dir string) {
	t0 := time.Now()
	d, err := loadGameData(dir)
	if err != nil {
		slog.Warn("从游戏目录读技能 / 怪物表失败,用内嵌表", "dir", dir, "err", err)
		return
	}
	gd.set(d, fmt.Sprintf("游戏目录(技能 %d、怪物 %d)", len(d.Spells), len(d.Mobs)))
	slog.Info("技能 / 怪物表已从游戏目录读入", "dir", dir, "spells", len(d.Spells), "mobs", len(d.Mobs),
		"ms", time.Since(t0).Milliseconds())
}

// ── 状态栏 ──

type DevStatus struct {
	Desc     string `json:"desc"`
	Category string `json:"category"`
	Packets  int64  `json:"packets"`
	Photon   int64  `json:"photon"`
	Err      string `json:"err,omitempty"`
}

type Status struct {
	Live        bool        `json:"live"`
	GameRunning bool        `json:"game_running"`
	GamePorts   []uint16    `json:"game_ports"`
	Proxies     []string    `json:"proxies"`
	Devices     []DevStatus `json:"devices"`
	PhotonTotal int64       `json:"photon_total"`
	LastPhotonS *float64    `json:"last_photon_s"` // 多少秒前收到最后一个游戏包;没收到过为 null
	Events      int64       `json:"events"`
	Spells      string      `json:"spells"`
	Party       int         `json:"party"`       // 队友人数(不含自己)
	PartySaved  bool        `json:"party_saved"` // 队友名单是上次存下来的,还没收到实况
	SelfKnown   bool        `json:"self_known"`  // 认出自己没有
	Wide        bool        `json:"wide"`        // 已放宽到全部 UDP
	Hints       []string    `json:"hints"`
}

// noPacketsAfter 是游戏开着、多久收不到包就给提示。城里站着不动也有别人走动的包,
// 十几秒一个都没有就是没抓到
const noPacketsAfter = 15 * time.Second

func (e *engine) status() Status {
	e.mu.Lock()
	st := Status{Live: liveAvailable, GameRunning: len(e.proc.gamePIDs) > 0, GamePorts: e.ports,
		Proxies: e.proc.proxies, PhotonTotal: e.photonTotal, Events: e.meter.Events(),
		Spells: gd.Source(), Party: e.meter.PartySize(), PartySaved: e.meter.PartyRestored(), SelfKnown: e.meter.SelfKnown(), Wide: e.wide, Hints: []string{}}
	last, quiet := e.lastPhoton, e.quietLocked()
	e.mu.Unlock()
	if !last.IsZero() {
		s := time.Since(last).Seconds()
		st.LastPhotonS = &s
	}
	hasLoopback, vpnErr, exitLag, rawDenied := false, false, false, false
	for _, d := range e.live.devices() {
		ds := DevStatus{Desc: d.Desc, Category: d.Category, Packets: d.Packets.Load(),
			Photon: d.Photon.Load(), Err: d.Err()}
		st.Devices = append(st.Devices, ds)
		if strings.Contains(d.Name, "Loopback") {
			hasLoopback = true
		}
		if ds.Err != "" && (d.Category == "vpn" || d.Category == "exitlag") {
			vpnErr = true
		}
		if d.Category == "exitlag" {
			exitLag = true
		}
		if d.Category == "rawsocket" && strings.HasPrefix(ds.Err, "要以管理员身份运行") {
			rawDenied = true
		}
	}
	for _, p := range st.Proxies {
		if p == "ExitLag" {
			exitLag = true
		}
	}
	st.Hints = e.hints(st, quiet, hasLoopback, vpnErr, exitLag, rawDenied)
	return st
}

// hints 把「抓不到」翻成能照做的一句话
func (e *engine) hints(st Status, quiet, hasLoopback, vpnErr, exitLag, rawDenied bool) []string {
	h := []string{} // 不能是 nil:JSON 里成了 null,界面 .map 就抛错、状态栏从此不再更新
	if e.npcap.Message != "" {
		h = append(h, e.npcap.Message)
	}
	if !st.Live {
		return append(h, "这个版本没编抓包(-tags pcap),只能 -replay 回放录包")
	}
	if !st.GameRunning {
		return append(h, "没找到游戏进程 Albion-Online.exe:进游戏之后这里会自动开始统计")
	}
	if !quiet {
		if !st.SelfKnown {
			h = append(h, "还没认出你自己:程序是游戏中途开的。切一次区(进出城门、传送)就能认出你和周围所有人的名字;"+
				"在那之前打的伤害照样统计,名字显示成「未识别」")
		}
		return h
	}
	h = append(h, "游戏开着,但最近 15 秒一个游戏包都没收到(已经放宽到全部 UDP 也没有)。")
	if rawDenied {
		h = append(h, "右键 albion-dps.exe →「以管理员身份运行」:多开一路 Windows 原始套接字抓包,"+
			"它在系统网络栈里的位置比 Npcap 高,加速器截走游戏包时可能还看得到")
	}
	var accel, proxies []string
	for _, p := range st.Proxies {
		if accelerators[p] {
			accel = append(accel, p)
		} else {
			proxies = append(proxies, p)
		}
	}
	if exitLag {
		h = append(h, "ExitLag:Settings → Advanced → Packet redirection method 改成 NDIS (Legacy),"+
			"默认的 WFP 模式会在抓包驱动之前把游戏流量截走")
	}
	if len(accel) > 0 && !(exitLag && len(accel) == 1) {
		h = append(h, "检测到加速器 "+strings.Join(accel, "、")+":它在自己的驱动里把游戏的包截走、加密后转发,"+
			"抓包驱动在任何网卡上都看不到明文。用伤害统计时,在加速器里停掉对 Albion 的加速(或者整个暂停);"+
			"要边加速边统计,目前只知道 ExitLag 的 NDIS 模式可以")
	}
	if len(proxies) > 0 {
		h = append(h, "检测到 "+strings.Join(proxies, "、")+":在它的规则里让 Albion-Online.exe 直连"+
			"(DIRECT / 绕过)。开了 TUN(虚拟网卡)模式的,改用系统代理模式也行:"+
			"游戏走 UDP,系统代理不接管 UDP,不影响游戏也不影响抓包")
	}
	if vpnErr {
		h = append(h, "代理的虚拟网卡打不开(下面网卡列表有报错):Npcap 抓不了 Wintun 这类纯三层隧道网卡。"+
			"按上一条让游戏绕过代理,或者把代理换成系统代理模式")
	}
	if !hasLoopback && len(st.Proxies) > 0 {
		h = append(h, "没有回环网卡(Npcap Loopback Adapter):代理把游戏包转到本机时只有它看得到。"+
			"重装 Npcap 时勾上「Support loopback traffic」")
	}
	if len(st.GamePorts) == 0 {
		h = append(h, "读不到游戏进程的端口,只能按服务器端口 5056 抓;以管理员身份运行本程序再试")
	}
	return h
}
