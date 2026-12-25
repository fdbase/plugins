package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestDeprecationShim(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run([]string{"--version"}, &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "deprecated") {
		t.Fatalf("expected --version exit 0 with deprecated notice, got code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := run(nil, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "channel-slack") {
		t.Fatalf("expected default exit 2 with standalone channel instructions, got code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
}
