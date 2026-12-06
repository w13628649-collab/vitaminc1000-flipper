package main

import (
	"context"
	"embed"
	"encoding/json"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// 界面是编进 exe 的一页 HTML,由本机 HTTP 服务给 WebView2 窗口(或浏览器)。
// 只监听 127.0.0.1,外面一层 guard 挡掉别的网页借浏览器打这个端口(见 guard)

//go:embed web
var webFS embed.FS

func (e *engine) routes() http.Handler {
	mux := http.NewServeMux()
	sub, err := fs.Sub(webFS, "web")
	if err != nil {
		panic(err) // 编译时就嵌进去了,不可能
	}
	mux.Handle("GET /", http.FileServerFS(sub))
	mux.HandleFunc("GET /api/state", e.handleState)
	mux.HandleFunc("POST /api/reset", e.handleReset)
	return guard(mux)
}

type stateResp struct {
	Status  Status      `json:"status"`
	Segment Segment     `json:"segment"`
	Fights  []FightInfo `json:"fights"`
}

func (e *engine) handleState(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	seg := SegCurrent
	if v := q.Get("seg"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < SegBoss || n > 1_000_000 {
			http.Error(w, "seg 不对", http.StatusBadRequest)
			return
		}
		seg = n
	}
	mode := q.Get("mode")
	switch mode {
	case "":
		mode = ModeDamage
	case ModeDamage, ModeHeal, ModeTaken:
	default:
		http.Error(w, "mode 只能是 damage / heal / taken", http.StatusBadRequest)
		return
	}
	scope := q.Get("scope")
	switch scope {
	case "":
		scope = ScopeParty
	case ScopeParty, ScopePlayers, ScopeAll:
	default:
		http.Error(w, "scope 只能是 party / players / all", http.StatusBadRequest)
		return
	}
	segment, fights := e.meter.Snapshot(seg, mode, scope, spellName)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(stateResp{Status: e.status(), Segment: segment, Fights: fights})
}

func (e *engine) handleReset(w http.ResponseWriter, _ *http.Request) {
	e.meter.Reset()
	w.WriteHeader(http.StatusNoContent)
}

// guard 同公会客户端的 clientui.guard:Host 必须是回环地址(挡 DNS rebinding),
// 带 Origin 的必须是自己(挡别的网页跨站读数、跨站点「重置」)
func guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if host != "127.0.0.1" && host != "localhost" && host != "::1" {
			http.Error(w, "只接受本机访问", http.StatusForbidden)
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" {
			u, err := url.Parse(origin)
			if err != nil || u.Host != r.Host {
				http.Error(w, "跨站访问被拒绝", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// serveUI 在回环上挑一个空闲端口起界面服务,返回地址
func (e *engine) serveUI(ctx context.Context) (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	srv := &http.Server{Handler: e.routes(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			slog.Warn("界面服务退出", "err", err)
		}
	}()
	go func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(c)
	}()
	return "http://" + ln.Addr().String() + "/", nil
}
