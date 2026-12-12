package main

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"time"
	"unicode/utf8"
)

// 队伍名单存盘。游戏只在入队那一刻发整队名单,程序重开后切区、小退都拿不到,
// 所以名单一变就存到 <配置目录>/party.json,启动时读回来。
//
// 读回来的名单可能已经过时(程序关着的时候有人进出队),所以:
//   - 只认 partyMaxAge 以内存的
//   - 进图时发现换了角色,作废(见 Meter.Joined)
//   - 界面上标「上次记下的」,收到实况的入队名单就整个换掉
const (
	partyFile    = "party.json"
	partyMaxAge  = 12 * time.Hour
	partyMaxSize = 64 // 名单人数上限(游戏一队最多 20 人,留余量);文件被改坏了也不至于读进一大堆
	nameMaxLen   = 64 // 角色名字节数上限
)

type savedParty struct {
	Saved time.Time `json:"saved"`
	Self  string    `json:"self"`
	Names []string  `json:"names"`
}

// saveParty 名单版本变了就存一次,返回存过的版本。没认出自己时不存(不知道是谁的队伍)
func saveParty(m *Meter, dir string, last int, now time.Time) int {
	ver, self, names := m.PartyState()
	if ver == last || self == "" {
		return last
	}
	b, err := json.Marshal(savedParty{Saved: now, Self: self, Names: names})
	if err != nil {
		return last
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return last
	}
	// 先写临时文件再改名,存到一半退出不会留下半个文件
	path := filepath.Join(dir, partyFile)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		slog.Warn("存队伍名单失败", "err", err)
		return last
	}
	if err := os.Rename(tmp, path); err != nil {
		slog.Warn("存队伍名单失败", "err", err)
		return last
	}
	slog.Info("队伍名单已存", "self", self, "members", len(names))
	return ver
}

// loadParty 启动时读回上次的名单。文件不在、坏了、过期了都当没有
func loadParty(m *Meter, dir string, now time.Time) {
	b, err := os.ReadFile(filepath.Join(dir, partyFile))
	if err != nil {
		return
	}
	var p savedParty
	if err := json.Unmarshal(b, &p); err != nil {
		slog.Warn("队伍名单文件坏了,不用", "err", err)
		return
	}
	age := now.Sub(p.Saved)
	if age < 0 || age > partyMaxAge || !validName(p.Self) || len(p.Names) == 0 || len(p.Names) > partyMaxSize {
		slog.Info("上次的队伍名单不用", "saved", p.Saved, "members", len(p.Names))
		return
	}
	for _, n := range p.Names {
		if !validName(n) {
			slog.Warn("队伍名单里有不像角色名的,不用")
			return
		}
	}
	m.RestoreParty(p.Self, p.Names)
	slog.Info("读回上次的队伍名单", "self", p.Self, "members", len(p.Names), "saved", p.Saved)
}

func validName(s string) bool {
	return s != "" && len(s) <= nameMaxLen && utf8.ValidString(s)
}
