//go:build integration

package main

import (
	"context"
	"os/exec"
	"strings"
	"testing"
)

func clippedLiveGit(t *testing.T, ctx context.Context, directory string, arguments ...string) string {
	t.Helper()
	command := exec.CommandContext(ctx, "git", arguments...)
	command.Dir = directory
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("Git failed during fixture %s: %.512s", arguments[0], output)
	}
	return strings.TrimSpace(string(output))
}
