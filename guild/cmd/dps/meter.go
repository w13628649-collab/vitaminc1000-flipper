package main

import (
	"sort"
	"strconv"
	"sync"
	"time"
)

// 伤害统计:像魔兽世界的 Details / Recount 那样,按「一场战斗」分段,每段里按人统计
// 伤害、治疗、承伤,每人再按技能、目标、伤害类型拆开。
//
// 数据源是服务端广播的血量变化(HealthUpdate / HealthUpdates,见 decode.go):
// 谁(causer)用哪个技能让谁(target)的血变了多少。变化是负数就是伤害,正数就是治疗。
// 只看得到同步给自己客户端的那些对象,也就是视野里的。
//
// **认人按角色名**(全服唯一)。场景里的对象 ID 每次切区都重新分配,以前按它记,「全部」里
// 同一个人被拆成好几行,还有切区后分到的 ID 正好是上一个区里别人用过的、把别人的技能记到
// 自己名下(2026-12-07 实况:火焰法杖的技能出现在 VitaminC1000 名下)。怪和认不出的对象没有
// 名字,按「第几个区 + 对象 ID」记,不跨区合并。

// fightIdle 是自己和队友多久没打出、也没受到伤害就算这场打完了,下一下算新的一场。
//
// 分场只看自己和队友(同魔兽世界 Recount:队伍成员是来源或目标才进入战斗、全队脱战才结束)。
// 以前按视野里所有人的伤害算,附近别人一直在打,自己这场就一直不结束,「当前」一直累加
// (2026-12-07 用户反馈)
const fightIdle = 8 * time.Second

// maxFights 是保留最近几场
const maxFights = 50

// Actor 是一个参战对象
type Actor struct {
	Key    string // 统计用的身份:玩家 "p:名字",其余 "z区号:对象ID"
	ID     int64
	Name   string
	Guild  string
	Player bool
	Mob    bool // 见过 NewMob 的;既不是玩家也不是怪的是「未识别」(程序开之前就在视野里的)
	Self   bool
	MobCat string // 怪的分类:boss / miniboss / champion / trash ……
	Boss   bool
	Tier   int
}

type spellStat struct {
	Amount float64
	Hits   int
	Max    float64
}

// 伤害类型(HealthUpdate 的 k4)和来源(k5),取值同 StatisticsAnalysis 的 EffectType / EffectOrigin
var (
	effectTypeName   = map[uint8]string{0: "其他", 1: "物理", 2: "魔法"}
	effectOriginName = map[uint8]string{0: "近战普攻", 1: "远程普攻", 2: "技能直击", 3: "技能范围",
		4: "被动", 5: "持续伤害", 6: "反伤", 7: "技能消耗", 8: "系统", 9: "未知"}
)

// actorStat 是一个对象在一场战斗里的数
type actorStat struct {
	Actor
	Damage, Heal, Taken, Healed float64
	Overheal                    float64 // 治疗时目标已经满血(新血量和上次一样):不计入治疗量
	DmgHits, HealHits           int
	DmgSpells, HealSpells       map[int]*spellStat
	DmgTo, HealTo, TakenFrom    map[string]float64
	DmgType, DmgOrigin          map[uint8]float64
}

func addSpell(m *map[int]*spellStat, spell int, v float64) {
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

func addTo[K comparable](m *map[K]float64, k K, v float64) {
	if *m == nil {
		*m = map[K]float64{}
	}
	(*m)[k] += v
}

// merge 把 o 的数并进 a(认人之前记在临时身份下的那部分)
func (a *actorStat) merge(o *actorStat) {
	a.Damage += o.Damage
	a.Heal += o.Heal
	a.Taken += o.Taken
	a.Healed += o.Healed
	a.Overheal += o.Overheal
	a.DmgHits += o.DmgHits
	a.HealHits += o.HealHits
	for _, p := range []struct{ dst, src *map[int]*spellStat }{{&a.DmgSpells, &o.DmgSpells}, {&a.HealSpells, &o.HealSpells}} {
		for id, s := range *p.src {
			if *p.dst == nil {
				*p.dst = map[int]*spellStat{}
			}
			d := (*p.dst)[id]
			if d == nil {
				d = &spellStat{}
				(*p.dst)[id] = d
			}
			d.Amount += s.Amount
			d.Hits += s.Hits
			d.Max = max(d.Max, s.Max)
		}
	}
	for _, p := range []struct{ dst, src *map[string]float64 }{{&a.DmgTo, &o.DmgTo}, {&a.HealTo, &o.HealTo}, {&a.TakenFrom, &o.TakenFrom}} {
		for k, v := range *p.src {
			addTo(p.dst, k, v)
		}
	}
	for _, p := range []struct{ dst, src *map[uint8]float64 }{{&a.DmgType, &o.DmgType}, {&a.DmgOrigin, &o.DmgOrigin}} {
		for k, v := range *p.src {
			addTo(p.dst, k, v)
		}
	}
}

// Fight 是一场战斗(或「全部」那个汇总段)
type Fight struct {
	ID         int
	Start, End time.Time
	Boss       string // 打过 Boss / 小 Boss 的那场:Boss 的名字
	Actors     map[string]*actorStat
	active     float64 // 只给「全部」用:各场战斗时长之和(站着不打的时间不算进每秒)
	overall    bool
}

func newFight(id int, at time.Time) *Fight {
	return &Fight{ID: id, Start: at, End: at, Actors: map[string]*actorStat{}}
}

// Seconds 是这场打了多久,算每秒用。至少按 1 秒算。「全部」按各场时长之和
func (f *Fight) Seconds() float64 {
	if f.overall {
		return max(1, f.active)
	}
	return max(1, f.End.Sub(f.Start).Seconds())
}

func (f *Fight) actor(a Actor) *actorStat {
	s := f.Actors[a.Key]
	if s == nil {
		s = &actorStat{Actor: a}
		f.Actors[a.Key] = s
	} else {
		s.Actor = a // 名字、分类后来才认出来的,跟着更新
	}
	return s
}

// rekey 把临时身份 old 下的数并到 a.Key 下,其他人记的「打了谁 / 被谁打」也跟着改
func (f *Fight) rekey(old string, a Actor) {
	o := f.Actors[old]
	if o == nil || old == a.Key {
		return
	}
	delete(f.Actors, old)
	f.actor(a).merge(o)
	for _, s := range f.Actors {
		for _, m := range []map[string]float64{s.DmgTo, s.HealTo, s.TakenFrom} {
			if v, ok := m[old]; ok {
				delete(m, old)
				m[a.Key] += v
			}
		}
	}
}

// Meter 收血量变化、认人,按战斗分段统计。并发安全:抓包 goroutine 写,界面读。
type Meter struct {
	mu       sync.Mutex
	zone     int
	ents     map[int64]Actor // 这个区里认识的对象;换区清空(对象 id 换区后会复用)
	selfName string
	party    map[string]bool // 队友的角色名(不含自己)
	fights   []*Fight
	cur      *Fight
	overall  *Fight
	nextID   int
	events   int64
	hp       map[int64]float64 // 这个区里每个对象最后一次的血量(认过量治疗)
	combat   map[string]bool   // 服务端说正在战斗的自己 / 队友(事件 277)
	closed   bool              // 服务端说全队都脱战了:cur 到此为止,下一下开新的一场
	partyVer int               // 队伍名单每变一次加一(存盘用)
	restored string            // 队伍名单是上次存下来的:当时是哪个角色存的;实况收到队伍消息后清空
}

func NewMeter() *Meter {
	return &Meter{ents: map[int64]Actor{}, party: map[string]bool{}, hp: map[int64]float64{}, combat: map[string]bool{}}
}

func (m *Meter) zoneKey(id int64) string {
	return "z" + strconv.Itoa(m.zone) + ":" + strconv.FormatInt(id, 10)
}

func (m *Meter) playerActor(id int64, name, guild string) Actor {
	return Actor{Key: "p:" + name, ID: id, Name: name, Guild: guild, Player: true, Self: name == m.selfName}
}

// Joined 是自己进了一个区:对象 id 全部作废,只认得自己
func (m *Meter) Joined(selfID int64, name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.zone++
	m.ents = map[int64]Actor{}
	m.selfName = name
	if m.restored != "" && name != m.restored {
		// 存下来的是另一个角色的队伍,不作数
		m.party, m.restored = map[string]bool{}, ""
		m.partyVer++
	}
	m.ents[selfID] = m.playerActor(selfID, name, "")
	m.hp = map[int64]float64{}
	m.combat = map[string]bool{}
	m.cur = nil // 换区就算这场打完了
}

// CombatState 是服务端推的战斗状态(事件 277):进战 / 脱战。自己和队友全部脱战时,
// 当前这场立刻结束,再动手就是新的一场——不用等 fightIdle 那 8 秒
// (做法同 StatisticsAnalysis 的 CombatEventTracker.OnCombatStateUpdate)
func (m *Meter) CombatState(id int64, in bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a := m.lookup(id)
	if !m.ours(a) {
		return
	}
	if in {
		m.combat[a.Key] = true
		return
	}
	delete(m.combat, a.Key)
	if len(m.combat) == 0 && m.cur != nil {
		m.closed = true
	}
}

// SawCharacter 是视野里出现了一个玩家。先挨打、后认出名字的,临时身份下的数并过来
func (m *Meter) SawCharacter(id int64, name, guild string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a := m.playerActor(id, name, guild)
	m.ents[id] = a
	old := m.zoneKey(id)
	for _, f := range []*Fight{m.cur, m.overall} {
		if f != nil {
			f.rekey(old, a)
		}
	}
}

// SawMob 是视野里出现了一只怪,index 是 NewMob 的 key1(查名字和分类)
func (m *Meter) SawMob(id int64, index int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a := Actor{Key: m.zoneKey(id), ID: id, Mob: true}
	if d, ok := mobDef(index); ok {
		a.Name, a.MobCat, a.Boss, a.Tier = d.Name, d.Category, d.Boss(), d.Tier
		if a.Name == "" {
			a.Name = d.Unique
		}
	}
	m.ents[id] = a
	for _, f := range []*Fight{m.cur, m.overall} {
		if f != nil && f.Actors[a.Key] != nil {
			f.actor(a)
		}
	}
}

// 队伍:入队时整队名单,之后有人进、有人走,解散清空。自己总算在队里
func (m *Meter) PartySet(names []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.party = map[string]bool{}
	for _, n := range names {
		if n != "" {
			m.party[n] = true
		}
	}
	m.partyVer++
	m.restored = ""
}

// RestoreParty 是程序启动时读回上次存下的队伍名单(self 是当时的角色)。
// 游戏只在入队那一刻发整队名单,切区、小退都不重发(2026-12-12 用户实测:重开程序、进出区域,队友 0 人),
// 不存的话程序一重开就认不出队友了
func (m *Meter) RestoreParty(self string, names []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.party = map[string]bool{}
	for _, n := range names {
		m.party[n] = true
	}
	m.restored = self
}

// PartyState 给存盘用:版本号、当前角色、名单
func (m *Meter) PartyState() (ver int, self string, names []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for n := range m.party {
		names = append(names, n)
	}
	sort.Strings(names)
	return m.partyVer, m.selfName, names
}

// PartyRestored:当前的队伍名单是不是上次存下来的(还没收到过实况的队伍消息)
func (m *Meter) PartyRestored() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.restored != ""
}

func (m *Meter) PartyAdd(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if name != "" && !m.party[name] {
		m.party[name] = true
		m.partyVer++
	}
}

func (m *Meter) PartyRemove(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.party[name] {
		delete(m.party, name)
		m.partyVer++
	}
}

// PartySize 是队友人数(不含自己;入队名单里有自己)
func (m *Meter) PartySize() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := len(m.party)
	if m.party[m.selfName] {
		n--
	}
	return n
}

// ours:是自己或队友。还没认出自己时(没抓到进图),认不出的那些可能就是自己,也算
func (m *Meter) ours(a Actor) bool {
	return a.Self || (a.Player && m.party[a.Name]) || (m.selfName == "" && !a.Player && !a.Mob)
}

func (m *Meter) lookup(id int64) Actor {
	if a, ok := m.ents[id]; ok {
		return a
	}
	return Actor{Key: m.zoneKey(id), ID: id}
}

// Health 记一次血量变化:causer 用 spell 让 target 的血变了 delta(负数是伤害)。
// at 是抓包时刻(回放时是包上的时间);effType / origin 是伤害类型和来源;
// hp 是目标变化后的血量(hpOK = 包里有),用来认过量治疗
func (m *Meter) Health(at time.Time, target, causer int64, spell int, delta float64, effType, origin uint8, hp float64, hpOK bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// 过量治疗:治疗之后血量和上一次看到的一样 = 本来就满血(同 StatisticsAnalysis 的 IsMaxHealthReached)
	last, seen := m.hp[target]
	if hpOK {
		m.hp[target] = hp
	}
	if delta == 0 || causer == 0 {
		return // 没有来源的(掉落伤害、自然回血)不进统计
	}
	if causer == target && delta < 0 {
		return // 自己扣自己的血(技能消耗之类)不算伤害
	}
	overheal := delta > 0 && hpOK && seen && last == hp
	src, dst := m.lookup(causer), m.lookup(target)
	// 怪打怪:和玩家无关,不开战斗。认不出的照样算:程序是游戏中途开的、还没切过区时,
	// 连自己都认不出(2026-12-06 实况:打训练假人,一条都没进统计)
	if src.Mob && dst.Mob {
		return
	}
	m.events++
	if m.overall == nil {
		m.overall = newFight(0, at)
		m.overall.overall = true
	}
	ours := m.ours(src) || m.ours(dst)
	open := m.cur != nil && !m.closed && at.Sub(m.cur.End) <= fightIdle
	targets := []*Fight{m.overall}
	switch {
	case ours && !open:
		m.nextID++
		m.cur = newFight(m.nextID, at)
		m.closed = false
		m.fights = append(m.fights, m.cur)
		if len(m.fights) > maxFights {
			m.fights = m.fights[len(m.fights)-maxFights:]
		}
		targets = append(targets, m.cur)
	case ours:
		if at.After(m.cur.End) {
			m.overall.active += at.Sub(m.cur.End).Seconds()
		}
		targets = append(targets, m.cur)
	case open:
		targets = append(targets, m.cur) // 别人的伤害记进正在打的这场,但不续它的命
	}
	for _, f := range targets {
		if ours && at.After(f.End) {
			f.End = at
		}
		if f.Boss == "" && !f.overall {
			for _, a := range []Actor{dst, src} {
				if a.Boss {
					f.Boss = a.Name
				}
			}
		}
		s, t := f.actor(src), f.actor(dst)
		if delta < 0 {
			v := -delta
			s.Damage += v
			s.DmgHits++
			addSpell(&s.DmgSpells, spell, v)
			addTo(&s.DmgTo, dst.Key, v)
			addTo(&s.DmgType, effType, v)
			addTo(&s.DmgOrigin, origin, v)
			t.Taken += v
			addTo(&t.TakenFrom, src.Key, v)
		} else if overheal {
			s.Overheal += delta
		} else {
			s.Heal += delta
			s.HealHits++
			addSpell(&s.HealSpells, spell, delta)
			addTo(&s.HealTo, dst.Key, delta)
			t.Healed += delta
		}
	}
}

// Reset 清掉所有战斗,认识的人、队伍留着
func (m *Meter) Reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.fights, m.cur, m.overall, m.nextID = nil, nil, nil, 0
}

// SelfKnown:认出自己没有(抓到过进图)
func (m *Meter) SelfKnown() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.selfName != ""
}

// Events 是进了统计的血量变化条数(状态栏用)
func (m *Meter) Events() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.events
}

// ── 给界面的快照 ──

// Part 是一行展开后的一项:一个技能、一个目标或一种伤害类型
type Part struct {
	Name  string  `json:"name"`
	Value float64 `json:"value"`
	Hits  int     `json:"hits,omitempty"`
	Max   float64 `json:"max,omitempty"`
	Pct   float64 `json:"pct"`
}

type Row struct {
	Key     string  `json:"key"`
	Name    string  `json:"name"`
	Guild   string  `json:"guild,omitempty"`
	Player  bool    `json:"player"`
	Mob     bool    `json:"mob"`
	Self    bool    `json:"self"`
	Party   bool    `json:"party"`
	Value   float64 `json:"value"`
	PerSec  float64 `json:"per_sec"`
	Pct     float64 `json:"pct"`
	Hits    int     `json:"hits"`
	Spells  []Part  `json:"spells"`  // 按技能
	Targets []Part  `json:"targets"` // 按目标(承伤:按来源)
	Kinds   []Part  `json:"kinds"`   // 按伤害类型和来源
}

type FightInfo struct {
	ID      int     `json:"id"`
	Label   string  `json:"label"`
	Boss    bool    `json:"boss"`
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

// 列哪些人
const (
	ScopeParty   = "party"   // 自己和队友(默认)
	ScopePlayers = "players" // 所有玩家
	ScopeAll     = "all"     // 连怪也列
)

// 段号:SegCurrent 当前(或刚打完的)那场,SegOverall 全部,SegBoss 最近一场 Boss 战,正数是那场的 id
const (
	SegBoss    = -2
	SegCurrent = -1
	SegOverall = 0
)

// Snapshot 取一段的统计。spellName 把技能编号翻成名字
func (m *Meter) Snapshot(seg int, mode, scope string, spellName func(int) string) (Segment, []FightInfo) {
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
	case seg == SegBoss:
		for i := len(m.fights) - 1; i >= 0 && f == nil; i-- {
			if m.fights[i].Boss != "" {
				f = m.fights[i]
			}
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
	if f.overall {
		out.Label = "全部"
	}
	secs := f.Seconds()
	name := func(key string) string {
		if a := f.Actors[key]; a != nil {
			return displayName(a.Actor)
		}
		return key
	}
	for _, s := range f.Actors {
		party := m.ours(s.Actor) && (s.Self || s.Player)
		switch scope {
		case ScopeAll:
		case ScopePlayers:
			if s.Mob {
				continue
			}
		default:
			// 还没认出自己时,认不出的那些可能就是自己,先列着
			if !party && !(m.selfName == "" && !s.Player && !s.Mob) {
				continue
			}
		}
		var v float64
		var hits int
		var spells map[int]*spellStat
		var targets map[string]float64
		switch mode {
		case ModeHeal:
			v, hits, spells, targets = s.Heal, s.HealHits, s.HealSpells, s.HealTo
		case ModeTaken:
			v, targets = s.Taken, s.TakenFrom
		default:
			v, hits, spells, targets = s.Damage, s.DmgHits, s.DmgSpells, s.DmgTo
		}
		if v <= 0 {
			continue
		}
		r := Row{Key: s.Key, Name: displayName(s.Actor), Guild: s.Guild, Player: s.Player, Mob: s.Mob,
			Self: s.Self, Party: party, Value: v, PerSec: v / secs, Hits: hits,
			Spells: []Part{}, Targets: []Part{}, Kinds: []Part{}}
		for id, sp := range spells {
			r.Spells = append(r.Spells, Part{Name: spellName(id), Value: sp.Amount, Hits: sp.Hits, Max: sp.Max, Pct: sp.Amount / v})
		}
		for k, amt := range targets {
			r.Targets = append(r.Targets, Part{Name: name(k), Value: amt, Pct: amt / v})
		}
		if mode == ModeHeal && s.Overheal > 0 {
			r.Kinds = append(r.Kinds, Part{Name: "过量治疗(不计入)", Value: s.Overheal, Pct: s.Overheal / (v + s.Overheal)})
		}
		if mode == ModeDamage {
			for k, amt := range s.DmgType {
				r.Kinds = append(r.Kinds, Part{Name: effectTypeName[k], Value: amt, Pct: amt / v})
			}
			for k, amt := range s.DmgOrigin {
				r.Kinds = append(r.Kinds, Part{Name: effectOriginName[k], Value: amt, Pct: amt / v})
			}
		}
		for _, ps := range [][]Part{r.Spells, r.Targets} {
			sort.Slice(ps, func(i, j int) bool { return ps[i].Value > ps[j].Value })
		}
		out.Rows = append(out.Rows, r)
		out.Total += v
	}
	sort.Slice(out.Rows, func(i, j int) bool {
		if out.Rows[i].Value != out.Rows[j].Value {
			return out.Rows[i].Value > out.Rows[j].Value
		}
		return out.Rows[i].Key < out.Rows[j].Key
	})
	for i := range out.Rows {
		out.Rows[i].Pct = out.Rows[i].Value / out.Total
	}
	return out, fights
}

func displayName(a Actor) string {
	switch {
	case a.Name != "":
		return a.Name
	case a.Mob:
		return "怪物 #" + strconv.FormatInt(a.ID, 10)
	}
	return "未识别 #" + strconv.FormatInt(a.ID, 10)
}

// info 给一场起名字:打了 Boss 的叫 Boss 名;否则是挨打最多的那个非自己、非队友的对象
func (m *Meter) info(f *Fight) FightInfo {
	fi := FightInfo{ID: f.ID, Start: f.Start.Local().Format("15:04:05"), Seconds: f.Seconds(), Boss: f.Boss != ""}
	target := f.Boss
	if target == "" {
		var top *actorStat
		for _, s := range f.Actors {
			if s.Self || (s.Player && m.party[s.Name]) || s.Taken <= 0 {
				continue
			}
			if top == nil || s.Taken > top.Taken || (s.Taken == top.Taken && s.Key < top.Key) {
				top = s
			}
		}
		target = "?"
		if top != nil {
			target = displayName(top.Actor)
		}
	}
	fi.Label = fi.Start + " · " + target
	return fi
}
