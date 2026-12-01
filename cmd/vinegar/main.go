package main

import (
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"

	"github.com/pojntfx/go-gettext/pkg/i18n"
	"github.com/vinegarhq/vinegar/internal/config"
	"github.com/vinegarhq/vinegar/internal/dirs"
	"github.com/vinegarhq/vinegar/internal/sysinfo"
)

var LocaleDir = "/usr/share/locale"

func main() {
	debug.SetPanicOnFault(true)

	// Bypass GTK application logic to execute a Wine command outside of
	// the context dedicated for Adwaita/GLib using an internal command
	// reserved for developers as no GApplication calls will be required.
	if len(os.Args) >= 2 && os.Args[1] == "exec" {
		if len(os.Args) == 2 { // Require 'exec <prog>' syntax
			os.Exit(22)
		}
		code, err := runWineCmd(os.Args[2:]...)
		if err != nil && code < 0 { // Application error
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
		}
		os.Exit(code)
	}

	if slices.ContainsFunc(sysinfo.Cards, func(c sysinfo.Card) bool {
		return strings.HasPrefix(c.Driver, "nvidia") &&
			os.Getenv("WAYLAND_DISPLAY") != "" // GDK will prefer wayland
	}) {
		// Causes GTK panic with: "No provider of eglGetCurrentContext found.""
		os.Setenv("GSK_RENDERER", "cairo")
	}
	// VK_SUBOPTIMAL_KHR
	os.Setenv("GDK_DISABLE", "vulkan")

	if err := i18n.InitI18n("vinegar", LocaleDir, slog.Default()); err != nil {
		slog.Error("Failed to set locale", "err", err)
	}

	if code := newApp().Run(int32(len(os.Args)), os.Args); code > 0 {
		os.Exit(int(code))
	}
}

func runWineCmd(args ...string) (int, error) {
	cfg, err := config.Load()
	if err != nil {
		return -2, err
	}

	pfx := cfg.Prefix()
	pfx.Stdout = os.Stdout
	pfx.Stderr = os.Stderr

	cmd := pfx.Wine(args[0], args[1:]...)
	cmd.Stdin = os.Stdin
	cmd.Dir = dirs.Versions

	// Require the Wineprefix to be setup properly via the normal
	// app context.
	if !pfx.Exists() {
		return -61, os.ErrNotExist
	} else if cmd.Err != nil {
		return -65, cmd.Err
	}

	// Set the working directory in a currently installed deployment
	// by default and fallback to the versions directory otherwise
	if m, err := filepath.Glob(dirs.Versions + `/version-*`); err == nil && len(m) > 0 {
		cmd.Dir = m[0]
	}

	err = cmd.Run()
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode(), err
	}
	if err != nil { // ExitError assertion failed
		return -88, err
	}
	return 0, err
}
