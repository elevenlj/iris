package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const codexNPMPackage = "@openai/codex"

func codexNPMPackageDir(executable string) string {
	resolved, err := filepath.EvalSymlinks(executable)
	if err != nil {
		return ""
	}
	suffix := filepath.FromSlash("/lib/node_modules/" + codexNPMPackage + "/bin/codex.js")
	if !strings.HasSuffix(resolved, suffix) {
		return ""
	}
	return filepath.Dir(filepath.Dir(resolved))
}

func codexVersionLine(output string) string {
	for line := range strings.SplitSeq(output, "\n") {
		if line = strings.TrimSpace(line); strings.HasPrefix(line, "codex-cli ") {
			return line
		}
	}
	return ""
}

func updateCodexNPMPackage(ctx context.Context, runner agentUpgradeRunner, executable, packageDir, before string) (string, error) {
	npm, err := runner.LookPath("npm")
	if err != nil {
		return "", err
	}
	version, err := runner.Run(ctx, npm, "view", codexNPMPackage+"@latest", "version", "--prefer-online", "--loglevel=error")
	if err != nil {
		return version, err
	}
	want := "codex-cli " + version
	if codexVersionLine(before) == want {
		return "already up to date", nil
	}

	stage, err := os.MkdirTemp(filepath.Dir(packageDir), ".iris-codex-update-")
	if err != nil {
		return "", err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(stage)
		}
	}()
	output, err := runner.Run(ctx, npm, "install", "--global", "--prefix", stage, "--no-audit", "--no-fund", "--include=optional", codexNPMPackage+"@"+version)
	if err != nil {
		return output, err
	}
	if strings.Contains(output, "TAR_ENTRY_ERROR") || strings.Contains(output, "ENOSPC") {
		return output, errors.New("npm reported an incomplete Codex install")
	}
	stagedExecutable := filepath.Join(stage, "bin", "codex")
	got, err := runner.Run(ctx, stagedExecutable, "--version")
	if err != nil || codexVersionLine(got) != want {
		return output, errors.Join(fmt.Errorf("staged Codex reported %q, want %q", got, want), err)
	}
	current, _ := runner.Run(ctx, executable, "--version")
	if codexVersionLine(current) != codexVersionLine(before) {
		if codexVersionLine(current) == want {
			return "already updated", nil
		}
		return output, errors.New("installed Codex changed while the update was being prepared")
	}
	if err := ctx.Err(); err != nil {
		return output, err
	}
	// Keep the existing npm launcher and exchange the packages without a missing-path window.
	stagedPackage := filepath.Join(stage, "lib", "node_modules", codexNPMPackage)
	if err := swapCodexPackages(packageDir, stagedPackage); err != nil {
		return output, err
	}
	got, err = runner.Run(ctx, executable, "--version")
	if err == nil && codexVersionLine(got) == want {
		return output, nil
	}
	verifyErr := errors.Join(fmt.Errorf("installed Codex reported %q, want %q", got, want), err)
	if rollbackErr := swapCodexPackages(packageDir, stagedPackage); rollbackErr != nil {
		cleanup = false
		return output, errors.Join(verifyErr, fmt.Errorf("could not restore Codex from %s: %w", stagedPackage, rollbackErr))
	}
	return output, verifyErr
}
