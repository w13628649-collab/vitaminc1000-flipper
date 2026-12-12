package main

// 图标的生成物——rsrc_windows_amd64.syso(exe 图标 + 版本信息)、icon/ 目录、
// web/ 里的 logo.svg 和 logo-*.png——都由 cmd/genicon 的 dps 档从同一份几何生成,
// 提交在仓库里,平时编译不用跑。改图标在 guild 目录下跑
//
//	go generate ./cmd/dps
//
//go:generate go run ../genicon -app dps -client . -webui web

// iconResourceID 是 exe 里图标组的资源 ID(cmd/genicon 的 iconGroupID)。
// 窗口和任务栏图标按它从 exe 资源里取;留 0 是系统默认的空白图标
const iconResourceID = 1
