package main

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"albion-guild/internal/capture"
)

var t0 = time.Date(2026, 12, 6, 20, 0, 0, 0, time.UTC)

func sec(s float64) time.Time { return t0.Add(time.Duration(s * float64(time.Second))) }

func noName(int) string { return "" }

func TestMeter_分场_伤害治疗_每秒(t *testing.T) {
	m := NewMeter()
	m.Joined(1, "我")
	m.SawCharacter(2, "队友", "公会")
	m.SawMob(100)
	m.SawMob(101)
	m.Health(sec(0), 100, 1, 7, -300) // 我打怪
	m.Health(sec(5), 100, 2, 9, -100) // 队友打怪
	m.Health(sec(9), 1, 2, 11, 50)    // 队友奶我
	m.Health(sec(9), 100, 101, 3, -1) // 怪打怪:不进统计
	// 停了超过 8 秒:新的一场
	m.Health(sec(30), 100, 1, 7, -40)

	s, fights := m.Snapshot(SegCurrent, ModeDamage, true, noName)
	if len(fights) != 2 || s.ID != 2 || s.Total != 40 || len(s.Rows) != 1 || !s.Rows[0].Self {
		t.Fatalf("当前应是第二场、只有我 40:%+v %v", s, fights)
	}
	first, _ := m.Snapshot(1, ModeDamage, true, noName)
	if first.Seconds != 9 || first.Total != 400 || first.Rows[0].Name != "我" || first.Rows[0].Value != 300 {
		t.Fatalf("第一场 9 秒、我 300 队友 100:%+v", first)
	}
	if ps := first.Rows[0].PerSec; ps < 33.3 || ps > 33.4 {
		t.Fatalf("我每秒 %v,应为 300/9", ps)
	}
	if first.Label != "20:00:00 · 怪物" && !strings.HasSuffix(first.Label, "· 怪物") {
		t.Fatalf("场名应带挨打最多的那个:%q", first.Label)
	}
	heal, _ := m.Snapshot(1, ModeHeal, true, noName)
	if len(heal.Rows) != 1 || heal.Rows[0].Name != "队友" || heal.Rows[0].Value != 50 {
		t.Fatalf("治疗:%+v", heal)
	}
	taken, _ := m.Snapshot(SegOverall, ModeTaken, false, noName)
	if taken.Total != 440 || taken.Rows[0].ID != 100 || len(taken.Rows[0].Spells) != 2 {
		t.Fatalf("承伤:怪挨了 440,按来源拆两行:%+v", taken)
	}
	all, _ := m.Snapshot(SegOverall, ModeDamage, true, noName)
	if all.Total != 440 || all.Label != "全部" {
		t.Fatalf("全部:%+v", all)
	}
	m.Reset()
	if s, f := m.Snapshot(SegCurrent, ModeDamage, true, noName); len(s.Rows) != 0 || len(f) != 0 {
		t.Fatal("重置后应清空")
	}
}

// 先挨打后看到 NewCharacter(包乱序、或者对象刚进视野):名字要补上
func TestMeter_后认出的名字补上(t *testing.T) {
	m := NewMeter()
	m.Joined(1, "我")
	m.Health(sec(0), 1, 5, 3, -10)
	m.SawCharacter(5, "路人", "")
	s, _ := m.Snapshot(SegCurrent, ModeDamage, false, noName)
	if len(s.Rows) != 1 || s.Rows[0].Name != "路人" || !s.Rows[0].Player {
		t.Fatalf("%+v", s.Rows)
	}
}

// 程序是游戏中途开的:没抓到进图,认不出自己,打的也是开之前就在的假人。
// 两边都认不出也要算,显示成「未识别」(2026-12-06 实况:打训练假人,一条都没进统计)
func TestMeter_中途开认不出的也算(t *testing.T) {
	m := NewMeter()
	m.Health(sec(0), 900, 800, 7, -120)
	s, _ := m.Snapshot(SegCurrent, ModeDamage, true, noName)
	if len(s.Rows) != 1 || s.Rows[0].ID != 800 || s.Rows[0].Mob || s.Rows[0].Value != 120 || m.SelfKnown() {
		t.Fatalf("%+v", s.Rows)
	}
	if !strings.Contains(s.Label, "未识别 #900") {
		t.Fatalf("场名 %q", s.Label)
	}
}

// 换区:对象 id 作废,旧区的 5 号不能把名字带到新区
func TestMeter_换区清掉认识的人(t *testing.T) {
	m := NewMeter()
	m.Joined(1, "我")
	m.SawCharacter(5, "旧区的人", "")
	m.Joined(1, "我")
	m.Health(sec(0), 5, 1, 3, -10)
	s, _ := m.Snapshot(SegCurrent, ModeTaken, false, noName)
	if len(s.Rows) != 1 || s.Rows[0].Name != "" || s.Rows[0].Player {
		t.Fatalf("%+v", s.Rows)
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
	s, _ := m.Snapshot(SegCurrent, ModeDamage, true, noName)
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
// 也算(中途开的情形),所以比只算已知玩家多。录包不进仓库,不在就跳过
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
	_, fights := m.Snapshot(SegOverall, ModeDamage, true, noName)
	all, _ := m.Snapshot(SegOverall, ModeDamage, true, noName)
	if m.Events() != 370 || len(fights) != 4 || all.Total != 12969 || all.Rows[0].Name != "Crrit" || all.Rows[0].Value != 3420 {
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
