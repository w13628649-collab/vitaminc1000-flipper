//go:build windows

package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	"github.com/jchv/go-webview2"
	"golang.org/x/sys/windows"
)

// showWindow 开一个普通的小窗口指向本地界面,阻塞到关掉它。返回 false 是开不出窗口
// (没装 WebView2 运行时),调用方退回浏览器。
//
// **不置顶、不叠在游戏画面上**:SBI 对第三方软件的公开标准里,在游戏画面上额外显示信息
// (overlay)是明确禁止的一类。窗口放在副屏或游戏旁边看
func showWindow(ctx context.Context, title, url string) bool {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	w := webview2.NewWithOptions(webview2.WebViewOptions{
		AutoFocus: true,
		DataPath:  filepath.Join(configDir(), "webview"),
		WindowOptions: webview2.WindowOptions{
			Title: title, Width: 520, Height: 420, Center: true,
		},
	})
	if w == nil {
		return false
	}
	defer w.Destroy()
	go func() {
		<-ctx.Done()
		w.Dispatch(w.Terminate)
	}()
	w.Navigate(url)
	w.Run()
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
