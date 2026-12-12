package main

import (
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"albion-guild/internal/photon"
)

// Photon 消息 → 伤害统计。用到的码和键都按 1.32.040 的真实录包核对过
// (docs/market-capture-handoff-2026-11-23.md 那段 Martlock 录包里有一场决斗):
//
//	事件 6 HealthUpdate   k0 目标 · k1 服务端时刻 · k2 血量变化(float32,负数是伤害) · k3 新血量
//	                      k4 效果类型 · k5 效果来源 · k6 来源对象 · k7 技能编号(-1 = 普攻)
//	事件 7 HealthUpdates  同上,k0 是一个目标,k1~k7 是数组(一包里同一个目标挨的好几下)
//	事件 29 NewCharacter  k0 对象 · k1 名字 · k7 GUID · k8 公会
//	事件 277 InCombatStateUpdate  k0 对象 · k1 主动战斗(打别人) · k2 被动战斗(挨打),两个都 false = 脱战
//	事件 123 NewMob       k0 对象 · k1 怪物编号(减 16 是 mobs 里的下标,见 gamedata.go)
//	操作 2 Join 的响应    k0 自己的对象 · k2 角色名
//
// 队伍事件的码取自 1.32.030 的码表,1.32.040 上还没在录包里见过,所以除了认码还按字段形状核一遍
// (同 StatisticsAnalysis 的 PartyJoinedEvent 等):
//
//	230 PartyJoined        k8 队员 GUID · k9 队员名数组(两者等长)。k8 有两种形态:每人一个 16 字节数组,
//	                       或者 16×人数 的一整块字节(StatisticsAnalysis 两种都认;以前只认前一种,
//	                       碰上后一种人数对不上就整条丢掉——2026-12-08「11 人的队,队友 0 人」最可能就是这个)
//	232 PartyPlayerJoined  k1 GUID · k2 名字
//	234 PartyPlayerLeft    k1 GUID(没有名字,靠前两个事件和 NewCharacter k7 记下的 GUID → 名字)
//	231 PartyDisbanded
//	238 PartyPlayerUpdated k0 名字 · k1 布尔(StatisticsAnalysis 的注释:map[0:Bruno313 1:true 3:5])。
//	                       只要是这个形状就把名字算进队伍——程序重开后没赶上入队,靠它补
//
// 事件的真码在 params[252],操作的在 params[253](Protocol18)。码随游戏升版可能变,
// 变了这里就一条都对不上,状态栏的「伤害事件」会一直是 0
const (
	evHealthUpdate   = 6
	evHealthUpdates  = 7
	evNewCharacter   = 29
	evNewMob         = 123
	evPartyJoined    = 230
	evPartyDisband   = 231
	evPartyPlayerIn  = 232
	evPartyPlayerOut = 234
	evPartyUpdated   = 238
	evCombatState    = 277
	opJoin           = 2

	paramEventCode = 252
	paramOpCode    = 253
)

// decoder 把一个 Photon 解析器的回调接到 Meter 上。now 是当前这个包的抓包时刻,
// 由喂包的那一个 goroutine 在每个包之前设好(回放时就是包上的时间)
type decoder struct {
	m     *Meter
	now   time.Time
	guids map[string]string // 队员 GUID → 名字(PartyPlayerLeft 只给 GUID)
	seen  map[int64]bool    // diagnose 记过的事件码
}

// diagnose 认队伍用。2026-12-08 实况:11 人的队,切区后「队友 0 人」——要么进区不重发队伍名单,
// 要么 1.32.050 的队伍事件码变了。所以:
//   - 队伍码段(228~248、504~509)和任何带名字数组的事件,每个码第一次出现时把字段形状写进日志
//   - 不在 230 上、但形状像入队名单(GUID 数组 + 等长名字数组)的,也当入队名单用
func (d *decoder) diagnose(code int64, params map[byte]any) {
	d.logShape("事件", code, params, (code >= 228 && code <= 248) || (code >= 504 && code <= 509))
	if code != evPartyJoined {
		if names := strList(params[9]); len(names) > 0 && len(guidList(params[8])) == len(names) {
			slog.Info("按形状认出入队名单", "code", code, "members", len(names))
			d.partyJoined(params)
		}
	}
}

// logShape:每个 (种类, 码) 第一次出现时,force 或者带一串名字([]string 两个以上)的,把字段形状写进日志
func (d *decoder) logShape(kind string, code int64, params map[byte]any, force bool) {
	key := code
	if kind != "事件" {
		key = -code - 1
	}
	if d.seen[key] {
		return
	}
	shape := make([]string, 0, len(params))
	names := false
	for k, v := range params {
		s := fmt.Sprintf("k%d:%T", k, v)
		switch x := v.(type) {
		case []string:
			s += fmt.Sprintf("(%d)", len(x))
			names = names || len(x) >= 2
		case []any:
			s += fmt.Sprintf("(%d)", len(x))
		case []byte:
			s += fmt.Sprintf("(%d)", len(x))
		}
		shape = append(shape, s)
	}
	if !force && !names {
		return
	}
	if d.seen == nil {
		d.seen = map[int64]bool{}
	}
	d.seen[key] = true
	sort.Strings(shape)
	slog.Info("队伍诊断:消息形状", "kind", kind, "code", code, "shape", strings.Join(shape, " "))
}

func (d *decoder) parser() *photon.PhotonParser {
	return photon.NewPhotonParser(nil, d.onResponse, d.onEvent)
}

func (d *decoder) onResponse(_ byte, _ int16, _ string, params map[byte]any) {
	code, ok := num(params[paramOpCode])
	if !ok {
		return
	}
	d.logShape("响应", code, params, false)
	if code != opJoin {
		return
	}
	id, ok := num(params[0])
	if !ok {
		return
	}
	name, _ := params[2].(string)
	d.m.Joined(id, name)
}

func (d *decoder) onEvent(_ byte, params map[byte]any) {
	code, ok := num(params[paramEventCode])
	if !ok {
		return
	}
	d.diagnose(code, params)
	switch code {
	case evHealthUpdate:
		target, ok1 := num(params[0])
		delta, ok2 := fnum(params[2])
		hp, hpOK := fnum(params[3])
		causer, _ := num(params[6])
		spell, ok3 := num(params[7])
		et, _ := num(params[4])
		eo, _ := num(params[5])
		if ok1 && ok2 {
			if !ok3 {
				spell = -1
			}
			d.m.Health(d.now, target, causer, int(spell), delta, uint8(et), uint8(eo), hp, hpOK)
		}
	case evHealthUpdates:
		target, ok := num(params[0])
		if !ok {
			return
		}
		deltas := fnums(params[2])
		hps := fnums(params[3])
		types, origins := nums(params[4]), nums(params[5])
		causers := nums(params[6])
		spells := nums(params[7])
		at := func(xs []int64, i int, def int64) int64 {
			if i < len(xs) {
				return xs[i]
			}
			return def
		}
		for i, delta := range deltas {
			var hp float64
			if i < len(hps) {
				hp = hps[i]
			}
			d.m.Health(d.now, target, at(causers, i, 0), int(at(spells, i, -1)), delta,
				uint8(at(types, i, 0)), uint8(at(origins, i, 9)), hp, i < len(hps))
		}
	case evNewCharacter:
		id, ok := num(params[0])
		name, _ := params[1].(string)
		if ok && name != "" {
			guild, _ := params[8].(string)
			d.rememberGUID(guidKey(params[7]), name)
			d.m.SawCharacter(id, name, guild)
		}
	case evNewMob:
		if id, ok := num(params[0]); ok {
			idx, _ := num(params[1])
			d.m.SawMob(id, int(idx))
		}
	case evPartyJoined:
		d.partyJoined(params)
	case evPartyPlayerIn:
		guid, name := guidKey(params[1]), str(params[2])
		if name != "" {
			d.rememberGUID(guid, name)
			d.m.PartyAdd(name)
		}
	case evPartyPlayerOut:
		if name := d.guids[guidKey(params[1])]; name != "" {
			d.m.PartyRemove(name)
		}
	case evPartyDisband:
		d.m.PartySet(nil)
	case evPartyUpdated:
		if name := str(params[0]); name != "" {
			if _, ok := params[1].(bool); ok {
				d.m.PartyAdd(name)
			}
		}
	case evCombatState:
		// 认形状:k0 对象、k1/k2 布尔。码漂到别的事件上时形状对不上,宁可不认
		id, ok := num(params[0])
		active, ok1 := params[1].(bool)
		passive, ok2 := params[2].(bool)
		if ok && (ok1 || ok2) {
			d.m.CombatState(id, active || passive)
		}
	}
}

// partyJoined:k8 是 GUID 数组、k9 是名字数组,对不上形状就不认(码漂了宁可不认,也别把
// 别的事件当成入队)
func (d *decoder) partyJoined(params map[byte]any) {
	names := strList(params[9])
	if len(names) == 0 {
		return
	}
	guids := guidList(params[8])
	if len(guids) != len(names) {
		return
	}
	for i, n := range names {
		d.rememberGUID(guids[i], n)
	}
	d.m.PartySet(names)
}

func (d *decoder) rememberGUID(guid, name string) {
	if guid == "" {
		return
	}
	if d.guids == nil || len(d.guids) > 20000 { // 视野里见过的人都记,设个顶免得一直长
		d.guids = map[string]string{}
	}
	d.guids[guid] = name
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

// guidKey 把 16 字节的 GUID 变成 map 的键;不是 16 字节的返回空
func guidKey(v any) string {
	if b, ok := v.([]byte); ok && len(b) == 16 {
		return string(b)
	}
	return ""
}

// strList 认 []string 和元素是字符串的 []any 两种形态
func strList(v any) []string {
	switch x := v.(type) {
	case []string:
		return x
	case []any:
		out := make([]string, len(x))
		for i, e := range x {
			out[i] = str(e)
		}
		return out
	}
	return nil
}

func guidList(v any) []string {
	var out []string
	switch x := v.(type) {
	case []byte: // 16×人数 连成一整块
		if len(x) == 0 || len(x)%16 != 0 {
			return nil
		}
		for i := 0; i < len(x); i += 16 {
			out = append(out, string(x[i:i+16]))
		}
	case [][]byte:
		for _, b := range x {
			out = append(out, guidKey(b))
		}
	case []any:
		for _, b := range x {
			out = append(out, guidKey(b))
		}
	}
	return out
}

// ── Photon 值的类型宽度不固定(按数值大小选 byte / int16 / int32 / int64),统一转 ──

func num(v any) (int64, bool) {
	switch x := v.(type) {
	case int8:
		return int64(x), true
	case uint8:
		return int64(x), true
	case int16:
		return int64(x), true
	case uint16:
		return int64(x), true
	case int32:
		return int64(x), true
	case uint32:
		return int64(x), true
	case int64:
		return x, true
	case uint64:
		return int64(x), true
	case int:
		return int64(x), true
	}
	return 0, false
}

func fnum(v any) (float64, bool) {
	switch x := v.(type) {
	case float32:
		return float64(x), true
	case float64:
		return x, true
	}
	if n, ok := num(v); ok {
		return float64(n), true
	}
	return 0, false
}

func nums(v any) []int64 {
	var out []int64
	switch x := v.(type) {
	case []byte:
		for _, e := range x {
			out = append(out, int64(e))
		}
	case []int16:
		for _, e := range x {
			out = append(out, int64(e))
		}
	case []int32:
		for _, e := range x {
			out = append(out, int64(e))
		}
	case []int64:
		out = x
	case []any:
		for _, e := range x {
			n, _ := num(e)
			out = append(out, n)
		}
	default:
		if n, ok := num(v); ok {
			out = []int64{n}
		}
	}
	return out
}

func fnums(v any) []float64 {
	var out []float64
	switch x := v.(type) {
	case []float32:
		for _, e := range x {
			out = append(out, float64(e))
		}
	case []float64:
		out = x
	case []any:
		for _, e := range x {
			f, _ := fnum(e)
			out = append(out, f)
		}
	default:
		if f, ok := fnum(v); ok {
			out = []float64{f}
		}
	}
	return out
}
