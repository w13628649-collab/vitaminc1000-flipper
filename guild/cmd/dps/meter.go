package main

import (
	"sort"
	"strconv"
	"sync"
	"time"
)

// 伤害统计:像魔兽世界的 Details / Recount 那样,按「一场战斗」分段,每段里按人统计
// 伤害、治疗、承伤,每人再按技能拆开。
//
// 数据源是服务端广播的血量变化(HealthUpdate / HealthUpdates,见 decode.go):
// 谁(causer)用哪个技能让谁(target)的血变了多少。变化是负数就是伤害,正数就是治疗。
// 只看得到同步给自己客户端的那些对象,也就是视野里的;离得太远的人打的伤害看不到。

// fightIdle 是多久没有新的伤害 / 治疗就算这场打完了,下一下算新的一场
const fightIdle = 8 * time.Second

// maxFights 是保留最近几场
const maxFights = 30

// Actor 是一个参战对象。名字来自进图(自己)和 NewCharacter(别的玩家);怪物和
// 不认识的对象没有名字。
type Actor struct {
	ID     int64
	Name   string
	Guild  string
	Player bool
	Mob    bool // 见过 NewMob 的;既不是玩家也不是怪的是「未识别」(程序开之前就在视野里的)
	Self   bool
}

type spellStat struct {
	Amount float64
	Hits   int
	Max    float64
}

// actorStat 是一个对象在一场战斗里的数
type actorStat struct {
	Actor
	Damage, Heal, Taken, Healed float64
	DmgHits, HealHits           int
	DmgSpells, HealSpells       map[int]*spellStat
	TakenFrom                   map[int64]float64
}

func (a *actorStat) addSpell(m *map[int]*spellStat, spell int, v float64) {
	if *m == nil {
		*m = map[int]*spellStat{}
	}
	s := (*m)[spell]
	if s == nil {
		s = &spellStat{}
		(*m)[spell] = s
	}
	s.Amount += v
	s.Hits++
	if v > s.Max {
		s.Max = v
	}
}

// Fight 是一场战斗(或「全部」那个汇总段)
type Fight struct {
	ID         int
	Start, End time.Time
	Actors     map[int64]*actorStat
}

func newFight(id int, at time.Time) *Fight {
	return &Fight{ID: id, Start: at, End: at, Actors: map[int64]*actorStat{}}
}

// Seconds 是这场打了多久,算每秒伤害用。至少按 1 秒算,免得一下就打完的那场除出天文数字
func (f *Fight) Seconds() float64 {
	return max(1, f.End.Sub(f.Start).Seconds())
}

func (f *Fight) actor(a Actor) *actorStat {
	s := f.Actors[a.ID]
	if s == nil {
		s = &actorStat{Actor: a}
		f.Actors[a.ID] = s
	} else if a.Name != "" {
		s.Actor = a // 名字后来才认出来的,跟着更新
	}
	return s
}

// Meter 收血量变化、认人,按战斗分段统计。并发安全:抓包 goroutine 写,界面读。
type Meter struct {
	mu      sync.Mutex
	ents    map[int64]Actor // 这个区里认识的对象;换区清空(对象 id 换区后会复用)
	selfID  int64
	self    Actor
	fights  []*Fight
	cur     *Fight
	overall *Fight
	nextID  int
	events  int64
}

func NewMeter() *Meter {
	return &Meter{ents: map[int64]Actor{}}
}

// Joined 是自己进了一个区:对象 id 全部作废,只认得自己
func (m *Meter) Joined(selfID int64, name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ents = map[int64]Actor{}
	m.selfID = selfID
	m.self = Actor{ID: selfID, Name: name, Player: true, Self: true}
	m.ents[selfID] = m.self
	m.cur = nil // 换区就算这场打完了
}

// SawCharacter 是视野里出现了一个玩家
func (m *Meter) SawCharacter(id int64, name, guild string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a := Actor{ID: id, Name: name, Guild: guild, Player: true, Self: id == m.selfID && m.selfID != 0}
	m.ents[id] = a
	// 这场里已经记下了、当时还不知道名字的,补上
	for _, f := range []*Fight{m.cur, m.overall} {
		if f != nil {
			if s := f.Actors[id]; s != nil {
				s.Actor = a
			}
		}
	}
}

// SawMob 是视野里出现了一个怪
func (m *Meter) SawMob(id int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.ents[id]; !ok {
		m.ents[id] = Actor{ID: id, Mob: true}
	}
}

func (m *Meter) lookup(id int64) Actor {
	if a, ok := m.ents[id]; ok {
		return a
	}
	return Actor{ID: id}
}

// Health 记一次血量变化:causer 用 spell 让 target 的血变了 delta(负数是伤害)。
// at 是抓包时刻(回放时是包上的时间)。
func (m *Meter) Health(at time.Time, target, causer int64, spell int, delta float64) {
	if delta == 0 || causer == 0 {
		return // 没有来源的(掉落伤害、回血)不进统计
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	src, dst := m.lookup(causer), m.lookup(target)
	// 怪打怪:和玩家无关,不开战斗。认不出的照样算:程序是游戏中途开的、还没切过区时,
	// 连自己都认不出(2026-12-06 实况:打训练假人,一条都没进统计)
	if src.Mob && dst.Mob {
		return
	}
	m.events++
	if m.cur == nil || at.Sub(m.cur.End) > fightIdle {
		m.nextID++
		m.cur = newFight(m.nextID, at)
		m.fights = append(m.fights, m.cur)
		if len(m.fights) > maxFights {
			m.fights = m.fights[len(m.fights)-maxFights:]
		}
	}
	if m.overall == nil {
		m.overall = newFight(0, at)
	}
	for _, f := range []*Fight{m.cur, m.overall} {
		if at.After(f.End) {
			f.End = at
		}
		s, t := f.actor(src), f.actor(dst)
		if delta < 0 {
			v := -delta
			s.Damage += v
			s.DmgHits++
			s.addSpell(&s.DmgSpells, spell, v)
			t.Taken += v
			if t.TakenFrom == nil {
				t.TakenFrom = map[int64]float64{}
			}
			t.TakenFrom[causer] += v
		} else {
			s.Heal += delta
			s.HealHits++
			s.addSpell(&s.HealSpells, spell, delta)
			t.Healed += delta
		}
	}
}

// SelfKnown:认出自己没有(抓到过进图)
func (m *Meter) SelfKnown() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.selfID != 0
}

// Reset 清掉所有战斗,认识的人留着
func (m *Meter) Reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.fights, m.cur, m.overall, m.nextID = nil, nil, nil, 0
}

// ── 给界面的快照 ──

type SpellRow struct {
	Spell int     `json:"spell"`
	Name  string  `json:"name"`
	Value float64 `json:"value"`
	Hits  int     `json:"hits"`
	Max   float64 `json:"max"`
	Pct   float64 `json:"pct"`
}

type Row struct {
	ID     int64      `json:"id"`
	Name   string     `json:"name"`
	Guild  string     `json:"guild,omitempty"`
	Player bool       `json:"player"`
	Mob    bool       `json:"mob"`
	Self   bool       `json:"self"`
	Value  float64    `json:"value"`
	PerSec float64    `json:"per_sec"`
	Pct    float64    `json:"pct"`
	Hits   int        `json:"hits"`
	Spells []SpellRow `json:"spells,omitempty"`
}

type FightInfo struct {
	ID      int     `json:"id"`
	Label   string  `json:"label"`
	Start   string  `json:"start"`
	Seconds float64 `json:"seconds"`
}

type Segment struct {
	FightInfo
	Mode  string  `json:"mode"`
	Total float64 `json:"total"`
	Rows  []Row   `json:"rows"`
}

// 统计口径
const (
	ModeDamage = "damage" // 造成伤害
	ModeHeal   = "heal"   // 治疗
	ModeTaken  = "taken"  // 承受伤害
)

// SegCurrent / SegOverall 是快照里「当前这场」「全部」的段号
const (
	SegCurrent = -1
	SegOverall = 0
)

// Snapshot 取一段的统计。seg:SegCurrent 当前(或刚打完的)那场,SegOverall 全部,正数是那场的 id。
// playersOnly 时不列怪(认不出的照样列,可能就是自己)。spellName 把技能编号翻成名字
func (m *Meter) Snapshot(seg int, mode string, playersOnly bool, spellName func(int) string) (Segment, []FightInfo) {
	m.mu.Lock()
	defer m.mu.Unlock()
	fights := make([]FightInfo, 0, len(m.fights))
	for i := len(m.fights) - 1; i >= 0; i-- {
		fights = append(fights, m.info(m.fights[i]))
	}
	var f *Fight
	switch {
	case seg == SegOverall:
		f = m.overall
	case seg == SegCurrent:
		if len(m.fights) > 0 {
			f = m.fights[len(m.fights)-1]
		}
	default:
		for _, x := range m.fights {
			if x.ID == seg {
				f = x
			}
		}
	}
	out := Segment{Mode: mode, Rows: []Row{}}
	if f == nil {
		return out, fights
	}
	out.FightInfo = m.info(f)
	if f == m.overall {
		out.Label = "全部"
	}
	secs := f.Seconds()
	for _, s := range f.Actors {
		if playersOnly && s.Mob {
			continue
		}
		var v float64
		var hits int
		var spells map[int]*spellStat
		switch mode {
		case ModeHeal:
			v, hits, spells = s.Heal, s.HealHits, s.HealSpells
		case ModeTaken:
			v = s.Taken
		default:
			v, hits, spells = s.Damage, s.DmgHits, s.DmgSpells
		}
		if v <= 0 {
			continue
		}
		r := Row{ID: s.ID, Name: s.Name, Guild: s.Guild, Player: s.Player, Mob: s.Mob, Self: s.Self,
			Value: v, PerSec: v / secs, Hits: hits}
		for id, sp := range spells {
			r.Spells = append(r.Spells, SpellRow{Spell: id, Name: spellName(id), Value: sp.Amount,
				Hits: sp.Hits, Max: sp.Max, Pct: sp.Amount / v})
		}
		if mode == ModeTaken {
			// 承伤按「被谁打的」拆
			for from, amt := range s.TakenFrom {
				src := f.Actors[from]
				name := "#" + strconv.FormatInt(from, 10)
				if src != nil && src.Name != "" {
					name = src.Name
				}
				r.Spells = append(r.Spells, SpellRow{Spell: -2, Name: name, Value: amt, Pct: amt / v})
			}
		}
		sort.Slice(r.Spells, func(i, j int) bool { return r.Spells[i].Value > r.Spells[j].Value })
		out.Rows = append(out.Rows, r)
		out.Total += v
	}
	sort.Slice(out.Rows, func(i, j int) bool {
		if out.Rows[i].Value != out.Rows[j].Value {
			return out.Rows[i].Value > out.Rows[j].Value
		}
		return out.Rows[i].ID < out.Rows[j].ID
	})
	for i := range out.Rows {
		out.Rows[i].Pct = out.Rows[i].Value / out.Total
	}
	return out, fights
}

// info 给一场起个名字:开始时刻 + 挨打最多的那个非自己的对象(一般就是打的那个怪 / 那个人)
func (m *Meter) info(f *Fight) FightInfo {
	fi := FightInfo{ID: f.ID, Start: f.Start.Local().Format("15:04:05"), Seconds: f.Seconds()}
	var top *actorStat
	for _, s := range f.Actors {
		if s.Self || s.Taken <= 0 {
			continue
		}
		if top == nil || s.Taken > top.Taken || (s.Taken == top.Taken && s.ID < top.ID) {
			top = s
		}
	}
	target := "?"
	if top != nil {
		if top.Name != "" {
			target = top.Name
		} else if top.Mob {
			target = "怪物"
		} else {
			target = "未识别 #" + strconv.FormatInt(top.ID, 10)
		}
	}
	fi.Label = fi.Start + " · " + target
	return fi
}

// Events 是进了统计的血量变化条数(状态栏用)
func (m *Meter) Events() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.events
}
