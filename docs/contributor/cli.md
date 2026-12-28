# Adding a CLI Command

Contributor guide for `pkg/cli`. For end-user flag reference see
[docs/user/cli-reference.md](../user/cli-reference.md).

`pkg/cli` is a user-interaction package built on
[`urfave/cli/v3`](https://github.com/urfave/cli). It parses flags, loads
optional config files, formats output, and maps errors to exit codes. It
**must not contain business logic**. Recipe resolution, bundle
generation, snapshot capture, validation, evidence handling — all of it
lives in functional packages and is composed by the `pkg/client/v1`
`aicr.Client` facade. Handlers in `pkg/cli` are thin adapters over that
facade, the same way `pkg/server` handlers are. Crossing this boundary
will be rejected in review.

`cmd/aicr/main.go` is a one-line entry point that calls
`cli.Execute()`. `Execute` builds the root command tree, runs it with
the context from `commandSignalContext`, and on return calls
`os.Exit(errors.ExitCodeFromError(err))`. Handlers never call
`os.Exit` themselves — they return errors.

`commandSignalContext` wraps `signal.NotifyContext` (SIGINT/SIGTERM): the
first signal cancels the command's context. It also restores the default
signal disposition at once, for **every** subcommand. A second SIGINT or
SIGTERM therefore terminates the process immediately, even while deferred
cleanup that runs on a fresh context is still in progress (for example the
snapshot agent's Job and RBAC cleanup, or validator teardown). Such cleanup
must stay bounded and idempotent, because a second signal can cut it short and
leave cluster resources behind. This is intentional: an operator can always
force-exit a command stuck in cleanup.

## Command Inventory

Subcommands registered in `pkg/cli/root.go` (`Commands:` slice on
`newRootCmd`):

| Subcommand | File | Purpose |
|------------|------|---------|
| `snapshot` | `snapshot.go` | Collect cluster/OS/GPU state; write file, stdout, or `cm://ns/name` ConfigMap. Can deploy a one-shot Job. |
| `recipe` | `recipe.go` | Resolve a recipe from criteria flags or a snapshot; emit the hydrated spec. |
| `recipe validate` | `recipe_validate.go` | Statically check authoring files or catalogs; `--external-only` validates a complete working-tree catalog. |
| `recipe list` | `recipe_list.go` | List recipes matching the given criteria. |
| `recipe sign-catalog` | `recipe_sign_catalog.go` | Sign the recipe catalog. |
| `recipe verify-catalog` | `recipe_verify_catalog.go` | Verify the signed embedded recipe catalog, or an OCI (`--ref`) or directory (`--dir`) catalog against a trust policy. |
| `query` | `query.go`, `query_summary.go` | Extract a hydrated value (`--selector`) or show a recipe overview (`--summary`); resolve criteria or load a saved recipe with `--recipe`. |
| `bundle` | `bundle.go` | Render per-component deployment artifacts from a recipe via a chosen deployer (`helm`, `helmfile`, `argocd`, `argocd-helm`, `flux`, `terraform`, `fleet`). |
| `verify` | `bundle_verify.go` | Verify a bundle's checksums, attestation signatures, and provenance chain; report the achieved trust level and enforce a `--min-trust-level` / creator / CLI-version policy. |
| `validate` | `validate.go` | Evaluate recipe constraints against a snapshot or live cluster; optionally emit evidence. |
| `sweep` | `sweep.go` | Delete stale per-run validation resources (test namespaces, Run:ai residue, run-scoped RBAC/ConfigMaps) a crashed or `--no-cleanup` run left behind; label-and-shape selection, age floor plus liveness guards, UID-pinned deletes. |
| `evidence digest` | `evidence_digest.go` | Print the canonical digest of a resolved recipe (offline). |
| `evidence sign` | `evidence_sign.go` | Sign an emitted evidence bundle. |
| `evidence publish` | `evidence_publish.go` | Sign and push an already-emitted evidence bundle; write its pointer. |
| `evidence verify` | `evidence_verify.go` | Verify integrity claims on an evidence bundle (offline or registry). |
| `upgrade-check` | `upgrade_check.go` | Report whether moving between two recipes or bundles, or from what a cluster has installed (`--from cluster`), is safe to apply, with an advisory scan for live objects the upgrade could destroy (`--scan-cluster`). |
| `diff` | `diff.go` | Compare two snapshots field-by-field, reporting added, removed, and modified readings (optionally failing on drift). |
| `mirror` / `mirror list` | `mirror.go` | Discover the container images and Helm charts a recipe references and emit them (yaml, json, hauler, or zarf) for external air-gap mirroring tools. AICR does not push to a registry itself. |
| `mirror check` | `mirror_check.go` | Report the images in exported pod lists that a `mirror list` file does not cover. |
| `trust update` | `trust.go` | Refresh the Sigstore TUF trust root used by `verify` / `evidence verify`. |
| `skill` | `skill.go` | Generate an agent skill file (Claude Code, Codex) from the live CLI command tree. |

Each `*Cmd()` factory returns a `*cli.Command`. Verb-group parents
(`recipe`, `evidence`, `mirror`, `trust`) declare their
subcommands in their own `Commands:` slice; see `evidence.go` for the
canonical shape.

## Adding a New Subcommand

Mechanical walkthrough. Pick an existing command of similar shape
(`query.go` for a read-only single-value command, `validate.go` for a
cluster-touching one) and follow its pattern rather than inventing one.

**1. Create `pkg/cli/<name>.go`.** Export a single factory:

```go
func myCmdCmd() *cli.Command {
    return &cli.Command{
        Name:     "mycmd",
        Category: functionalCategoryName, // groups it under "Functional" in --help
        Usage:    "One-line summary.",
        Description: `Longer description shown by --help.`,
        Flags: []cli.Flag{
            outputFlag(),     // shared flag factory from root.go
            formatFlag(),     // shared
            configFlag(),     // shared (enables --config)
            &cli.StringFlag{
                Name:     "thing",
                Usage:    "the thing",
                Category: catInput, // see consts.go for category labels
            },
        },
        Action: myCmdAction,
    }
}

func myCmdAction(ctx context.Context, cmd *cli.Command) error {
    // 1. Catch repeated single-value flags (urfave/cli/v3 accepts them
    //    silently otherwise).
    if err := validateSingleValueFlags(cmd, "thing", "output", "format", "config"); err != nil {
        return err
    }

    // 2. Optional: load --config file as the facade type. (nil, nil) when
    //    --config not set.
    cfg, err := loadFacadeConfig(ctx, cmd)
    if err != nil {
        return err
    }

    // 3. Build a per-command Client. Owns its own DataProvider; must Close.
    client, err := recipeClientFromCmd(ctx, cmd, cfg)
    if err != nil {
        return err
    }
    defer client.Close()

    // 4. Call the facade. All business logic lives there.
    result, err := client.ResolveRecipe(ctx, aicr.RecipeRequest{ /* ... */ })
    if err != nil {
        return err // pkg/errors code propagates to exit code
    }

    // 5. Write output through cmd.Root().Writer for testability.
    format, err := parseOutputFormat(cmd)
    if err != nil {
        return err
    }
    return writeResult(cmd.Root().Writer, result, format)
}
```

**2. Register in `root.go`.** Add `myCmdCmd()` to the `Commands:` slice
on `newRootCmd`. `setShellComplete` walks subcommands recursively so no
completion wiring is needed beyond `withCompletions` on enum flags.

**3. Tests.** Add `pkg/cli/<name>_test.go`. Build a `cli.Command`, set
`cmd.Writer = &bytes.Buffer{}`, call `cmd.Run(ctx, args)`, and assert
on buffer contents and error code. See `recipe_test.go` or
`query_test.go` for the template.

**4. Docs.** Add an entry in `docs/user/cli-reference.md` (flag table)
and update this file's Command Inventory table.

## The `pkg/client/v1` Facade Boundary

`pkg/cli` calls into the facade; the facade calls into functional
packages (`pkg/recipe`, `pkg/bundler`, `pkg/snapshotter`,
`pkg/validator`, `pkg/evidence`, ...). Public entry points
(`pkg/client/v1/aicr.go`):

| Facade method | Used by |
|---------------|---------|
| `NewClient(opts...)` / `Close()` | All commands. Construct with `WithRecipeSource(EmbeddedSource())` or `FilesystemSource(dir)` and `WithVersion(version)`. Each `Client` owns its own `DataProvider`. |
| `ResolveRecipe(ctx, RecipeRequest)` | Go SDK callers (request can hold criteria, file path, or snapshot input) |
| `ResolveRecipeFromCriteria(ctx, *Criteria)` | criteria-only fast path |
| `ResolveRecipeFromCriteriaWithOptions(ctx, *Criteria, opts...)` | `recipe`, `query`, `mirror` (criteria path) |
| `ResolveRecipeFromSnapshot(ctx, *Criteria, *Snapshot)` | snapshot fast path (no resolve options) |
| `ResolveRecipeFromSnapshotWithOptions(ctx, *Criteria, *Snapshot, opts...)` | `recipe --snapshot`, `query --snapshot` — with `WithSnapshotCriteriaRelaxation(stated...)` for the derived-criteria retry |
| `LoadRecipe(ctx, path, kubeconfig)` | `bundle`, `validate`, `diff`, `query --recipe` (read a previously emitted recipe file) |
| `MakeBundle(ctx, *RecipeResult, BundleOptions)` | `bundle` |
| `LoadSnapshot(ctx, path, kubeconfig)` | `validate`, `query`, `diff` (read a previously captured snapshot; file, URL, or `cm://` ConfigMap) |
| `CollectSnapshot(ctx, *AgentConfig)` | `snapshot`, `validate` (Job-mode capture only; local `AICR_AGENT_MODE` collection deploys no Job and stays on `snapshotter.NodeSnapshotter`) |
| `ValidateState(ctx, ...)` | `validate` |

Construction in CLI happens via `recipeClientFromCmd(ctx, cmd, cfg)` in
`root.go` — it reads the repeatable `--with` (or `cfg.CatalogList()`, i.e.
`spec.recipe.catalogs`), which builds a `ComposedSource`, else `--data` (or
`cfg.RecipeSource()`, i.e. `spec.recipe.data`), picks `FilesystemSource` vs
`EmbeddedSource`, and threads `version` through to `Metadata.Version`. The
catalog list is read through the facade (`catalogRefsFromCmd`) because
`pkg/cli` may not use `pkg/recipe` symbols outside the facade policy. `cfg` is the facade
`*aicr.Config` returned by `loadFacadeConfig`; `recipeClientFromCmd` never
holds the raw `*config.AICRConfig`. Callers **must** `defer
client.Close()`; the client owns goroutines that drain on Close.

Adding business logic in the handler — recipe resolution loops, bundle
rendering, validator orchestration, OCI pushes — is a boundary
violation. If the facade is missing the surface you need, add it to
`pkg/client/v1` first.

**Query summaries.** `query --summary` projects the recipe through
`aicr.SummarizeRecipe`, which returns an `*aicr.RecipeSummary` (a transparent
alias of `recipe.Summary`). The projection itself is `recipe.BuildSummary`, a
pure function in `pkg/recipe/summary.go` that performs no I/O and does not
modify the recipe. `pkg/cli/query_summary.go` owns only
presentation: the text view and the YAML/JSON document. Renderer goldens live in
`pkg/cli/testdata/query-summary-*.golden`; regenerate them with
`go test ./pkg/cli/ -run TestWriteRecipeSummaryTextGolden -update`. For the
user-facing rules (flag exclusions, ordering, the summary document, and
`--recipe` behavior), see the
[CLI reference](../user/cli-reference.md#recipe-summary).

**What `--snapshot` still owns.** `buildRecipeFromCmdWithConfig` in
`query.go` derives criteria from the snapshot fingerprint, layers config and
flags on top, and records which of the five coverage dimensions were
explicitly stated in a `touched` map. That map becomes the argument to
`aicr.WithSnapshotCriteriaRelaxation` — the relax-and-retry itself lives in
the facade (issue #2027). Only this layer can know a flag was set, so
declaring the stated set is the CLI's job; acting on it is not.

## Output Writers

User-facing output goes through `cmd.Root().Writer`, never
`fmt.Println` / `fmt.Printf` to stdout. Tests capture by assigning
`cmd.Writer = &bytes.Buffer{}` before `cmd.Run`; printing directly to
stdout breaks that capture and the `root_test.go` pattern.

```go
// GOOD
fmt.Fprintln(cmd.Root().Writer, "done")

// BAD — bypasses the writer, can't be captured in tests
fmt.Println("done")
```

Long structured output uses `pkg/serializer` (deterministic YAML/JSON).
Diagnostic / debug messages go through `slog`, not the user writer.

## Flag Factory Pattern

Shared flags are declared as **functions returning `cli.Flag`**, not
package vars (see `root.go`):

```go
outputFlag      = func() cli.Flag { ... }
formatFlag      = func() cli.Flag { ... }
configFlag      = func() cli.Flag { ... }
kubeconfigFlag  = func() cli.Flag { ... }
dataFlag        = func() cli.Flag { ... }
```

Why: `urfave/cli/v3` mutates parsed state (`Count`, parsed value) on
the `cli.Flag` value itself. A single shared instance leaks parsed
state across `cmd.Run` invocations — most visible in tests that build
multiple command trees in one process. Each `Command` gets a fresh
flag instance by calling the factory.

Flag names, category labels (`catInput`, `catOutput`, `catScheduling`,
`catOCIRegistry`, …) and well-known string constants (`flagOutput`,
`flagPush`, `flagIdentityToken`, …) live in `consts.go`. `goconst`
flags any literal repeated ≥ 3 times across the package — extract it
there.

## `--config` and `loadFacadeConfig`

Commands that accept a config file declare `configFlag()` and call
`loadFacadeConfig(ctx, cmd)`. The loader returns `(*aicr.Config, nil)`
when `--config` is set, `(nil, nil)` when it is not — every derivation
on a nil `*aicr.Config` is nil-safe, so callers need no branch. Errors
from `aicr.LoadConfig` are returned unchanged so their `pkg/errors`
codes (`ErrCodeNotFound`, `ErrCodeInvalidRequest`, `ErrCodeUnavailable`)
survive to the exit-code mapper. A command derives options through the
facade's `Config` methods (`ValidateSettings()`, `BundleOptions()`, …);
reach for `cfg.Unwrap()` only when a spec field has no facade
derivation yet, which the `pkg/client/v1` docstrings call out per
method.

Precedence is **CLI flag > config file > flag default**, implemented
by three helpers in `root.go`:

| Helper | Purpose |
|--------|---------|
| `stringFlagOrConfig(cmd, flagName, fallback)` | String flags; logs an INFO line when CLI overrides a non-empty config value. Uses `cmd.IsSet` so a flag's compile-time `Value:` default still wins when both CLI and config are unset. |
| `intFlagOrConfig(cmd, flagName, fallback)` | Int flags; symmetric guard so a config `0` is not silently overridden. |
| `durationFlagOrConfig(cmd, flagName, *fallback)` | Duration flags; `*fallback == nil` means "config did not set this field" (lets CLI default flow through), distinct from `*fallback == 0` ("explicit zero / disable timeout"). |

Use these helpers everywhere; do not call `cmd.IsSet` + manual
ternaries inline.

Pass a flag, argument or config value that can hold a URL through
`netutil.UnlessCredential` before you put it in a log line or an error,
so a token in it is not printed. `stringFlagOrConfig` does that for the
line it logs.

## `validateSingleValueFlags`

`urfave/cli/v3` silently accepts repeated single-value flags
(`--namespace a --namespace b` keeps the last). That's a usability
trap for flags like `--recipe` or `--output`. Every command's `Action`
calls `validateSingleValueFlags(cmd, names...)` as its first step:

```go
if err := validateSingleValueFlags(cmd, "recipe", "snapshot", "output",
    "config", "namespace", "image", "job-name", flagPush); err != nil {
    return err
}
```

It uses `cmd.Count(name)` to catch repeats and returns
`ErrCodeInvalidRequest` (→ exit code 2). List every single-value flag
the command declares; omitting one re-introduces the trap.

## Error → Exit Code Mapping

Handlers return errors. `Execute` in `root.go` calls
`os.Exit(errors.ExitCodeFromError(err))`. Mapping
(`pkg/errors/exitcode.go`):

| Error code | Exit code | Meaning |
|------------|-----------|---------|
| (nil) | 0 | Success |
| `ErrCodeInvalidRequest`, `ErrCodeMethodNotAllowed`, `ErrCodeConflict` | 2 | Bad input |
| `ErrCodeNotFound` | 3 | Resource missing |
| `ErrCodeUnauthorized` | 4 | Auth |
| `ErrCodeTimeout` | 5 | Deadline exceeded |
| `ErrCodeUnavailable` | 6 | Dependency unavailable |
| `ErrCodeRateLimitExceeded` | 7 | Throttled |
| `ErrCodeInternal` | 8 | Internal |
| `ErrCodeCanceled` | 9 | Canceled |
| (unstructured) | 1 | Generic |

The root command's `ExitErrHandler`, `handleExitError`, keeps the CLI
library from choosing the exit code. Without it the library exits with
the status of any error in the chain that has an `ExitCode` method, such
as the `*exec.ExitError` of a failed helm or git. It lets the library
exit only on an error `cli.Exit` returned, which the library raises for
an unknown command (`aicr nosuchcmd` exits 3) and a failed completion
script.

Rules:

- Never call `os.Exit` from a handler — return the error.
- Never return `cli.Exit` from a handler. The library would exit with
  its code and skip the mapping above.
- Never `fmt.Errorf` in CLI code: use `pkg/errors.New` /
  `errors.Wrap` with a code.
- Don't re-wrap an error that already has the right code; that
  overwrites it. Return as-is.
- Validate user input early and return `ErrCodeInvalidRequest`. Don't
  `slog.Warn; continue` — a `--set` typo or malformed flag must not
  ship a misconfigured artifact.

## Shell Completion

`completion_values.go` defines:

- `CompletableFlag` — interface with `Completions() []string` on top
  of `cli.Flag`.
- `completableStringFlag` — wraps `cli.StringFlag` with a completion
  function.
- `withCompletions(flag, fn)` — adornment used at flag-declaration
  time.

For enum flags, declare with `withCompletions`:

```go
return withCompletions(&cli.StringFlag{
    Name:     "intent",
    Category: catQueryParameters,
}, recipe.GetCriteriaIntentTypes)
```

`completeWithAllFlags` in `root.go` reads `os.Args` directly (not
`cmd.Args()`, because partial flags like `--form` fail the parser and
never land in `cmd.Args`) and emits suggestions for flag names, flag
values, and subcommands. `setShellComplete` recursively wires this on
every subcommand so aliases (e.g., `--gpu` for `--accelerator`)
appear in completions.

## Skill Plugin Generator

`aicr skill --agent claude-code|codex` generates an agent skill file
from the live CLI command tree. Adding an agent:

1. Define an `agentType` constant and add it to `supportedAgents()` in
   `skill_generator.go`.
2. Implement `skillGenerator` (`generate(meta *cliMeta) ([]byte,
   error)`, `installPath() (string, error)`) in a new
   `skill_<agent>.go`.
3. Register it in the `generators` map in `runSkillCmd` (`skill.go`).

The reflection over the command tree happens in `skill_generator.go`
so generators only consume `cliMeta`.

## Logging and Color

Configured in the root `Before` hook (`root.go`):

| Flag / env | Effect |
|------------|--------|
| `--debug` / `AICR_DEBUG` | `slog` text logger at debug level, full metadata |
| `--log-json` / `AICR_LOG_JSON` | structured JSON logger; wins over `--debug` for output format, debug level still applied |
| neither | `pkg/logging.SetDefaultCLILogger` — human-readable, TTY-aware |
| `AICR_LOG_LEVEL` | not read by the `aicr` CLI (level comes from `--debug`); honored only by `aicrd` (unprefixed `LOG_LEVEL` is not honored) |
| `NO_COLOR` (de-facto) | suppresses ANSI color |
| stderr is not a TTY | suppresses ANSI color (`pkg/logging` detects via `golang.org/x/term`) |

User output (`cmd.Root().Writer`, defaults to stdout) is separate from
`slog` output (stderr). Tests should assert on the writer, not on log
capture.

## Testing

Pattern (`pkg/cli/*_test.go`):

```go
func TestMyCmd(t *testing.T) {
    var buf bytes.Buffer
    cmd := newRootCmd()
    cmd.Writer = &buf
    err := cmd.Run(t.Context(), []string{"aicr", "mycmd", "--thing", "x"})
    if err != nil {
        t.Fatalf("run: %v", err)
    }
    if !strings.Contains(buf.String(), "expected") {
        t.Errorf("output = %q", buf.String())
    }
}
```

Rules:

- Capture user output via `cmd.Writer` (or `cmd.Root().Writer` when
  building the tree by hand). Do not parse stderr.
- One exception is `root_exit_test.go`, which runs `Execute` in a child
  test process and checks its exit code and stderr. The exit code and
  the `command failed` line exist only in `Execute`.
- The other is a status line written to `ErrWriter` because stdout carries
  a document, as `sweep` and the catalog evidence gate do. A test may
  assert it on that writer.
- Anything that resolves a recipe against an actual cluster or
  deploys a Job must pass `--no-cluster` in tests. The validator and
  collector honor it; live-cluster tests belong in `tests/e2e` or
  `tests/chainsaw`.
- Use `t.Context()` (Go 1.24+) so signal-cancellation is exercised
  end-to-end.
- Table-driven tests for flag-precedence and config-merge cases —
  these have many small permutations and the existing tests
  (`config_helpers_test.go`, `bundle_resolve_helpers_test.go`) are
  the template.

## The CLI Surface Baseline

The CLI is one of the four surfaces frozen at v1
([ROADMAP](https://github.com/NVIDIA/aicr/blob/main/ROADMAP.md#api-stability)).
`pkg/cli/testdata/cli-surface.golden`
is its committed inventory — every command, flag, alias, type, default,
`required`/`hidden` state, and environment variable — and `TestCLISurface`
(`pkg/cli/surface_test.go`) fails when the live tree stops matching it. It runs
under `make test`, so it is already inside the merge gate; no separate workflow
is involved.

**If you added a command or flag,** the addition is compatible. Regenerate and
commit the result in the same PR:

```bash
go test ./pkg/cli/ -run TestCLISurface -update
```

Scope the `-update` flag to `./pkg/cli/` — it is registered only by this test,
so `go test ./... -update` fails in every other package.

**If you removed or renamed a command, flag, or alias, or changed a default,**
the test reports it as `BREAKING` rather than telling you to regenerate. That is
a breaking change to a frozen surface and it owes the notice period in
[`RELEASE.md`](https://github.com/NVIDIA/aicr/blob/main/RELEASE.md#deprecation-policy): ship the deprecation
with a warning first, remove it only after the window, and add an entry to
[`docs/user/deprecations.md`](../user/deprecations.md). Regenerate the golden
only once the removal is actually due. The exception is a flag that belongs to
a preview component and goes in the release that removes it; `RELEASE.md` says
what that removal owes instead.

**Framework-injected surface is covered separately.** `renderSurface` walks
`RootCommand()`, which is the tree *before* urfave performs setup, so the
`completion` command, its four shell subcommands, `--help`, and root
`--version` never reach the golden. Rendering post-setup is not an option:
urfave's setup functions are unexported, so reaching them means calling `Run`,
which mutates parsed state on the instance (see the comment at
`pkg/cli/root.go:64`) and would bake that state into a committed baseline.
`pkg/cli/injected_surface_test.go` asserts that surface behaviorally instead —
that the commands actually run, not that a golden line exists.

Usage strings are deliberately not pinned. They are prose, they change for good
reasons, and including them would make the gate fail on every wording fix — the
fastest way to train everyone to run `-update` without reading the diff.

## Anti-Patterns

| Don't | Do |
|-------|----|
| Put business logic in `pkg/cli` handlers | Call the `pkg/client/v1` facade; add the missing method there |
| Declare a shared `cli.Flag` as a package var | Declare as a function returning `cli.Flag` (urfave parsed-state leak) |
| `fmt.Println` / `fmt.Printf` to stdout | `fmt.Fprint*(cmd.Root().Writer, ...)` |
| `fmt.Errorf` for errors | `pkg/errors.New(code, msg)` / `errors.Wrap(code, msg, err)` |
| Call `os.Exit` from a handler | Return the error; `Execute` maps it via `ExitCodeFromError` |
| Skip `validateSingleValueFlags` for "obvious" flags | List every single-value flag the command declares |
| `slog.Warn; continue` on user input or config parse failure | Return `ErrCodeInvalidRequest` |
| Re-wrap an error that already has the correct code | Return it as-is |
| Forget `defer client.Close()` after `recipeClientFromCmd` | Always defer Close — the client owns goroutines |
| Hardcode a string literal used in ≥ 3 files | Add it to `consts.go` (`goconst` will flag it anyway) |
