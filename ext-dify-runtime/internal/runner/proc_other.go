//go:build !unix

// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

package runner

import (
	"os/exec"
	"syscall"
)

func configureProcGroup(_ *exec.Cmd) {}

func signalProcessGroup(cmd *exec.Cmd, _ syscall.Signal) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
}
