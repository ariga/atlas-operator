// Copyright 2026 The Atlas Operator Authors.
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

// Command atlas-runner runs the Atlas CLI for one run of a resource. It is the
// entrypoint of the runner pods the operator starts in pod execution mode: it
// reads the run input the operator mounted, runs the Atlas CLI and reports the
// result to the operator over gRPC, authenticated with the client certificate
// of the run (mutual TLS).
package main

import (
	"context"
	"flag"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"github.com/ariga/atlas-operator/internal/controller"
)

// reportTimeout bounds how long the runner tries to report its result.
const reportTimeout = 2 * time.Minute

func main() {
	input := flag.String("input", "/atlas/input/run.json", "path to the input of the run")
	flag.Parse()
	logger := zap.New(zap.WriteTo(os.Stderr))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	code := run(log.IntoContext(ctx, logger), *input)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, input string) int {
	logger := log.FromContext(ctx)
	in, err := controller.ReadRunInput(input)
	if err != nil {
		// Without the input there is no address to report to: the operator reads
		// the error from the termination message of the pod.
		logger.Error(err, "unable to read the run input")
		return 1
	}
	out := controller.RunSchema(ctx, in, controller.NewRunnerAtlasExec)
	if out.Error != "" {
		logger.Error(nil, "the run failed", "error", out.Error)
	}
	// Keep reporting for a while even if the run was cancelled, as its changes
	// may already be applied.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reportTimeout)
	defer cancel()
	if err := controller.ReportRunResult(rctx, filepath.Dir(input), in.ResultsAddress, out); err != nil {
		logger.Error(err, "unable to report the result")
		return 1
	}
	logger.Info("reported the result of the run")
	if out.Error != "" {
		return 1
	}
	return 0
}
