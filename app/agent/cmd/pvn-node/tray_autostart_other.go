//go:build !windows

package main

import "context"

// 非 Windows 平台的托盘与「登录时拉起托盘」均为空实现：Linux 用 systemd、
// 容器用 restart 策略，都没有「服务跑在 Session 0、托盘在用户会话」这层
// 隔离问题，也不需要计划任务。保持与 Windows 版一致的签名，调用方无需
// 按平台分支。

// runTrayCompanion 非 Windows 平台不进入托盘伴侣模式。
func runTrayCompanion() (bool, error) { return false, nil }

// ensureTrayAutostartFromService 非 Windows 平台无操作（无 Session 0 隔离问题）。
func ensureTrayAutostartFromService(ctx context.Context) {}
