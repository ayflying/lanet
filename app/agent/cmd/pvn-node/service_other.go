//go:build !windows

package main

import (
	"context"
	"errors"
)

func handleWindowsServiceCommand() (bool, error) { return false, nil }

func runAsSystemService(func(context.Context)) (bool, error) { return false, nil }

func isServiceProcess() bool { return false }

func restartWindowsService() error { return errors.New("当前平台不是 Windows 服务") }
