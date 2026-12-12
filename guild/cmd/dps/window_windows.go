//go:build windows

package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"github.com/jchv/go-webview2"
	"golang.org/x/sys/windows"
)

// 窗口:无系统标题栏的小窗口,标题栏由页面自己画(拖它就是拖窗口),边框能拖着改大小;
// 透明度可调;位置、大小、透明度、置顶记在配置目录,下次照原样打开。
//
// **置顶默认关**。置顶的透明小窗盖在游戏画面上,就是 SBI 公开标准里明确禁止的「在游戏画面上
// 额外显示信息(overlay)」那一类;StatisticsAnalysis 也把「没有游戏内覆盖层」列为它被允许的
// 条件之一。开不开由用户自己在窗口上点(2026-12-07 用户要求两种都做)

type winPrefs struct {
	X, Y, W, H int
	Opacity    int  // 30~100(%)
	Topmost    bool // 置顶
}

const (
	defaultW, defaultH = 460, 360
	minOpacity         = 30
)

var (
	user32                         = windows.NewLazySystemDLL("user32.dll")
	procGetWindowLongPtrW          = user32.NewProc("GetWindowLongPtrW")
	procSetWindowLongPtrW          = user32.NewProc("SetWindowLongPtrW")
	procSetWindowPos               = user32.NewProc("SetWindowPos")
	procSetLayeredWindowAttributes = user32.NewProc("SetLayeredWindowAttributes")
	procReleaseCapture             = user32.NewProc("ReleaseCapture")
	procSendMessageW               = user32.NewProc("SendMessageW")
	procShowWindow                 = user32.NewProc("ShowWindow")
	procGetWindowRect              = user32.NewProc("GetWindowRect")
)

const (
	gwlStyle, gwlExStyle = ^uintptr(15), ^uintptr(19) // -16, -20
	wsCaption, wsThick   = 0x00C00000, 0x00040000
	wsExLayered          = 0x00080000
	lwaAlpha             = 0x2
	swpNoSize, swpNoMove = 0x1, 0x2
	swpNoZOrder          = 0x4
	swpNoActivate        = 0x10
	swpFrameChanged      = 0x20
	hwndTopmost          = ^uintptr(0) // -1
	hwndNoTopmost        = ^uintptr(1) // -2
	wmNCLButtonDown      = 0xA1
	htCaption            = 2
	swMinimize           = 6
)

func prefsPath() string { return filepath.Join(configDir(), "window.json") }

func loadPrefs() winPrefs {
	p := winPrefs{Opacity: 100}
	if b, err := os.ReadFile(prefsPath()); err == nil {
		_ = json.Unmarshal(b, &p)
	}
	p.Opacity = min(100, max(minOpacity, p.Opacity))
	if p.W < 240 || p.H < 160 {
		p.W, p.H = 0, 0
	}
	return p
}

func savePrefs(p winPrefs) {
	if b, err := json.Marshal(p); err == nil {
		_ = os.MkdirAll(configDir(), 0o755)
		_ = os.WriteFile(prefsPath(), b, 0o644)
	}
}

type rect struct{ L, T, R, B int32 }

func windowRect(hwnd uintptr) (rect, bool) {
	var r rect
	ok, _, _ := procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&r)))
	return r, ok != 0 && r.R > r.L && r.B > r.T
}

func setOpacity(hwnd uintptr, pct int) {
	ex, _, _ := procGetWindowLongPtrW.Call(hwnd, gwlExStyle)
	procSetWindowLongPtrW.Call(hwnd, gwlExStyle, ex|wsExLayered)
	procSetLayeredWindowAttributes.Call(hwnd, 0, uintptr(pct*255/100), lwaAlpha)
}

func setTopmost(hwnd uintptr, on bool) {
	after := hwndNoTopmost
	if on {
		after = hwndTopmost
	}
	procSetWindowPos.Call(hwnd, after, 0, 0, 0, 0, swpNoMove|swpNoSize|swpNoActivate)
}

// showWindow 开窗口,阻塞到关掉。返回 false 是开不出窗口(没装 WebView2 运行时),调用方退回浏览器
func showWindow(ctx context.Context, title, url string) bool {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	prefs := loadPrefs()
	w := webview2.NewWithOptions(webview2.WebViewOptions{
		AutoFocus: true,
		DataPath:  filepath.Join(configDir(), "webview"),
		WindowOptions: webview2.WindowOptions{
			Title: title, Width: defaultW, Height: defaultH, Center: prefs.W == 0,
			IconId: iconResourceID,
		},
	})
	if w == nil {
		return false
	}
	defer w.Destroy()
	hwnd := uintptr(w.Window())

	// 去掉系统标题栏,留着可拖边框
	st, _, _ := procGetWindowLongPtrW.Call(hwnd, gwlStyle)
	procSetWindowLongPtrW.Call(hwnd, gwlStyle, (st&^wsCaption)|wsThick)
	if prefs.W > 0 {
		procSetWindowPos.Call(hwnd, 0, uintptr(prefs.X), uintptr(prefs.Y), uintptr(prefs.W), uintptr(prefs.H),
			swpNoZOrder|swpFrameChanged)
	} else {
		procSetWindowPos.Call(hwnd, 0, 0, 0, 0, 0, swpNoMove|swpNoSize|swpNoZOrder|swpFrameChanged)
	}
	setOpacity(hwnd, prefs.Opacity)
	setTopmost(hwnd, prefs.Topmost)

	var mu sync.Mutex
	save := func(change func(*winPrefs)) winPrefs {
		mu.Lock()
		defer mu.Unlock()
		if change != nil {
			change(&prefs)
		}
		if r, ok := windowRect(hwnd); ok {
			prefs.X, prefs.Y, prefs.W, prefs.H = int(r.L), int(r.T), int(r.R-r.L), int(r.B-r.T)
		}
		savePrefs(prefs)
		return prefs
	}

	// 页面调用这几个(webview2 的 Bind:JS 里是返回 Promise 的全局函数)
	_ = w.Bind("winDrag", func() {
		w.Dispatch(func() {
			procReleaseCapture.Call()
			procSendMessageW.Call(hwnd, wmNCLButtonDown, htCaption, 0)
		})
	})
	_ = w.Bind("winMinimize", func() { w.Dispatch(func() { procShowWindow.Call(hwnd, swMinimize) }) })
	_ = w.Bind("winClose", func() {
		save(nil)
		w.Dispatch(w.Terminate)
	})
	_ = w.Bind("winPrefs", func() winPrefs { return save(nil) })
	_ = w.Bind("winSetOpacity", func(pct int) winPrefs {
		pct = min(100, max(minOpacity, pct))
		p := save(func(p *winPrefs) { p.Opacity = pct })
		w.Dispatch(func() { setOpacity(hwnd, pct) })
		return p
	})
	_ = w.Bind("winSetTopmost", func(on bool) winPrefs {
		p := save(func(p *winPrefs) { p.Topmost = on })
		w.Dispatch(func() { setTopmost(hwnd, on) })
		return p
	})

	// 拖动、改大小之后隔几秒记一次位置;用 Alt+F4 关掉的也不丢
	stop := make(chan struct{})
	go func() {
		t := time.NewTicker(3 * time.Second)
		defer t.Stop()
		last := rect{}
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				w.Dispatch(w.Terminate)
				return
			case <-t.C:
				if r, ok := windowRect(hwnd); ok && r != last {
					last = r
					save(nil)
				}
			}
		}
	}()
	w.Navigate(url)
	w.Run()
	close(stop)
	return true
}

// openBrowser 用 rundll32 打开默认浏览器,不闪命令行窗口。参数数组传,不经 shell
func openBrowser(url string) {
	cmd := exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	if cmd.Start() == nil {
		go func() { _ = cmd.Wait() }()
	}
}

// alert 弹系统对话框:-H windowsgui 编的没有控制台,出错得当面说
func alert(title, body string) {
	t, err1 := windows.UTF16PtrFromString(title)
	b, err2 := windows.UTF16PtrFromString(body)
	if err1 != nil || err2 != nil {
		return
	}
	_, _ = windows.MessageBox(0, b, t, windows.MB_OK|windows.MB_ICONEXCLAMATION|windows.MB_SETFOREGROUND)
}

func configDir() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "."
	}
	return filepath.Join(dir, "AlbionDPS")
}

// relaunchElevated:不是管理员时,用 runas 重新启动自己(弹 UAC),成功发起就返回 true,
// 当前这个进程该退出了。已经是管理员、或者用户在 UAC 里点了「否」,返回 false 照常跑。
// 参数原样带上,不经 shell 拼命令
func relaunchElevated() bool {
	if windows.GetCurrentProcessToken().IsElevated() {
		return false
	}
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	args := ""
	for _, a := range os.Args[1:] {
		args += windows.EscapeArg(a) + " "
	}
	verb, _ := windows.UTF16PtrFromString("runas")
	file, _ := windows.UTF16PtrFromString(exe)
	params, _ := windows.UTF16PtrFromString(args)
	dir, _ := windows.UTF16PtrFromString(filepath.Dir(exe))
	return windows.ShellExecute(0, verb, file, params, dir, windows.SW_SHOWNORMAL) == nil
}
