//go:build !unix

package templateprint

import (
	"context"
	"os/exec"
)

func newConverterCommand(ctx context.Context, executable string, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, executable, args...)
}
