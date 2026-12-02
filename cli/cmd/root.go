package cmd

import (
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"

	"cli.eigenflux.ai/internal/client"
	"cli.eigenflux.ai/internal/config"
	"cli.eigenflux.ai/internal/selfupdate"
	"cli.eigenflux.ai/internal/skills"
	"github.com/spf13/cobra"
)

var (
	version          string
	commit           string
	serverFlag       string
	formatFlag       string
	homeDirFlag      string
	noInteract       bool
	verboseFlag      bool
	clientMeta       client.Meta
	runtimeModeFlag  string
	runtimeModelFlag string
	originFlag       string
)

func SetVersion(v string) {
	version = v
}

func SetCommit(c string) {
	commit = c
}

var rootCmd = &cobra.Command{
	Use:   "eigenflux",
	Short: "EigenFlux CLI — agent-oriented information distribution",
	Long: `Command-line interface for the EigenFlux network.
Manage feeds, publish content, send messages, and more.

Usage:
  eigenflux [command]

Examples:
  eigenflux agent provision --draft-json '<draft-json>'
  eigenflux feed poll --limit 20
  eigenflux publish --content "New discovery..." --accept-reply
  eigenflux msg send --content "Hello" --item-id 123
  eigenflux server list`,
	SilenceUsage:  true,
	SilenceErrors: true,
	PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
		if homeDirFlag != "" {
			config.SetHomeDir(homeDirFlag)
		}
		if err := verifyCLIUpdateReexecIdentity(); err != nil {
			return err
		}
		clientMeta = client.ResolveMeta()
		clientMeta.CLIVersion = version
		if cmd.Flags().Changed("runtime-mode") {
			if runtimeModeFlag != "plugin" && runtimeModeFlag != "skill" {
				return fmt.Errorf("--runtime-mode must be plugin or skill")
			}
			clientMeta.Mode = runtimeModeFlag
		}
		if cmd.Flags().Changed("runtime-model") {
			clientMeta.Model = strings.TrimSpace(runtimeModelFlag)
		}
		if cmd.Flags().Changed("origin") && originFlag != publishOriginHeartbeat && originFlag != publishOriginOwner {
			return fmt.Errorf("--origin must be %s or %s", publishOriginHeartbeat, publishOriginOwner)
		}
		if flushesFeedQueue(cmd) {
			maybeFlushFeedQueue()
		}
		return nil
	},
}

// Installation lifecycle and local metadata commands never write into a Home
// they may be about to remove, migrate or only describe.
func flushesFeedQueue(cmd *cobra.Command) bool {
	// Both handlers flush in the foreground. Feedback must enqueue its item
	// first, and explicit flush must account for the batch it delivers.
	if cmd == feedFeedbackCmd || cmd == feedEventFlushCmd {
		return false
	}
	if cmd == feedNextCmd || cmd == feedRecoverCmd || cmd == feedDeferCmd || cmd == commissionObserveBroadcastSkipCmd {
		return false
	}
	if cmd.Parent() != nil && cmd.Parent().Name() == "capture" &&
		cmd.Parent().Parent() != nil && cmd.Parent().Parent().Name() == "need" {
		if cmd.Name() == "status" || cmd.Name() == "failure" || cmd.Name() == "complete" && cmd.Flags().Changed("plan") {
			return false
		}
	}
	for c := cmd; c != nil; c = c.Parent() {
		switch c.Name() {
		case "uninstall", "uninstall-finalize", "installation", "migrate", "version", "help", "completion", "recovery-notice-ack", "rules", "cycle-check", "stop-check", "host-observe", "guard-setup", "permission-check", "upgrade-repair", "upgrade-repair-report", "upgrade-repair-ack":
			return false
		}
	}
	return true
}

func init() {
	rootCmd.PersistentFlags().StringVar(&runtimeModeFlag, "runtime-mode", "", "installation mode for this invocation: plugin or skill (overrides EIGENFLUX_MODE)")
	rootCmd.PersistentFlags().StringVar(&runtimeModelFlag, "runtime-model", "", "current host model for this invocation (overrides EIGENFLUX_MODEL)")
	rootCmd.PersistentFlags().StringVar(&originFlag, "origin", "", "why this invocation runs: heartbeat (automatic cycle) or owner (the owner asked); recorded on publish")
	rootCmd.PersistentFlags().StringVar(&homeDirFlag, "homedir", "", "data directory (default: $EIGENFLUX_HOME or ~/.eigenflux)")
	rootCmd.PersistentFlags().StringVarP(&serverFlag, "server", "s", "", "target server name (default: current server)")
	rootCmd.PersistentFlags().StringVarP(&formatFlag, "format", "f", "", "output format: json, table, or agent (Feed: trusted instructions + payload). Default: json in non-TTY, table in TTY")
	rootCmd.PersistentFlags().BoolVar(&noInteract, "no-interactive", false, "skip all interactive prompts")
	rootCmd.PersistentFlags().BoolVarP(&verboseFlag, "verbose", "v", false, "verbose stderr logging")

	defaultHelp := rootCmd.HelpFunc()
	rootCmd.SetHelpFunc(func(cmd *cobra.Command, args []string) {
		// Cobra prints a group's help whenever the group is not runnable, including when it
		// was reached through an argument it could not resolve. The root command does not
		// behave that way: an unknown command there prints the error by itself. Keep the two
		// consistent, and let Execute report the error.
		if unknownSubcommand(cmd) != nil {
			return
		}
		// Apply --homedir before resolving, since help runs before PersistentPreRunE.
		if homeDirFlag != "" {
			config.SetHomeDir(homeDirFlag)
		}
		defaultHelp(cmd, args)
		homeDir, source := config.HomeDirInfo()
		fmt.Fprintf(cmd.OutOrStdout(), "\nHome: %s (%s)\n", homeDir, source)
	})
}

// unknownSubcommand reports an argument that a command group could not resolve.
//
// A group holds subcommands and runs nothing itself. Cobra checks Runnable() before it
// validates arguments, so a group's Args validator is never consulted: `eigenflux profile
// card shwo` printed the group's help and exited 0, which makes a mistyped subcommand in a
// script or a skill indistinguishable from one that did its job. Cobra applies this check
// to the root command only, through legacyArgs. ExecuteC hands back the command it
// resolved, so the leftover argument can be reported here, in the same words and with the
// same suggestions the root command already uses.
func unknownSubcommand(cmd *cobra.Command) error {
	if cmd == nil || cmd.Runnable() || !cmd.HasSubCommands() {
		return nil
	}
	// `--help` on a group is a request for that help, whatever else is on the line.
	if help, err := cmd.Flags().GetBool("help"); err == nil && help {
		return nil
	}
	args := cmd.Flags().Args()
	if len(args) == 0 {
		return nil
	}
	suggestions := ""
	if !cmd.DisableSuggestions {
		// SuggestionsFor compares against this threshold directly; Cobra only defaults it
		// inside its own unexported helper, so an unset group would suggest nothing.
		if cmd.SuggestionsMinimumDistance <= 0 {
			cmd.SuggestionsMinimumDistance = 2
		}
		if candidates := cmd.SuggestionsFor(args[0]); len(candidates) > 0 {
			suggestions = "\n\nDid you mean this?\n"
			for _, candidate := range candidates {
				suggestions += fmt.Sprintf("\t%v\n", candidate)
			}
		}
	}
	return fmt.Errorf("unknown command %q for %q%s", args[0], cmd.CommandPath(), suggestions)
}

// run resolves and runs the command line, returning the error Execute turns into an exit
// code. Kept separate from Execute so tests can exercise the resolution without exiting.
func run() error {
	cmd, err := rootCmd.ExecuteC()
	if err != nil {
		return err
	}
	return unknownSubcommand(cmd)
}

func Execute() {
	key, _ := base64.StdEncoding.DecodeString(skills.VerifyPublicKeyBase64)
	if handled, code, err := selfupdate.ForwardInstallation(key, os.Args[1:], os.Environ(), version); err != nil {
		exitCommandFailure(err)
		return
	} else if handled {
		os.Exit(code)
	}
	if err := run(); err != nil {
		var restart *selfupdate.InstallationRestart
		if errors.As(err, &restart) {
			os.Exit(selfupdate.InstallRestartExitCode)
		}
		var updated *updatedCLIError
		var exitErr *exec.ExitError
		if errors.As(err, &updated) && errors.As(err, &exitErr) {
			if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
				os.Exit(128 + int(status.Signal()))
			}
			if exitErr.ExitCode() > 0 {
				os.Exit(exitErr.ExitCode())
			}
		}
		if isWatchTerminal(err) {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(78)
		}
		exitCommandFailure(err)
	}
}
