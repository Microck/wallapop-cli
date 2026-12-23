package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

const sharedServiceNote = "Every program of yours that uses Galleton shares this one service, so removing it stops background renewal for all of them."

func (a *App) authServiceCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "service", Short: "Keep saved sessions renewed in the background", Long: "Keep saved sessions renewed in the background. It starts when you log in to your computer.\n\n" + sharedServiceNote}
	cmd.AddCommand(
		&cobra.Command{Use: "enable", Short: "Start background renewal, now and at every OS login", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			if err := a.galletonService(cmd.Context(), "install"); err != nil {
				return err
			}
			return a.Printer.Print(map[string]bool{"startup_enabled": true})
		}},
		&cobra.Command{Use: "disable", Short: "Stop background renewal for every program that uses Galleton", Long: "Stop background renewal. Saved sessions stay.\n\n" + sharedServiceNote, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			if err := a.removeOldService(cmd.Context()); err != nil {
				return err
			}
			// Without its program there is no shared service.
			program, err := galletonProgram()
			if err != nil {
				return err
			}
			if _, err := os.Stat(program); !errors.Is(err, fs.ErrNotExist) {
				if err := a.galletonService(cmd.Context(), "remove"); err != nil {
					return err
				}
				fmt.Fprintln(a.Stderr, "wallapop: background renewal is off for every program that uses Galleton; saved sessions stay")
			}
			return a.Printer.Print(map[string]bool{"startup_enabled": false})
		}},
		&cobra.Command{Use: "status", Short: "Show background renewal, its proxy and any pause", Args: cobra.NoArgs, RunE: a.authServiceStatus},
	)
	return cmd
}

type serviceStatus struct {
	StartupInstalled bool       `json:"startup_installed"`
	StateDir         string     `json:"state_dir,omitempty"`
	Proxied          bool       `json:"proxied"`
	PausedUntil      *time.Time `json:"paused_until,omitempty"`
}

func (a *App) authServiceStatus(cmd *cobra.Command, _ []string) error {
	var st serviceStatus
	if !a.hasGalleton() {
		return a.Printer.Print(st)
	}
	c, err := a.galletonClient(cmd.Context())
	if err != nil {
		return managedError(cmd.Context(), err)
	}
	providers, err := c.Providers(cmd.Context())
	if err != nil {
		return managedError(cmd.Context(), err)
	}
	for _, p := range providers {
		if p.Name == providerName {
			st.Proxied, st.PausedUntil = p.Proxied, p.PausedUntil
		}
	}
	st.StartupInstalled = renewalInstalled()
	st.StateDir, _ = galletonDir()
	return a.Printer.Print(st)
}

// galletonService runs `galleton service install` or `remove`. Removing works on
// the installed program alone, so it also turns off a Galleton that cannot start.
func (a *App) galletonService(ctx context.Context, action string) error {
	if action == "install" {
		if _, err := a.galletonClient(ctx); err != nil {
			return managedError(ctx, err)
		}
	}
	cmd, err := serviceCommand(ctx, action)
	if err != nil {
		return err
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		err = errors.Join(err, errors.New(strings.TrimSpace(string(out))))
		if action == "install" {
			// Galleton removes a service it could not register, also one that worked before.
			err = fmt.Errorf("background renewal is off until `wallapop auth service enable` succeeds: %w", err)
		}
		return err
	}
	return nil
}

// renewalInstalled reports whether the service runs the CLI's Galleton. It
// needs no running daemon and is false when Galleton is not installed.
func renewalInstalled() bool {
	cmd, err := serviceCommand(context.Background(), "status")
	if err != nil {
		return false
	}
	out, err := cmd.Output()
	var st struct{ Installed bool }
	return err == nil && json.Unmarshal(out, &st) == nil && st.Installed
}

func serviceCommand(ctx context.Context, action string) (*exec.Cmd, error) {
	program, err := galletonProgram()
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(filepath.Dir(program))
	return exec.CommandContext(ctx, program, "service", action, "--dir", dir), nil
}

// galletonProgram is where client.Open puts Galleton: bin in its state directory.
func galletonProgram() (string, error) {
	dir, err := galletonDir()
	if err != nil {
		return "", err
	}
	program := filepath.Join(dir, "bin", "galleton")
	if runtime.GOOS == "windows" {
		program += ".exe"
	}
	return program, nil
}
