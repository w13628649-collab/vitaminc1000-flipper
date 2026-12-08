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
//	事件 29 NewCharacter  k0 对象 · k1 名字 · k8 公会
//	事件 123 NewMob       k0 对象 · k1 怪物编号(减 16 是 mobs 里的下标,见 gamedata.go)
//	操作 2 Join 的响应    k0 自己的对象 · k2 角色名
//
// 队伍事件的码取自 1.32.030 的码表,1.32.040 上还没在录包里见过,所以除了认码还按字段形状核一遍
// (同 StatisticsAnalysis 的 PartyJoinedEvent 等):
//
//	230 PartyJoined        k8 队员 GUID 数组 · k9 队员名数组(两者等长)
//	232 PartyPlayerJoined  k1 GUID · k2 名字
//	234 PartyPlayerLeft    k1 GUID(没有名字,靠前两个事件记下的 GUID → 名字)
//	231 PartyDisbanded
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
		if names, _ := params[9].([]string); len(names) > 0 && len(guidList(params[8])) == len(names) {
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
		if ss, ok := v.([]string); ok {
			s += fmt.Sprintf("(%d)", len(ss))
			names = names || len(ss) >= 2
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
		causer, _ := num(params[6])
		spell, ok3 := num(params[7])
		et, _ := num(params[4])
		eo, _ := num(params[5])
		if ok1 && ok2 {
			if !ok3 {
				spell = -1
			}
			d.m.Health(d.now, target, causer, int(spell), delta, uint8(et), uint8(eo))
		}
	case evHealthUpdates:
		target, ok := num(params[0])
		if !ok {
			return
		}
		deltas := fnums(params[2])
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
			d.m.Health(d.now, target, at(causers, i, 0), int(at(spells, i, -1)), delta,
				uint8(at(types, i, 0)), uint8(at(origins, i, 9)))
		}
	case evNewCharacter:
		id, ok := num(params[0])
		name, _ := params[1].(string)
		if ok && name != "" {
			guild, _ := params[8].(string)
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
	}
}

// partyJoined:k8 是 GUID 数组、k9 是名字数组,对不上形状就不认(码漂了宁可不认,也别把
// 别的事件当成入队)
func (d *decoder) partyJoined(params map[byte]any) {
	names, ok := params[9].([]string)
	if !ok || len(names) == 0 {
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
	if d.guids == nil {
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

func guidList(v any) []string {
	var out []string
	switch x := v.(type) {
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
