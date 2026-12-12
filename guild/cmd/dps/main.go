// albion-dps 是 Albion Online 的伤害统计(类似魔兽世界的 Details / Recount),独立程序,
// 和公会客户端互不相干。被动抓包读游戏服务端广播的血量变化,按战斗分段统计每个人的
// 伤害、治疗、承伤和技能拆分。
//
//	albion-dps                     抓包 + 窗口
//	albion-dps -browser            用默认浏览器看,不开窗口
//	albion-dps -replay x.pcap      回放录包,在终端打一张表(Linux 上也能跑,验证解码用)
//	albion-dps -replay x.pcap -show  回放录包,在窗口里看
//	albion-dps -dump-gamedata f.gz 从游戏目录生成内嵌的技能 / 怪物表
//
// 开了代理也能抓,办法见 live_pcap.go / gameproc_windows.go;实在抓不到时界面上会说该怎么改。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"albion-guild/internal/capture"
	"albion-guild/internal/pcapdriver"
)

const appTitle = "Albion 伤害统计"

func main() {
	replay := flag.String("replay", "", "回放这个 .pcap,打印统计后退出")
	browser := flag.Bool("browser", false, "用默认浏览器看,不开窗口")
	gameDir := flag.String("game-dir", "", "游戏安装目录(放 Albion-Online.exe 那层);默认从启动器进程找")
	dumpData := flag.String("dump-gamedata", "", "从游戏目录读技能 / 怪物表,写到这个文件后退出")
	show := flag.Bool("show", false, "和 -replay 一起用:回放完在窗口里看,不打表")
	noElevate := flag.Bool("no-elevate", false, "不申请管理员权限(原始套接字那一路就开不了)")
	flag.Parse()

	// 实时抓包时申请管理员:原始套接字那一路要它,开着 GearUP 之类的加速器时只有这一路抓得到。
	// 2026-12-08 用户直接双击打开,没提权,切区也一个包都没有。点了「否」就照常以普通权限跑
	if *replay == "" && *dumpData == "" && !*noElevate && relaunchElevated() {
		return
	}

	gd.loadEmbedded()
	if *dumpData != "" {
		os.Exit(runDumpGameData(*gameDir, *dumpData))
	}
	if *replay != "" && !*show {
		os.Exit(runReplay(*replay, *gameDir, os.Stdout))
	}

	setupLog()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	e := newEngine()
	ch := make(chan rawPacket, 4096)
	e.live = newLiveCapture(ch)
	if *gameDir != "" {
		go loadGameDataFrom(*gameDir)
	}
	if *replay != "" {
		// 回放进同一个 Meter,只看不抓
		h := capture.Handler{OnResponse: e.dec.onResponse, OnEvent: e.dec.onEvent}
		if _, err := capture.ReadFile(ctx, *replay, 0, h, func(t time.Time) { e.dec.now = t }); err != nil {
			alert(appTitle, "回放失败: "+err.Error())
			os.Exit(1)
		}
	} else {
		e.npcap = pcapdriver.Check()
		loadParty(e.meter, configDir(), time.Now())
		go e.consume(ctx, ch)
		go e.watchProcesses(ctx)
		go e.live.run(ctx)
	}

	uiURL, err := e.serveUI(ctx)
	if err != nil {
		alert(appTitle, "界面起不来: "+err.Error())
		os.Exit(1)
	}
	slog.Info("已启动", "ui", uiURL)
	if *browser || !showWindow(ctx, appTitle, uiURL) {
		openBrowser(uiURL)
		<-ctx.Done()
	}
}

func setupLog() {
	dir := configDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	path := filepath.Join(dir, "dps.log")
	if st, err := os.Stat(path); err == nil && st.Size() > 2<<20 {
		_ = os.Remove(path)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	// 文件写在前面:双击打开的窗口程序没有控制台,写 Stderr 会失败,而 MultiWriter 碰到第一个
	// 失败就不往后写了——以前 Stderr 在前,实际运行时日志一条都没写进文件(2026-12-12 发现)
	slog.SetDefault(slog.New(slog.NewTextHandler(io.MultiWriter(f, os.Stderr), nil)))
}

func runDumpGameData(dir, out string) int {
	if dir == "" {
		dir = scanProcesses().gameDir
	}
	if dir == "" {
		fmt.Fprintln(os.Stderr, "找不到游戏目录,用 -game-dir 指定")
		return 1
	}
	d, err := loadGameData(dir)
	if err == nil {
		err = dumpGameData(d, out)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("技能 %d、怪物 %d → %s\n", len(d.Spells), len(d.Mobs), out)
	return 0
}

// runReplay 把录包喂进统计,打一张表
func runReplay(path, gameDir string, w io.Writer) int {
	if gameDir != "" {
		if d, err := loadGameData(gameDir); err == nil {
			gd.set(d, "游戏目录")
		} else {
			fmt.Fprintln(os.Stderr, "读技能表失败,用内嵌表:", err)
		}
	}
	m := NewMeter()
	d := &decoder{m: m}
	h := capture.Handler{OnResponse: d.onResponse, OnEvent: d.onEvent}
	st, err := capture.ReadFile(context.Background(), path, 0, h, func(t time.Time) { d.now = t })
	if err != nil && !errors.Is(err, io.EOF) {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Fprintf(w, "%s:%d 个包,%s → %s,伤害/治疗事件 %d 条\n", filepath.Base(path), st.Packets,
		st.First.Local().Format("15:04:05"), st.Last.Local().Format("15:04:05"), m.Events())
	_, fights := m.Snapshot(SegOverall, ModeDamage, ScopePlayers, spellName)
	sort.Slice(fights, func(i, j int) bool { return fights[i].ID < fights[j].ID })
	for _, f := range fights {
		printSeg(w, m, f.ID)
	}
	printSeg(w, m, SegOverall)
	return 0
}

func printSeg(w io.Writer, m *Meter, seg int) {
	for _, mode := range []string{ModeDamage, ModeHeal} {
		s, _ := m.Snapshot(seg, mode, ScopePlayers, spellName)
		if len(s.Rows) == 0 {
			continue
		}
		word := map[string]string{ModeDamage: "伤害", ModeHeal: "治疗"}[mode]
		fmt.Fprintf(w, "\n== %s · %s · %.0f 秒 · 合计 %.0f\n", s.Label, word, s.Seconds, s.Total)
		for i, r := range s.Rows {
			name := r.Name
			if r.Self {
				name += "(我)"
			}
			var top []string
			for _, sp := range r.Spells[:min(3, len(r.Spells))] {
				top = append(top, fmt.Sprintf("%s %.0f", sp.Name, sp.Value))
			}
			fmt.Fprintf(w, "%2d. %-18s %8.0f  %6.1f/秒  %5.1f%%  %s\n", i+1, name, r.Value, r.PerSec,
				r.Pct*100, strings.Join(top, " · "))
		}
	}
}
