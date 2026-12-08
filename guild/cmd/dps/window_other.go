//go:build !windows

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
)

func showWindow(context.Context, string, string) bool { return false }

func openBrowser(url string) { fmt.Fprintln(os.Stderr, "界面:", url) }

func alert(title, body string) { fmt.Fprintln(os.Stderr, title+": "+body) }

func configDir() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "."
	}
	return filepath.Join(dir, "AlbionDPS")
}

func relaunchElevated() bool { return false }
