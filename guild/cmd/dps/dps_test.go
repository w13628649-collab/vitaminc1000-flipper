package main

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"albion-guild/internal/capture"
)

var t0 = time.Date(2026, 12, 6, 20, 0, 0, 0, time.UTC)

func sec(s float64) time.Time { return t0.Add(time.Duration(s * float64(time.Second))) }

func noName(int) string { return "" }

func TestMeter_分场_伤害治疗_每秒_只看自己和队伍(t *testing.T) {
	m := NewMeter()
	m.Joined(1, "我")
	m.SawCharacter(2, "队友", "公会")
	m.SawCharacter(3, "路人", "")
	m.PartySet([]string{"队友"})
	m.SawMob(100, 0)
	m.SawMob(101, 0)
	m.Health(sec(0), 100, 1, 7, -300, 1, 2, 0, false) // 我打怪
	m.Health(sec(5), 100, 2, 9, -100, 2, 0, 0, false) // 队友打怪
	m.Health(sec(6), 100, 3, 9, -999, 2, 0, 0, false) // 路人打怪
	m.Health(sec(9), 1, 2, 11, 50, 0, 0, 0, false)    // 队友奶我
	m.Health(sec(9), 100, 101, 3, -1, 0, 0, 0, false) // 怪打怪:不进统计
	// 停了超过 8 秒:新的一场
	m.Health(sec(30), 100, 1, 7, -40, 1, 2, 0, false)

	s, fights := m.Snapshot(SegCurrent, ModeDamage, ScopeParty, noName)
	if len(fights) != 2 || s.ID != 2 || s.Total != 40 || len(s.Rows) != 1 || !s.Rows[0].Self {
		t.Fatalf("当前应是第二场、只有我 40:%+v %v", s, fights)
	}
	first, _ := m.Snapshot(1, ModeDamage, ScopeParty, noName)
	if first.Seconds != 9 || first.Total != 400 || first.Rows[0].Name != "我" || first.Rows[0].Value != 300 {
		t.Fatalf("第一场 9 秒、我 300 队友 100,路人不列:%+v", first)
	}
	if ps := first.Rows[0].PerSec; ps < 33.3 || ps > 33.4 {
		t.Fatalf("我每秒 %v,应为 300/9", ps)
	}
	if k := first.Rows[0].Kinds; len(k) != 2 || first.Rows[0].Targets[0].Value != 300 {
		t.Fatalf("分类(物理 + 技能直击)和目标:%+v", first.Rows[0])
	}
	if all, _ := m.Snapshot(1, ModeDamage, ScopePlayers, noName); all.Total != 1399 || all.Rows[0].Name != "路人" {
		t.Fatalf("所有玩家:%+v", all)
	}
	heal, _ := m.Snapshot(1, ModeHeal, ScopeParty, noName)
	if len(heal.Rows) != 1 || heal.Rows[0].Name != "队友" || heal.Rows[0].Value != 50 {
		t.Fatalf("治疗:%+v", heal)
	}
	taken, _ := m.Snapshot(SegOverall, ModeTaken, ScopeAll, noName)
	if taken.Total != 1439 || taken.Rows[0].Key != "z1:100" || len(taken.Rows[0].Targets) != 3 {
		t.Fatalf("承伤:怪挨了 1439,按来源拆三行:%+v", taken)
	}
	// 「全部」的时长是各场之和(9 秒 + 第二场 0 秒按 1 秒算进去的那部分不加),不是从头到尾 30 秒
	all, _ := m.Snapshot(SegOverall, ModeDamage, ScopeParty, noName)
	if all.Total != 440 || all.Label != "全部" || all.Seconds != 9 {
		t.Fatalf("全部:%+v", all)
	}
	m.Reset()
	if s, f := m.Snapshot(SegCurrent, ModeDamage, ScopeParty, noName); len(s.Rows) != 0 || len(f) != 0 {
		t.Fatal("重置后应清空")
	}
}

// 「当前」只按自己和队友分场:附近别人一直在打,不能让我这场一直不结束、伤害一直累加
// (2026-12-07 用户反馈:重新进入战斗后应该重新统计)
func TestMeter_别人打架不续我的这场(t *testing.T) {
	m := NewMeter()
	m.Joined(1, "我")
	m.SawCharacter(3, "路人", "")
	m.SawMob(100, 0)
	m.SawMob(200, 0)
	m.Health(sec(0), 100, 1, 7, -300, 1, 2, 0, false)
	for _, x := range []float64{4, 8, 12, 16, 20} {
		m.Health(sec(x), 200, 3, 9, -50, 1, 2, 0, false) // 路人一直在打别的怪
	}
	m.Health(sec(20), 100, 1, 7, -40, 1, 2, 0, false) // 我 20 秒后又开打
	s, fights := m.Snapshot(SegCurrent, ModeDamage, ScopeParty, noName)
	if len(fights) != 2 || s.Total != 40 || s.Seconds != 1 {
		t.Fatalf("应该是新的一场、只有这一下 40:%d 场 %+v", len(fights), s)
	}
	first, _ := m.Snapshot(1, ModeDamage, ScopePlayers, noName)
	if first.Seconds != 1 || first.Total != 400 {
		t.Fatalf("第一场只有我那一下(0 秒,按 1 秒算),路人在它开着时那两下记进来:%+v", first)
	}
}

// 按角色名认人:切区后对象 ID 换了,同一个人还是一行;新区里别人拿到我旧的 ID,不能记到我头上
// (2026-12-07 实况:「全部」里自己出现三行,还有火焰法杖的技能记到了自己名下)
func TestMeter_切区按名字合并_ID复用不串人(t *testing.T) {
	m := NewMeter()
	m.Joined(10, "我")
	m.SawMob(500, 0)
	m.Health(sec(0), 500, 10, 1, -100, 1, 0, 0, false)
	m.Joined(20, "我") // 切区,我变成 20
	m.SawCharacter(10, "火法", "")
	m.SawMob(600, 0)
	m.Health(sec(20), 600, 20, 1, -50, 1, 0, 0, false)  // 我
	m.Health(sec(21), 600, 10, 2, -999, 2, 0, 0, false) // 火法拿到了我旧的 ID
	all, _ := m.Snapshot(SegOverall, ModeDamage, ScopePlayers, noName)
	if len(all.Rows) != 2 || all.Rows[0].Name != "火法" || all.Rows[1].Name != "我" || all.Rows[1].Value != 150 {
		t.Fatalf("%+v", all.Rows)
	}
}

// 先挨打后看到 NewCharacter(包乱序、或者对象刚进视野):临时身份下的数并到名字下
func TestMeter_后认出的名字补上(t *testing.T) {
	m := NewMeter()
	m.Joined(1, "我")
	m.Health(sec(0), 1, 5, 3, -10, 1, 0, 0, false)
	m.SawCharacter(5, "路人", "")
	s, _ := m.Snapshot(SegCurrent, ModeDamage, ScopePlayers, noName)
	if len(s.Rows) != 1 || s.Rows[0].Name != "路人" || s.Rows[0].Key != "p:路人" {
		t.Fatalf("%+v", s.Rows)
	}
	tk, _ := m.Snapshot(SegCurrent, ModeTaken, ScopeParty, noName)
	if tk.Rows[0].Targets[0].Name != "路人" {
		t.Fatalf("被谁打也要跟着改名:%+v", tk.Rows[0].Targets)
	}
}

// 程序是游戏中途开的:没抓到进图,认不出自己,打的也是开之前就在的假人。
// 两边都认不出也要算,显示成「未识别」(2026-12-06 实况:打训练假人,一条都没进统计)
func TestMeter_中途开认不出的也算(t *testing.T) {
	m := NewMeter()
	m.Health(sec(0), 900, 800, 7, -120, 1, 0, 0, false)
	s, _ := m.Snapshot(SegCurrent, ModeDamage, ScopeParty, noName)
	if len(s.Rows) != 1 || s.Rows[0].Name != "未识别 #800" || s.Rows[0].Value != 120 || m.SelfKnown() {
		t.Fatalf("%+v", s.Rows)
	}
	if !strings.Contains(s.Label, "未识别 #900") {
		t.Fatalf("场名 %q", s.Label)
	}
}

// 队伍事件:入队名单、有人进、有人走(只给 GUID)、解散
func TestDecode_队伍(t *testing.T) {
	m := NewMeter()
	d := &decoder{m: m, now: t0}
	g := func(b byte) []byte { x := make([]byte, 16); x[0] = b; return x }
	d.onEvent(1, map[byte]any{paramEventCode: int16(evPartyJoined), 8: []any{g(1), g(2)}, 9: []string{"我", "甲"}})
	d.onEvent(1, map[byte]any{paramEventCode: int16(evPartyPlayerIn), 1: g(3), 2: "乙"})
	if m.PartySize() != 3 {
		t.Fatalf("队伍 %d", m.PartySize())
	}
	d.onEvent(1, map[byte]any{paramEventCode: int16(evPartyPlayerOut), 1: g(2)})
	if m.PartySize() != 2 || m.party["甲"] {
		t.Fatalf("甲走了:%v", m.party)
	}
	// 形状不对(名字和 GUID 数不一样)不认
	d.onEvent(1, map[byte]any{paramEventCode: int16(evPartyJoined), 8: []any{g(1)}, 9: []string{"x", "y"}})
	if m.PartySize() != 2 {
		t.Fatal("形状不对的入队事件不该认")
	}
	d.onEvent(1, map[byte]any{paramEventCode: int16(evPartyDisband)})
	if m.PartySize() != 0 {
		t.Fatal("解散")
	}
}

// 事件 7 是一个目标、好几下的数组;字段类型按 1.32.040 真实录包
func TestDecode_HealthUpdates数组和进图(t *testing.T) {
	m := NewMeter()
	d := &decoder{m: m, now: t0}
	d.onResponse(1, 0, "", map[byte]any{paramOpCode: int16(opJoin), 0: int64(671057), 2: "Starkkkk"})
	d.onEvent(1, map[byte]any{paramEventCode: int16(evNewCharacter), 0: int64(674119), 1: "MrSinloo", 8: "G"})
	d.onEvent(1, map[byte]any{paramEventCode: int16(evHealthUpdates), 0: int64(674119),
		1: []int32{47200838, 47200838}, 2: []float32{-21, -68}, 3: []float32{1274, 1206},
		4: []byte{2, 2}, 5: []byte{1, 2}, 6: []int32{671057, 671057}, 7: []int16{-1, 2865}})
	d.onEvent(1, map[byte]any{paramEventCode: int16(evHealthUpdate), 0: int64(671057), 1: int32(47199567),
		2: float32(-170), 3: float32(1212), 4: byte(2), 5: byte(5), 6: int64(674119), 7: int16(2863)})
	s, _ := m.Snapshot(SegCurrent, ModeDamage, ScopePlayers, noName)
	if len(s.Rows) != 2 || s.Rows[0].Name != "MrSinloo" || s.Rows[0].Value != 170 ||
		s.Rows[1].Name != "Starkkkk" || !s.Rows[1].Self || s.Rows[1].Value != 89 || len(s.Rows[1].Spells) != 2 {
		t.Fatalf("%+v", s.Rows)
	}
}

func TestDedupe_两张网卡上的同一个包只算一次(t *testing.T) {
	var d dedupe
	p := []byte{1, 2, 3, 4}
	if d.dup(p, sec(0)) || !d.dup(p, sec(0.001)) {
		t.Fatal("第二次应判重")
	}
	if d.dup([]byte{1, 2, 3, 5}, sec(0.002)) {
		t.Fatal("不同的包不能判重")
	}
	if d.dup(p, sec(10)) {
		t.Fatal("过了窗口再来同样的包不算重复")
	}
}

func TestGuard_只接受本机同源(t *testing.T) {
	e := newEngine()
	e.live = newLiveCapture(nil)
	h := e.routes()
	do := func(method, host, origin string) int {
		r := httptest.NewRequest(method, "http://"+host+"/api/reset", nil)
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if c := do(http.MethodPost, "127.0.0.1:5000", "http://127.0.0.1:5000"); c != http.StatusNoContent {
		t.Fatalf("同源重置 %d", c)
	}
	if c := do(http.MethodPost, "127.0.0.1:5000", "https://evil.example"); c != http.StatusForbidden {
		t.Fatalf("跨站重置应拒 %d", c)
	}
	if c := do(http.MethodGet, "evil.example:5000", ""); c != http.StatusForbidden {
		t.Fatalf("DNS rebinding 应拒 %d", c)
	}
	r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:5000/api/state?mode=x", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("口径只认白名单 %d", w.Code)
	}
}

// 真实录包(1.32.040,Martlock 传送门城里别人的决斗)走完整条链。录包开始前就在场、认不出身份的
// 也算(中途开的情形)。录包里自己没打架:别人的决斗只进「全部」,不单独开场。录包不进仓库,不在就跳过
const localCapture = "../../internal/protocol/testdata/local/market-1.32.040.pcap"

func TestLocalCapture_回放真实决斗(t *testing.T) {
	if _, err := os.Stat(localCapture); errors.Is(err, fs.ErrNotExist) {
		t.Skipf("%s 不在本机,跳过", localCapture)
	}
	m := NewMeter()
	d := &decoder{m: m}
	h := capture.Handler{OnResponse: d.onResponse, OnEvent: d.onEvent}
	if _, err := capture.ReadFile(context.Background(), localCapture, 0, h, func(at time.Time) { d.now = at }); err != nil {
		t.Fatal(err)
	}
	_, fights := m.Snapshot(SegOverall, ModeDamage, ScopePlayers, noName)
	all, _ := m.Snapshot(SegOverall, ModeDamage, ScopePlayers, noName)
	// 368 / 10569:有两条「系统」类自伤(来源=目标,各 1200)不再算伤害
	if m.Events() != 368 || len(fights) != 0 || all.Total != 10569 || all.Rows[0].Name != "Crrit" || all.Rows[0].Value != 3420 {
		t.Fatalf("事件 %d、%d 场、合计 %v、第一 %+v", m.Events(), len(fights), all.Total, all.Rows[0])
	}
}

// 原始套接字那一路收到的是整个 IPv4 包,自己拆 UDP、按端口滤
func TestIPv4UDPPayload(t *testing.T) {
	pkt := func(src, dst uint16, frag uint16, payload string) []byte {
		b := make([]byte, 20+8+len(payload))
		b[0], b[9] = 0x45, 17
		b[6], b[7] = byte(frag>>8), byte(frag)
		u := b[20:]
		u[0], u[1], u[2], u[3] = byte(src>>8), byte(src), byte(dst>>8), byte(dst)
		l := 8 + len(payload)
		u[4], u[5] = byte(l>>8), byte(l)
		copy(u[8:], payload)
		return b
	}
	ps := &portSet{ports: map[uint16]bool{5056: true, 51146: true}}
	if got := ipv4UDPPayload(pkt(5056, 40000, 0, "photon"), ps); string(got) != "photon" {
		t.Fatalf("服务器端口:%q", got)
	}
	if got := ipv4UDPPayload(pkt(51146, 7000, 0x4000, "game"), ps); string(got) != "game" {
		t.Fatalf("游戏端口(带不分片标志):%q", got)
	}
	if got := ipv4UDPPayload(pkt(1000, 2000, 0, "x"), ps); got != nil {
		t.Fatal("别的端口要滤掉")
	}
	if got := ipv4UDPPayload(pkt(5056, 2000, 0x0010, "x"), ps); got != nil {
		t.Fatal("非第一片要丢")
	}
	ps.wide = true
	if got := ipv4UDPPayload(pkt(1000, 2000, 0, "any"), ps); string(got) != "any" {
		t.Fatal("放宽后全部 UDP 都收")
	}
	tcp := pkt(5056, 1, 0, "x")
	tcp[9] = 6
	if ipv4UDPPayload(tcp, ps) != nil {
		t.Fatal("TCP 不归这里")
	}
}

// 借鉴 StatisticsAnalysis:入队名单的 GUID 可能是一整块字节、名字可能是 []any;
// 没见过入队、只在视野里见过的人(NewCharacter k7)离队也认得;名单里的自己不算队友
func TestDecode_队伍名单的另一种形态(t *testing.T) {
	m := NewMeter()
	d := &decoder{m: m, now: t0}
	d.onResponse(1, 0, "", map[byte]any{paramOpCode: int16(opJoin), 0: int64(1), 2: "我"})
	g := func(b byte) []byte { x := make([]byte, 16); x[0] = b; return x }
	flat := append(append(append([]byte{}, g(1)...), g(2)...), g(3)...)
	d.onEvent(1, map[byte]any{paramEventCode: int16(evPartyJoined), 8: flat, 9: []any{"我", "甲", "乙"}})
	if m.PartySize() != 2 {
		t.Fatalf("队友 %d(名单 %v)", m.PartySize(), m.party)
	}
	d.onEvent(1, map[byte]any{paramEventCode: int16(evNewCharacter), 0: int64(50), 1: "丙", 7: g(9)})
	d.onEvent(1, map[byte]any{paramEventCode: int16(evPartyPlayerIn), 1: g(9), 2: "丙"})
	d.onEvent(1, map[byte]any{paramEventCode: int16(evPartyPlayerOut), 1: g(2)})
	if m.PartySize() != 2 || m.party["甲"] || !m.party["丙"] {
		t.Fatalf("甲走丙来:%v", m.party)
	}
	// 半块 GUID 不认
	if guidList(flat[:20]) != nil {
		t.Fatal("长度不是 16 的倍数不该认")
	}
}

// 服务端说全队脱战,马上再打就是新的一场(不用等 8 秒)
func TestMeter_服务端脱战就分场(t *testing.T) {
	m := NewMeter()
	d := &decoder{m: m, now: t0}
	m.Joined(1, "我")
	d.onEvent(1, map[byte]any{paramEventCode: int16(evCombatState), 0: int64(1), 1: true, 2: false})
	m.Health(sec(0), 100, 1, 7, -300, 1, 2, 0, false)
	d.onEvent(1, map[byte]any{paramEventCode: int16(evCombatState), 0: int64(1), 1: false, 2: false})
	m.Health(sec(2), 100, 1, 7, -40, 1, 2, 0, false)
	s, fights := m.Snapshot(SegCurrent, ModeDamage, ScopeParty, func(int) string { return "" })
	if len(fights) != 2 || s.Total != 40 {
		t.Fatalf("场数 %d,当前 %v", len(fights), s.Total)
	}
	// 路人的战斗状态不影响
	d.onEvent(1, map[byte]any{paramEventCode: int16(evCombatState), 0: int64(77), 1: true, 2: true})
	d.onEvent(1, map[byte]any{paramEventCode: int16(evCombatState), 0: int64(1), 1: true})
	d.onEvent(1, map[byte]any{paramEventCode: int16(evCombatState), 0: int64(1), 1: false, 2: false})
	if !m.closed {
		t.Fatal("我脱战了,路人不该挡着")
	}
}

// 满血时的治疗算过量,不进治疗量;自己扣自己的血不算伤害
func TestMeter_过量治疗和自伤(t *testing.T) {
	m := NewMeter()
	m.Joined(1, "我")
	m.Health(sec(0), 1, 2, 5, -100, 1, 0, 900, true) // 挨打到 900
	m.Health(sec(1), 1, 1, 6, 100, 0, 0, 1000, true) // 奶回 1000:有效
	m.Health(sec(2), 1, 1, 6, 100, 0, 0, 1000, true) // 满血还奶:过量
	m.Health(sec(3), 1, 1, 8, -50, 2, 7, 950, true)  // 技能扣自己血:不算伤害
	s, _ := m.Snapshot(SegCurrent, ModeHeal, ScopeAll, func(int) string { return "" })
	if len(s.Rows) != 1 || s.Rows[0].Value != 100 || len(s.Rows[0].Kinds) != 1 || s.Rows[0].Kinds[0].Value != 100 {
		t.Fatalf("治疗 %+v", s.Rows)
	}
	s, _ = m.Snapshot(SegCurrent, ModeDamage, ScopeAll, func(int) string { return "" })
	for _, r := range s.Rows {
		if r.Self {
			t.Fatalf("自伤进了伤害:%+v", r)
		}
	}
}

// 队伍名单存盘:重开程序读回来;换了角色作废;过期、改坏的不用;实况名单一来就换掉
func TestParty_存盘读回(t *testing.T) {
	dir := t.TempDir()
	m := NewMeter()
	m.Joined(1, "我")
	m.PartySet([]string{"我", "甲", "乙"})
	ver := saveParty(m, dir, -1, t0)
	if again := saveParty(m, dir, ver, t0); again != ver {
		t.Fatal("没变不该重存")
	}

	m2 := NewMeter()
	loadParty(m2, dir, t0.Add(time.Hour))
	if !m2.PartyRestored() {
		t.Fatal("没读回来")
	}
	m2.Joined(5, "我")
	if m2.PartySize() != 2 || !m2.PartyRestored() {
		t.Fatalf("读回后队友 %d", m2.PartySize())
	}
	m2.PartySet([]string{"我", "丙"})
	if m2.PartyRestored() || m2.PartySize() != 1 {
		t.Fatal("实况名单该把存的换掉")
	}

	m3 := NewMeter()
	loadParty(m3, dir, t0.Add(time.Hour))
	m3.Joined(5, "另一个角色")
	if m3.PartySize() != 0 {
		t.Fatal("换了角色,存的名单不该作数")
	}

	m4 := NewMeter()
	loadParty(m4, dir, t0.Add(partyMaxAge+time.Minute))
	if m4.PartyRestored() {
		t.Fatal("过期的不该用")
	}

	os.WriteFile(filepath.Join(dir, partyFile), []byte(`{"saved":"2026-12-06T20:00:00Z","self":"我","names":[""]}`), 0o644)
	m5 := NewMeter()
	loadParty(m5, dir, t0)
	if m5.PartyRestored() {
		t.Fatal("空名字的不该用")
	}
}

// 238 PartyPlayerUpdated:k0 名字 + k1 布尔,算进队伍
func TestDecode_队员状态更新(t *testing.T) {
	m := NewMeter()
	d := &decoder{m: m, now: t0}
	d.onEvent(1, map[byte]any{paramEventCode: int16(evPartyUpdated), 0: "甲", 1: true, 3: uint8(5)})
	d.onEvent(1, map[byte]any{paramEventCode: int16(evPartyUpdated), 0: "乙", 1: int32(3)}) // 形状不对
	if !m.party["甲"] || m.party["乙"] {
		t.Fatalf("名单 %v", m.party)
	}
}
