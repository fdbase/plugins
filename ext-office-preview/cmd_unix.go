//go:build unix

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"syscall"
)

const maxCapturedCmdOutput = 16 * 1024

type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if l.buf.Len() < l.max {
		remain := l.max - l.buf.Len()
		if len(p) > remain {
			_, _ = l.buf.Write(p[:remain])
		} else {
			_, _ = l.buf.Write(p)
		}
	}
	return len(p), nil
}

func (l *limitedBuffer) String() string {
	return l.buf.String()
}

// runCommandWithGroupKill starts the child in its own process group so that
// LibreOffice helper processes (oosplash / soffice.bin) are killed together
// when ctx expires or is canceled.
func runCommandWithGroupKill(ctx context.Context, bin string, args []string, env []string, workDir string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}

	cmd := exec.Command(bin, args...)
	cmd.Dir = workDir
	cmd.Env = env
	cmd.Stdin = nil
	outBuf := &limitedBuffer{max: maxCapturedCmdOutput}
	cmd.Stdout = outBuf
	cmd.Stderr = outBuf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("start %s: %w", bin, err)
	}

	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()

	select {
	case err := <-done:
		return outBuf.String(), err
	case <-ctx.Done():
		if cmd.Process != nil && cmd.Process.Pid > 0 {
			// Negative PID sends SIGKILL to the entire process group.
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Process.Kill()
		}
		<-done
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return outBuf.String(), fmt.Errorf("command %s timed out and process group was killed: %w", bin, ctx.Err())
		}
		return outBuf.String(), fmt.Errorf("command %s canceled and process group was killed: %w", bin, ctx.Err())
	}
}

var _ io.Writer = (*limitedBuffer)(nil)
