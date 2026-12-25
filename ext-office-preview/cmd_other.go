//go:build !unix

package main

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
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

func runCommandWithGroupKill(ctx context.Context, bin string, args []string, env []string, workDir string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = workDir
	cmd.Env = env
	cmd.Stdin = nil
	outBuf := &limitedBuffer{max: maxCapturedCmdOutput}
	cmd.Stdout = outBuf
	cmd.Stderr = outBuf

	err := cmd.Run()
	if err != nil && ctx.Err() != nil {
		return outBuf.String(), fmt.Errorf("command %s terminated: %w", bin, ctx.Err())
	}
	return outBuf.String(), err
}
