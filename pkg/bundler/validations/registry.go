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

package validations

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"aicr.run/pkg/bundler/config"
	aicrerrors "aicr.run/pkg/errors"
	"aicr.run/pkg/recipe"
)

var (
	registry     map[string]registeredFunc
	registryOnce sync.Once
	registryMu   sync.RWMutex
)

// registeredFunc is a registry entry. builtIn is true only for the checks
// this package registers itself, so a finding from a function that replaced a
// built-in under the same name is not mistaken for the built-in.
type registeredFunc struct {
	fn      ValidationFunc
	builtIn bool
}

// initRegistry initializes the validation function registry.
// Functions are auto-registered via init() functions in their respective files.
func initRegistry() {
	registry = make(map[string]registeredFunc)
	// Functions are registered via init() functions in check files
	// This ensures automatic discovery when new validation functions are added
}

// Register adds a custom validation function, or replaces one, under name.
// The checks this package ships register through registerCheck instead: a
// function registered here is not a built-in, so its findings carry
// BuiltIn false.
func Register(name string, fn ValidationFunc) {
	register(name, fn, false)
}

func register(name string, fn ValidationFunc, builtIn bool) {
	registryOnce.Do(initRegistry)
	registryMu.Lock()
	defer registryMu.Unlock()
	if _, exists := registry[name]; exists {
		slog.Warn("validation function already registered, overwriting",
			"name", name,
		)
	}
	registry[name] = registeredFunc{fn: fn, builtIn: builtIn}
}

// Get returns a validation function by name.
// Returns nil if the function is not found.
func Get(name string) ValidationFunc {
	fn, _ := lookup(name)
	return fn
}

// lookup returns a registered function and whether this package registered it.
func lookup(name string) (ValidationFunc, bool) {
	registryOnce.Do(initRegistry)
	registryMu.RLock()
	defer registryMu.RUnlock()
	entry := registry[name]
	return entry.fn, entry.builtIn
}

// GetAll returns all registered validation function names.
func GetAll() []string {
	registryOnce.Do(initRegistry)
	registryMu.RLock()
	defer registryMu.RUnlock()
	names := make([]string, 0, len(registry))
	for name := range registry {
		names = append(names, name)
	}
	return names
}

// Finding is one non-blocking warning a component validation reported, with
// the check that produced it. Message is the text RunValidations returns for
// it. BuiltIn is true only when the function that ran is one this package
// registered, not a Register()ed replacement or addition.
type Finding struct {
	Component string
	Function  string
	BuiltIn   bool
	Message   string
}

// RunValidations executes all validations for a component and returns warnings and errors.
// The optional message from the validation config is appended to each warning/error.
// Severity determines whether check results become warnings or errors.
func RunValidations(ctx context.Context, componentName string, validations []recipe.ComponentValidationConfig, recipeResult *recipe.RecipeResult, bundlerConfig *config.Config) (warnings []string, errors []error) {
	findings, errors := runValidations(ctx, componentName, validations, recipeResult, bundlerConfig)
	return findingMessages(findings), errors
}

func findingMessages(findings []Finding) []string {
	if findings == nil {
		return nil
	}
	messages := make([]string, len(findings))
	for i, f := range findings {
		messages[i] = f.Message
	}
	return messages
}

func runValidations(ctx context.Context, componentName string, validations []recipe.ComponentValidationConfig, recipeResult *recipe.RecipeResult, bundlerConfig *config.Config) (warnings []Finding, errors []error) {
	for _, validation := range validations {
		if err := ctx.Err(); err != nil {
			return warnings, append(errors, aicrerrors.WrapCtxErr(err, aicrerrors.ErrCodeTimeout, "context cancelled during validation"))
		}

		fn, builtIn := lookup(validation.Function)
		if fn == nil {
			// Fail closed: a typo in `function` (or a renamed/removed
			// validator) for a severity:error validation would otherwise
			// skip the safety check and ship a bundle as if it had passed.
			errors = append(errors, aicrerrors.NewWithContext(
				aicrerrors.ErrCodeInvalidRequest,
				"unknown validation function",
				map[string]any{
					logKeyComponent: componentName,
					"function":      validation.Function,
				}))
			continue
		}

		// Execute validation function
		checkWarnings, checkErrors := fn(ctx, componentName, recipeResult, bundlerConfig, validation.Conditions)

		// Process results based on severity:
		//   "error"   — convert all check results to blocking errors
		//   "info"    — log only (visible with --debug), not surfaced in deployment notes
		//   "warning" — (default) non-blocking deployment notes
		severity := strings.ToLower(validation.Severity)
		switch severity {
		case "error":
			// Convert all check results to errors
			for _, warning := range checkWarnings {
				msg := warning
				if validation.Message != "" {
					msg = warning + ". " + validation.Message
				}
				errors = append(errors, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest, msg))
			}
			for _, err := range checkErrors {
				if validation.Message != "" {
					errors = append(errors, aicrerrors.Wrap(aicrerrors.ErrCodeInvalidRequest, validation.Message, err))
				} else {
					errors = append(errors, err)
				}
			}
		case "info":
			// Log as informational only — not surfaced in deployment notes.
			// Visible when debug logging is enabled (--debug).
			for _, warning := range checkWarnings {
				msg := warning
				if validation.Message != "" {
					msg = warning + ". " + validation.Message
				}
				slog.Info(msg, logKeyComponent, componentName)
			}
			for _, err := range checkErrors {
				slog.Info("validation check reported error",
					logKeyComponent, componentName,
					"function", validation.Function,
					"message", validation.Message,
					"error", err,
				)
			}
		default:
			// Default to warning severity
			for _, warning := range checkWarnings {
				msg := warning
				if validation.Message != "" {
					msg = fmt.Sprintf("%s. %s", warning, validation.Message)
				}
				warnings = append(warnings, Finding{
					Component: componentName,
					Function:  validation.Function,
					BuiltIn:   builtIn,
					Message:   msg,
				})
			}
			// Even if severity is warning, checkErrors should still be errors
			for _, err := range checkErrors {
				if validation.Message != "" {
					errors = append(errors, aicrerrors.Wrap(aicrerrors.ErrCodeInvalidRequest, validation.Message, err))
				} else {
					errors = append(errors, err)
				}
			}
		}
	}

	return warnings, errors
}

// RunComponentValidations executes every registry-declared validation for
// each component present in recipeResult, in ComponentRefs order. It is the
// shared component preflight behind DefaultBundler.Make (which passes its
// bundle config so --set/--set-json overrides participate) and
// Client.BundleComponents (which passes a nil config — that path has no
// bundle-time overrides, and every validation that acts solely on
// bundle-time flags no-ops on a nil config). Returns the accumulated
// non-blocking warnings and the first blocking error; warnings gathered
// before a blocking error are still returned so the caller can surface
// them alongside it.
func RunComponentValidations(ctx context.Context, recipeResult *recipe.RecipeResult, bundlerConfig *config.Config) ([]string, error) {
	findings, err := RunComponentValidationFindings(ctx, recipeResult, bundlerConfig)
	return findingMessages(findings), err
}

// RunComponentValidationFindings is RunComponentValidations with each warning
// kept as a Finding, so a caller can tell which check produced it. Its order,
// error and early return are RunComponentValidations'.
func RunComponentValidationFindings(ctx context.Context, recipeResult *recipe.RecipeResult, bundlerConfig *config.Config) ([]Finding, error) {
	if recipeResult == nil {
		return nil, nil
	}

	// A registry-load failure would produce an unvalidated bundle — the
	// opposite of what the preflight promises; surface it.
	componentRegistry, err := recipe.GetComponentRegistryFor(recipeResult.DataProvider())
	if err != nil {
		return nil, aicrerrors.PropagateOrWrap(err, aicrerrors.ErrCodeInternal,
			"failed to load component registry for validations")
	}

	var allWarnings []Finding
	for _, ref := range recipeResult.ComponentRefs {
		if err := ctx.Err(); err != nil {
			return allWarnings, aicrerrors.WrapCtxErr(err, aicrerrors.ErrCodeTimeout, "context cancelled during validation")
		}

		comp := componentRegistry.Get(ref.Name)
		if comp == nil {
			continue // Unknown component, skip
		}

		componentValidations := comp.GetValidations()
		if len(componentValidations) == 0 {
			continue // No validations configured
		}

		warnings, validationErrors := runValidations(ctx, ref.Name, componentValidations, recipeResult, bundlerConfig)
		allWarnings = append(allWarnings, warnings...)

		// First error is blocking, matching the bundler's historical behavior.
		if len(validationErrors) > 0 {
			return allWarnings, validationErrors[0]
		}
	}

	return allWarnings, nil
}
