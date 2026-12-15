package gitconfigs

import (
	"bytes"
	"context"
	"fmt"
	"github.com/caedis/gtnh-daily-updater/internal/logging"
	"os/exec"
)

// IsGitAvailable reports whether git is available on PATH.
func IsGitAvailable() bool {
	_, err := exec.LookPath("git")
	return err == nil
}

// gitCommand builds a git command for dir. core.longpaths lets git on Windows
// create the pack's quest files, whose paths exceed MAX_PATH; other systems
// ignore it.
func gitCommand(ctx context.Context, dir string, args []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.longpaths=true"}, args...)...)
	cmd.Dir = dir
	return cmd
}

// runGit runs a git command in the given working directory.
func runGit(ctx context.Context, dir string, args ...string) error {
	logging.Debugf("git %v (dir=%s)\n", args, dir)
	cmd := gitCommand(ctx, dir, args)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		logging.Debugf("git %v failed: %v\n%s", args, err, out.String())
		return fmt.Errorf("git %v: %w\n%s", args, err, out.String())
	}
	return nil
}

// runGitOutput runs a git command and returns its combined stdout+stderr.
func runGitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	logging.Debugf("git %v (dir=%s)\n", args, dir)
	cmd := gitCommand(ctx, dir, args)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		logging.Debugf("git %v failed: %v\n%s", args, err, out.String())
		return "", fmt.Errorf("git %v: %w\n%s", args, err, out.String())
	}
	return out.String(), nil
}

// logStagedDiff logs a stat summary of staged changes to the debug log.
func logStagedDiff(ctx context.Context, dir string) {
	stat, err := runGitOutput(ctx, dir, "diff", "--cached", "--stat")
	if err != nil || stat == "" {
		return
	}
	logging.Infof("staged diff:\n%s", stat)
}
