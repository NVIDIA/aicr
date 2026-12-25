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
	stderrors "errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/urfave/cli/v3"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/serializer"
)

// rejectOutputOverInput rejects an --output that names the same file as input,
// which writing the report would destroy. Files are compared by identity, so a
// symlink or hard link to input is rejected too.
func rejectOutputOverInput(cmd *cli.Command, input string) error {
	output := serializerOutputPath(cmd.String(flagOutput))
	if output == "" || input == "" {
		return nil
	}
	outputInfo, err := os.Stat(output)
	if err != nil {
		return nil //nolint:nilerr // no existing file to overwrite; the write reports any other problem
	}
	inputInfo, err := os.Stat(input)
	if err != nil {
		return nil //nolint:nilerr // reading the input reports it
	}
	if os.SameFile(outputInfo, inputInfo) {
		return errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("--output %q is the input file %q; choose another path", output, input))
	}
	return nil
}

// writeReport writes a command's report to the --output destination, or to the
// command's writer when --output is unset or names stdout. render produces the
// report for a file or stdout. A ConfigMap stores data instead, and only as
// JSON or YAML; any other format is rejected.
//
// The error is named so a failed Close, which can lose data, is reported.
func writeReport(ctx context.Context, cmd *cli.Command, format serializer.Format, data any, render func(io.Writer) error) (err error) {
	output := strings.TrimSpace(cmd.String(flagOutput))

	if strings.HasPrefix(output, serializer.ConfigMapURIScheme) {
		if format != serializer.FormatJSON && format != serializer.FormatYAML {
			return errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("%s output does not support ConfigMap destinations", format))
		}
		ser, serErr := serializer.NewFileWriterOrStdoutWithKubeconfig(format, output, cmd.String("kubeconfig"))
		if serErr != nil {
			return serErr
		}
		return ser.Serialize(ctx, data)
	}

	if output == "" || output == serializer.StdoutURI {
		return render(cmd.Root().Writer)
	}

	f, createErr := os.Create(output) //nolint:gosec // operator-supplied destination
	if createErr != nil {
		return errors.Wrap(errors.ErrCodeInternal, "failed to create output file", createErr)
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			err = stderrors.Join(err, errors.Wrap(errors.ErrCodeInternal, "failed to close output file", closeErr))
		}
	}()
	return render(f)
}
