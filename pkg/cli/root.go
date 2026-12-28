// Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES.  All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package cli

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/urfave/cli/v3"

	aicr "aicr.run/pkg/client/v1"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/logging"
	"aicr.run/pkg/netutil"
	"aicr.run/pkg/serializer"
)

const (
	name                   = defaults.AgentName
	versionDefault         = defaults.DevVersion
	functionalCategoryName = "Functional"
	shellCompletionFlag    = "--generate-shell-completion"
)

// defaultAgentImage returns the agent container image reference matching the
// CLI version. Release builds (e.g. "0.8.10") produce "ghcr.io/…:v0.8.10".
// Dev builds ("dev") and snapshot builds ("v0.8.10-next") use ":latest".
//
// The rule lives in pkg/defaults because Client.CollectSnapshot applies the
// same one — the SDK deploys the same Job, and two copies would drift.
func defaultAgentImage() string {
	return defaults.AgentImageForVersion(version)
}

var (
	// overridden during build with ldflags
	version = versionDefault
	commit  = "unknown"
	date    = "unknown"

	// Shared flags are functions (not vars) so each Command gets its own
	// instance. urfave/cli mutates parsed-state on the Flag value, so a
	// shared instance leaks Count and parsed values across successive Run
	// invocations — particularly visible in tests that build multiple
	// command trees.

	outputFlag = func() cli.Flag {
		return &cli.StringFlag{
			Name:     flagOutput,
			Aliases:  []string{"o"},
			Usage:    fmt.Sprintf("output destination: file path, ConfigMap URI (%snamespace/name), or stdout (default)", serializer.ConfigMapURIScheme),
			Category: catOutput,
		}
	}

	formatFlag = func() cli.Flag {
		return formatFlagDefault(serializer.FormatYAML)
	}

	// formatFlagDefault is formatFlag with the default chosen by the caller.
	// A command whose output is a report an operator reads, rather than a
	// document another tool consumes, defaults to table.
	formatFlagDefault = func(def serializer.Format) cli.Flag {
		return withCompletions(&cli.StringFlag{
			Name:     flagFormat,
			Aliases:  []string{"t"},
			Value:    string(def),
			Usage:    fmt.Sprintf("output format (%s)", strings.Join(serializer.SupportedFormats(), ", ")),
			Category: catOutput,
		}, serializer.SupportedFormats)
	}

	kubeconfigFlag = func() cli.Flag {
		return &cli.StringFlag{
			Name:     "kubeconfig",
			Aliases:  []string{"k"},
			Usage:    "Path to kubeconfig file (overrides KUBECONFIG env and default ~/.kube/config)",
			Category: catInput,
		}
	}

	dataFlag = func() cli.Flag {
		return &cli.StringFlag{
			Name: "data",
			Usage: `Path to external data directory to overlay on embedded recipe data.
	The directory must contain registry.yaml (required). Registry components and
	validator catalog entries are merged with embedded (external takes precedence
	by name). All other files (base.yaml, overlays, component values) fully
	replace embedded files or add new ones. Use --external-only to disable all
	embedded catalog merging and fallback.`,
			Category: catInput,
		}
	}

	withFlag = func() cli.Flag {
		return &cli.GenericFlag{
			Name:  "with",
			Value: &wholeValues{},
			Usage: `Compose catalogs by graph union (repeatable). Each value is "nvidia" (the
	built-in catalog) or the path of a catalog directory whose registry.yaml declares
	metadata.name. The result does not depend on the order given. Two catalogs that
	define the same component, validator, overlay, mixin or file fail with an error
	naming both. Repeat the flag to add a catalog (--with nvidia --with ./partner); each
	value is taken whole, commas included. With no --with and no spec.recipe.catalogs
	the built-in catalog is used. --data still layers one override directory over the
	composition, last wins. Not compatible with --external-only, and not with --attest
	when a value is a directory or --data is also given.`,
			Category: catInput,
		}
	}

	externalOnlyFlag = func() cli.Flag {
		return &cli.BoolFlag{
			Name:     "external-only",
			Usage:    "Use only the external catalog, without embedded merging or fallback (requires --data)",
			Category: catInput,
		}
	}

	// configFlag is a function (not a var) to avoid sharing a single flag
	// instance across commands and successive test runs, which causes
	// urfave/cli internal state (Count, parsed value) to leak between Runs.
	// Mirrors the pattern used by formatFlag.
	configFlag = func() cli.Flag {
		return &cli.StringFlag{
			Name: "config",
			Usage: `Path or HTTP(S) URL to an AICRConfig file (YAML or JSON) populating
	defaults for this command. Individual CLI flags always override config file
	values. See docs/user/cli-reference.md for the file schema.`,
			Category: catInput,
		}
	}
)

// newRootCmd builds the root CLI command tree.
func newRootCmd() *cli.Command {
	cmd := &cli.Command{
		Name:                  name,
		Usage:                 "AICR CLI",
		Version:               fmt.Sprintf("%s (commit: %s, date: %s)", version, commit, date),
		EnableShellCompletion: true,
		HideHelpCommand:       true,
		ConfigureShellCompletionCommand: func(cmd *cli.Command) {
			cmd.Hidden = false
			cmd.Category = "Utilities"
			cmd.Usage = "Output shell completion script for a given shell."
		},
		Metadata: map[string]any{
			"git-commit": commit,
			"build-date": date,
		},
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:    "debug",
				Usage:   "enable debug logging",
				Sources: cli.EnvVars("AICR_DEBUG"),
			},
			&cli.BoolFlag{
				Name:    "log-json",
				Usage:   "enable structured logging",
				Sources: cli.EnvVars("AICR_LOG_JSON"),
			},
		},
		Before: func(ctx context.Context, c *cli.Command) (context.Context, error) {
			isDebug := c.Bool("debug")
			logLevel := "info"
			if isDebug {
				logLevel = "debug"
			}

			// Configure logger based on flags. Precedence: log-json > debug >
			// default CLI logger. When both --log-json and --debug are set,
			// log-json wins (machine-readable output is the explicit ask) but
			// the debug log level is still applied via the shared logLevel.
			switch {
			case c.Bool("log-json"):
				logging.SetDefaultStructuredLoggerWithLevel(name, version, logLevel)
			case isDebug:
				// In debug mode, use text logger with full metadata
				logging.SetDefaultLoggerWithLevel(name, version, logLevel)
			default:
				// Default mode: use CLI logger for clean, user-friendly output
				logging.SetDefaultCLILogger(logLevel)
			}

			slog.Debug("starting",
				"name", name,
				"version", version,
				"commit", commit,
				"date", date,
				"logLevel", logLevel)
			return ctx, nil
		},
		Commands: []*cli.Command{
			snapshotCmd(),
			recipeCmd(),
			queryCmd(),
			bundleCmd(),
			bundleVerifyCmd(),
			validateCmd(),
			sweepCmd(),
			evidenceCmd(),
			diffCmd(),
			upgradeCheckCmd(),
			mirrorCmd(),
			assessCmd(),
			trustCmd(),
			skillCmd(),
		},
		ShellComplete:  completeWithAllFlags,
		ExitErrHandler: handleExitError,
	}
	setShellComplete(cmd)
	return cmd
}

// cliExitType is the dynamic type of every error cli.Exit returns.
var cliExitType = reflect.TypeOf(cli.Exit("", 0))

// handleExitError lets the library exit on an error cli.Exit returned, such as
// an unknown help topic, and leaves every other error to Execute.
// The library's default handler exits with the status of any ExitCoder in the
// error chain, so a failed helm or git would set aicr's exit code.
func handleExitError(_ context.Context, _ *cli.Command, err error) {
	if reflect.TypeOf(err) == cliExitType {
		cli.HandleExitCoder(err)
	}
}

// setShellComplete recursively assigns completeWithAllFlags to all subcommands
// so that urfave/cli's setupDefaults does not replace it with
// DefaultCompleteWithFlags (which only shows the primary flag name, not aliases).
func setShellComplete(cmd *cli.Command) {
	for _, sub := range cmd.Commands {
		sub.ShellComplete = completeWithAllFlags
		setShellComplete(sub)
	}
}

// completeWithAllFlags replaces urfave/cli's DefaultCompleteWithFlags to include
// all flag names (primary + aliases) in shell completion output. This ensures
// aliases like --gpu (for --accelerator) appear in TAB completions.
//
// Unlike DefaultCompleteWithFlags which reads cmd.Args() (parsed positional
// args), this function reads os.Args directly to determine what the user was
// typing. This is necessary because partial flags like "--form" cause
// urfave/cli's flag parser to error, and the partial flag never appears in
// cmd.Args().
func completeWithAllFlags(_ context.Context, cmd *cli.Command) {
	lastArg := completionLastArg()
	writer := cmd.Root().Writer

	if strings.HasPrefix(lastArg, "-") {
		// Flag value completion: when lastArg exactly matches a completable
		// flag name (e.g. "--intent"), emit valid values. This handles the
		// zsh/fish case where "aicr recipe --intent <TAB>" sends
		// ["aicr", "recipe", "--intent", shellCompletionFlag]
		// without an empty string for the value being completed.
		if cf, ok := findCompletableFlag(cmd, lastArg); ok {
			for _, v := range cf.Completions() {
				fmt.Fprintln(writer, v)
			}
			return
		}

		cur := strings.TrimLeft(lastArg, "-")
		for _, f := range cmd.Flags {
			for _, flagName := range f.Names() {
				// Skip short flags when the user typed a -- prefix.
				if strings.HasPrefix(lastArg, "--") && len(flagName) == 1 {
					continue
				}
				if strings.HasPrefix(flagName, cur) && cur != flagName {
					prefix := "-"
					if len(flagName) > 1 {
						prefix = "--"
					}
					completion := prefix + flagName
					if usage := flagUsage(f); usage != "" {
						shell := os.Getenv("SHELL")
						if strings.HasSuffix(shell, "zsh") || strings.HasSuffix(shell, "fish") {
							completion = completion + ":" + usage
						}
					}
					fmt.Fprintln(writer, completion)
				}
			}
		}
		return
	}

	// Flag value completion: if the previous arg is a completable flag,
	// suggest its valid values instead of subcommands. This handles the
	// bash case where "aicr recipe --intent <TAB>" sends
	// ["aicr", "recipe", "--intent", "", shellCompletionFlag]
	// with an empty string for the value being completed.
	if prevArg := completionPrevArg(); prevArg != "" {
		if cf, ok := findCompletableFlag(cmd, prevArg); ok {
			for _, v := range cf.Completions() {
				fmt.Fprintln(writer, v)
			}
			return
		}
	}

	for _, sub := range cmd.Commands {
		if !sub.Hidden {
			fmt.Fprintln(writer, sub.Name)
		}
	}
}

// completionLastArg returns the last user-typed argument from os.Args,
// skipping the trailing --generate-shell-completion flag. This is the
// only reliable way to see what the user was typing, since partial flags
// (e.g. "--form") fail urfave/cli's flag parser and never appear in
// cmd.Args().
func completionLastArg() string {
	n := len(os.Args)
	if n >= 2 && os.Args[n-1] == shellCompletionFlag {
		return os.Args[n-2]
	}
	if n >= 1 {
		return os.Args[n-1]
	}
	return ""
}

// completionPrevArg returns the second-to-last user-typed argument from
// os.Args, which is the flag name when the user is completing a flag value.
// For "aicr recipe --intent <TAB>", os.Args is
// ["aicr", "recipe", "--intent", "", shellCompletionFlag]
// and this returns "--intent".
func completionPrevArg() string {
	n := len(os.Args)
	if n >= 3 && os.Args[n-1] == shellCompletionFlag {
		return os.Args[n-3]
	}
	return ""
}

// flagUsage returns the usage string for a flag if available.
func flagUsage(f cli.Flag) string {
	type usageProvider interface {
		GetUsage() string
	}
	if u, ok := f.(usageProvider); ok {
		return u.GetUsage()
	}
	return ""
}

// RootCommand returns the fully-assembled root command tree, including every
// registered subcommand. It exists so out-of-tree tooling (e.g. tools/coverage)
// can enumerate the live CLI verb registry instead of duplicating the list.
func RootCommand() *cli.Command {
	return newRootCmd()
}

// Execute starts the CLI application.
// This is called by main.main().
func Execute() {
	cmd := newRootCmd()

	ctx, cancel := commandSignalContext(context.Background())

	err := cmd.Run(ctx, sanitizeCompletionArgs(os.Args))
	cancel()
	if err != nil {
		exitCode := errors.ExitCodeFromError(err)
		slog.Error("command failed", "error", err, "exitCode", exitCode)
		os.Exit(exitCode) //nolint:gocritic // cancel() above; os.Exit skips defers intentionally
	}
}

// commandSignalContext restores default signal handling after the first
// interruption, so a second signal can terminate a command stuck in cleanup.
// release joins the watcher on normal completion as well as cancellation.
func commandSignalContext(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(parent, syscall.SIGINT, syscall.SIGTERM)
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-ctx.Done()
		stop()
	}()
	return ctx, func() {
		stop()
		<-done
	}
}

// sanitizeCompletionArgs works around a urfave/cli v3 limitation where "--"
// immediately before shellCompletionFlag disables completion mode
// entirely (checkShellCompleteFlag treats "--" as a flag terminator). This
// causes the actual command to execute during TAB completion instead of
// returning suggestions.
//
// When the shell sends "aicr snapshot -- --generate-shell-completion" (user
// typed "--<TAB>"), we replace the bare "--" with "-" so urfave/cli keeps
// completion mode active and the "-" survives flag parsing as a positional
// arg that triggers flag suggestions.
func sanitizeCompletionArgs(args []string) []string {
	n := len(args)
	if n < 3 || args[n-1] != shellCompletionFlag {
		return args
	}
	if args[n-2] != "--" {
		return args
	}
	out := make([]string, n)
	copy(out, args)
	out[n-2] = "-"
	return out
}

// recipeClientFromCmd constructs an aicr.Client bound to the command's
// resolved recipe data source. The data directory is read from the --data
// flag, falling back to spec.recipe.data on the supplied Config when the
// flag is not set (cfg may be nil; only the flag is consulted then). A
// non-empty data dir yields a filesystem source. --external-only or
// spec.recipe.externalOnly disables embedded merging and fallback. An empty
// data dir yields EmbeddedSource unless external-only was requested. The CLI
// version is threaded through so resolved recipes carry it in
// Metadata.Version.
//
// Instead of mutating a process-global DataProvider (the pre-Stage-4
// pattern), each command now owns a per-command Client whose own
// DataProvider backs recipe resolution and the per-provider criteria
// registry. Callers MUST Close the returned Client (defer client.Close()).
//
// The "initializing external data provider" INFO log matches validate /
// bundle / mirror so a `--data` invocation is auditable.
func recipeClientFromCmd(
	ctx context.Context,
	cmd *cli.Command,
	cfg *aicr.Config,
) (*aicr.Client, error) {

	dataDir, externalOnly, err := catalogInputsFromCmd(cmd, cfg)
	if err != nil {
		return nil, err
	}
	refs, err := catalogRefsFromCmd(cmd, cfg)
	if err != nil {
		return nil, err
	}
	if len(refs) > 0 && externalOnly {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"--with (spec.recipe.catalogs) cannot be combined with --external-only (spec.recipe.externalOnly): external-only composes nothing")
	}
	source := aicr.EmbeddedSource()
	switch {
	case len(refs) > 0:
		slog.Info("composing catalogs", "catalogs", refs, "override_directory", dataDir)
		catalogs := make([]aicr.RecipeSourceOption, 0, len(refs))
		for _, ref := range refs {
			catalogs = append(catalogs, aicr.CatalogSource(ref))
		}
		source = aicr.ComposedSource(catalogs...).WithOverride(dataDir)
	case dataDir != "":
		slog.Info("initializing external data provider", "directory", dataDir, "external_only", externalOnly)
		source = aicr.FilesystemSource(dataDir)
		if externalOnly {
			source = aicr.ExternalFilesystemSource(dataDir)
		}
	}
	client, err := aicr.NewClientContext(ctx,
		aicr.WithRecipeSource(source),
		aicr.WithArtifacts(cfg.RecipeArtifacts()),
		aicr.WithVersion(version),
	)
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
			"failed to initialize data provider")
	}
	return client, nil
}

// wholeValues holds the values of a repeatable flag. Each occurrence of the
// flag adds one value, commas included. A slice flag splits a value on commas
// unless its command disables the split for all its slice flags.
type wholeValues struct {
	values []string
}

func (v *wholeValues) Set(value string) error {
	v.values = append(v.values, value)
	return nil
}

func (v *wholeValues) Get() any {
	return slices.Clone(v.values)
}

func (v *wholeValues) String() string {
	return strings.Join(v.values, ", ")
}

// catalogRefsFromCmd returns the catalogs to compose: the values of the
// repeatable --with flag, or spec.recipe.catalogs when the flag is not set.
// Each is "nvidia" or a catalog directory. It returns nil when none is set,
// which leaves the built-in catalog (and --data) behaving exactly as before.
func catalogRefsFromCmd(cmd *cli.Command, cfg *aicr.Config) ([]string, error) {
	refs, _ := cmd.Value("with").([]string)
	if len(refs) == 0 {
		refs = cfg.CatalogList()
	}
	out := make([]string, 0, len(refs))
	for _, ref := range refs {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			return nil, errors.New(errors.ErrCodeInvalidRequest,
				`--with (spec.recipe.catalogs) needs "nvidia" or a catalog directory, got an empty value`)
		}
		out = append(out, ref)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// catalogFlags are the flags that select a command's recipe catalog.
var catalogFlags = []string{"config", "data", "external-only", "with"}

// rejectShadowedCatalogFlags fails when a catalog flag was given to a parent
// command whose subcommand declares the same flag. The subcommand reads only
// its own, so "aicr recipe --data ./x list" would otherwise run without ./x
// and say nothing. Rejecting the placement keeps one source per flag.
func rejectShadowedCatalogFlags(cmd *cli.Command) error {
	lineage := cmd.Lineage()
	for _, name := range catalogFlags {
		if !declaresFlag(cmd, name) {
			continue
		}
		for _, parent := range lineage[1:] {
			for _, f := range parent.Flags {
				if slices.Contains(f.Names(), name) && f.IsSet() {
					return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
						"--%s was given before %q, which reads its own --%s; pass it after the subcommand (%s --%s ...)",
						name, cmd.Name, name, cmd.FullName(), name))
				}
			}
		}
	}
	return nil
}

func declaresFlag(cmd *cli.Command, name string) bool {
	for _, f := range cmd.Flags {
		if slices.Contains(f.Names(), name) {
			return true
		}
	}
	return false
}

// rejectAttestedComposition fails --attest for a bundle built from a
// composition that includes a catalog directory or a --data layer. The bundle
// does not carry a composed directory's files in data/, and a --data layer over
// a composition is not captured, so the attestation would not describe the
// recipe data the bundle was built from. It runs before any signing prompt; the
// bundler enforces the same rule for SDK and server callers.
func rejectAttestedComposition(cmd *cli.Command, cfg *aicr.Config) error {
	refs, err := catalogRefsFromCmd(cmd, cfg)
	if err != nil || len(refs) == 0 {
		return err
	}
	dataDir, _, err := catalogInputsFromCmd(cmd, cfg)
	if err != nil {
		return err
	}
	catalogs := make([]aicr.RecipeSourceOption, 0, len(refs))
	for _, ref := range refs {
		catalogs = append(catalogs, aicr.CatalogSource(ref))
	}
	if dataDir != "" || aicr.ComposedSource(catalogs...).IncludesDirectoryCatalog() {
		return errors.New(errors.ErrCodeInvalidRequest,
			"--attest cannot sign a bundle built from a composed catalog (--with, spec.recipe.catalogs) "+
				"that includes a catalog directory or a --data layer: the bundle does not carry those files as captured in data/; "+
				"remove --attest, or build the bundle from a single --data catalog, which is captured and copied into the bundle")
	}
	return nil
}

func catalogInputsFromCmd(cmd *cli.Command, cfg *aicr.Config) (string, bool, error) {
	if err := rejectShadowedCatalogFlags(cmd); err != nil {
		return "", false, err
	}
	dataDir := cmd.String("data")
	if dataDir == "" && cfg.Unwrap() != nil {
		dataDir = cfg.Unwrap().Recipe().DataDir()
	}
	externalOnly := cfg.IsExternalOnly()
	if cmd.IsSet("external-only") {
		externalOnly = cmd.Bool("external-only")
	}
	if externalOnly && dataDir == "" {
		return "", false, errors.New(errors.ErrCodeInvalidRequest, "--external-only (spec.recipe.externalOnly) requires --data or spec.recipe.data")
	}
	return dataDir, externalOnly, nil
}

// embeddedClient constructs an aicr.Client bound to the embedded recipe data,
// for the supply-chain commands that operate on an artifact rather than on a
// recipe catalog (verify, evidence verify/publish/index add, recipe
// verify-catalog/sign-catalog).
//
// Deliberately NOT recipeClientFromCmd: none of these commands defines --data,
// and routing them through the config-aware constructor would make a
// spec.recipe.data entry in an unrelated AICRConfig change (or fail) an
// artifact verification that never reads the catalog. The catalog commands
// verify and sign the EMBEDDED catalog specifically, which is what ships
// signed as a release asset.
//
// Callers MUST Close the returned Client (defer client.Close()).
func embeddedClient(ctx context.Context) (*aicr.Client, error) {
	client, err := aicr.NewClientContext(ctx,
		aicr.WithRecipeSource(aicr.EmbeddedSource()),
		aicr.WithVersion(version),
	)
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
			"failed to initialize aicr client")
	}
	return client, nil
}

// stringFlagOrConfig returns the resolved value for a string CLI flag with
// CLI-overrides-config-overrides-default precedence:
//
//   - Explicit CLI flag (cmd.IsSet) → CLI value, with an INFO log if it
//     differs from a non-empty config fallback.
//   - No CLI flag, non-empty config fallback → fallback.
//   - No CLI flag, empty config fallback → cmd.String(flagName), which
//     surfaces the flag's compile-time Value: default when one is set.
//
// The third case matters when a flag declares Value: "..." in its
// definition (e.g., `--namespace` defaults to "aicr-validation"): an
// unset config field must not collapse that default to the empty string.
func stringFlagOrConfig(cmd *cli.Command, flagName, fallback string) string {
	if !cmd.IsSet(flagName) {
		if fallback != "" {
			return fallback
		}
		return cmd.String(flagName)
	}
	v := cmd.String(flagName)
	logFlagOverride(flagName, fallback, v)
	return v
}

// logFlagOverride logs that the flag named flagName overrides a different,
// non-empty config value. A value that can carry a credential is not logged.
func logFlagOverride(flagName, fallback, v string) {
	if fallback == "" || fallback == v {
		return
	}
	slog.Info("CLI flag overriding config value", "flag", flagName,
		"config", netutil.UnlessCredential(fallback), "override", netutil.UnlessCredential(v))
}

// explicitStringFlagOrConfig is stringFlagOrConfig for a flag whose declared
// Value: default must keep appearing in `--help` — it is part of the v1 CLI
// surface pinned by testdata/cli-surface.golden — but must NOT be substituted
// for the caller's silence downstream:
//
//   - Explicit CLI flag (cmd.IsSet) → CLI value, with an INFO log if it
//     differs from a non-empty config fallback.
//   - No CLI flag, non-empty config fallback → fallback (a value in --config
//     is an operator choice too, so it counts as explicit input).
//   - Neither → "", NOT the flag's compile-time Value: default.
//
// The distinction is load-bearing for the agent's --job-name and
// --service-account-name, where "" is a value rather than a missing one: it
// tells pkg/k8s/agent that no prefix was named, so one is derived from
// Config.NameBase and this run's ID. Substituting the declared default there
// would hand agent.Deployer.resolveServiceAccount a name aicr picked rather
// than one the operator typed, and on any cluster still carrying a leftover
// "aicr" ServiceAccount from a pre-ADR-020 install EVERY run would silently
// resolve to exact-ServiceAccount mode and manage no RBAC at all. Exact mode
// must be reachable only from a name the operator actually supplied.
func explicitStringFlagOrConfig(cmd *cli.Command, flagName, fallback string) string {
	if !cmd.IsSet(flagName) {
		return fallback
	}
	v := cmd.String(flagName)
	logFlagOverride(flagName, fallback, v)
	return v
}

// intFlagOrConfig returns the CLI flag value when explicitly set; otherwise
// the fallback. Logs an INFO line whenever the resolved value differs from
// the fallback (matching stringFlagOrConfig's symmetric guard so a config
// value of 0 — or any value the user explicitly set — is not silently
// overridden).
func intFlagOrConfig(cmd *cli.Command, flagName string, fallback int) int {
	if !cmd.IsSet(flagName) {
		return fallback
	}
	v := cmd.Int(flagName)
	if fallback != v {
		slog.Info("CLI flag overriding config value", "flag", flagName, "config", fallback, "override", v)
	}
	return v
}

// durationFlagOrConfig returns the CLI flag value when explicitly set;
// otherwise the fallback. A nil fallback signals "config did not set the
// field" — in that case the CLI flag's default duration flows through,
// distinct from a fallback of *0 which preserves an explicit zero-timeout
// (e.g. "disable timeout") value from config.
func durationFlagOrConfig(cmd *cli.Command, flagName string, fallback *time.Duration) time.Duration {
	if !cmd.IsSet(flagName) {
		if fallback != nil {
			return *fallback
		}
		return cmd.Duration(flagName)
	}
	v := cmd.Duration(flagName)
	if fallback != nil && *fallback != v {
		slog.Info("CLI flag overriding config value", "flag", flagName, "config", *fallback, "override", v)
	}
	return v
}

// loadFacadeConfig reads --config and returns it as the facade *aicr.Config,
// so commands derive their options through pkg/client/v1 rather than reaching
// into pkg/config themselves. Returns a nil *aicr.Config when the flag is not
// set; every derivation on it is nil-safe, so callers need no branch.
//
// The flag-over-config overlay stays in this package deliberately: it depends
// on cmd.IsSet, which distinguishes "user passed the zero value" from "user
// said nothing" — a distinction the facade's plain-struct options cannot make.
//
// (nil, nil) is the deliberate "config flag not set" signal — a sentinel
// error would force every caller into a useless error-check branch when
// --config is simply absent.
//
//nolint:nilnil
func loadFacadeConfig(ctx context.Context, cmd *cli.Command) (*aicr.Config, error) {
	src := cmd.String("config")
	if src == "" {
		// (nil, nil) is the deliberate "flag not set" signal. Every derivation
		// on a nil *aicr.Config is nil-safe, so callers need no branch.
		return nil, nil
	}
	// aicr.LoadConfig, not pkg/config.Load: routing through the facade is the
	// point. A second loader path here would let validation or error handling
	// drift between what the CLI sees and what an SDK consumer sees from the
	// same document.
	return aicr.LoadConfig(ctx, src)
}

// checkOutputPaths checks each file or directory a command writes against
// the client's --data directory. An empty path means the output was not
// requested. Every other value is a path, "-" included, and is resolved as
// the filesystem resolves it. Pass a destination the serializer opens through
// serializerOutputPath first, and one whose writer makes it absolute through
// lexicalOutputPath.
func checkOutputPaths(client *aicr.Client, paths ...string) error {
	for _, path := range paths {
		if path == "" {
			continue
		}
		if err := client.CheckOutputPath(path); err != nil {
			return err
		}
	}
	return nil
}

// lexicalOutputPath returns path as a writer that first makes it absolute
// uses it: ".." segments are applied by name, before the filesystem resolves
// any symlink. The OCI layout and --image-refs writers work this way.
func lexicalOutputPath(path string) string {
	if path == "" {
		return ""
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	return abs
}

// serializerOutputPath returns the file a serializer destination names, as
// serializer.NewFileWriterOrStdoutWithKubeconfig reads it, or "" for
// standard output and a ConfigMap.
func serializerOutputPath(destination string) string {
	path := strings.TrimSpace(destination)
	if path == serializer.StdoutURI || strings.HasPrefix(path, serializer.ConfigMapURIScheme) {
		return ""
	}
	return path
}
