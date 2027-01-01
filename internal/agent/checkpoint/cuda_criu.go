/*
Copyright 2026 kubebottle.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package checkpoint

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

const (
	// PluginNameCUDACRIU identifies the NVIDIA cuda-checkpoint + CRIU backend.
	PluginNameCUDACRIU = "CUDACheckpoint"
	// DefaultCUDACheckpointBin is the default executable name for cuda-checkpoint.
	DefaultCUDACheckpointBin = "cuda-checkpoint"
	// DefaultCRIUBin is the default executable name for CRIU.
	DefaultCRIUBin = "criu"
)

// CUDACRIUOptions configures binary paths and the command runner for CUDACRIUCheckpointer.
type CUDACRIUOptions struct {
	CUDACheckpointBin string
	CRIUBin           string
	Runner            ExecRunner
}

// CUDACRIUCheckpointer implements NVIDIA's 4-step cuda-checkpoint + CRIU protocol:
//  1. cuda-checkpoint --action lock --pid <pid>
//  2. cuda-checkpoint --action checkpoint --pid <pid>
//  3. criu dump --tree <pid> --images-dir <dir> --shell-job --leave-stopped
//  4. Automatic cuda-checkpoint --action unlock --pid <pid> rollback on checkpoint/dump failure
type CUDACRIUCheckpointer struct {
	cudaBin string
	criuBin string
	runner  ExecRunner
}

// NewCUDACRIUCheckpointer constructs a CUDACRIUCheckpointer with sensible defaults.
func NewCUDACRIUCheckpointer(opts CUDACRIUOptions) *CUDACRIUCheckpointer {
	cudaBin := opts.CUDACheckpointBin
	if cudaBin == "" {
		cudaBin = DefaultCUDACheckpointBin
	}
	criuBin := opts.CRIUBin
	if criuBin == "" {
		criuBin = DefaultCRIUBin
	}
	runner := opts.Runner
	if runner == nil {
		runner = DefaultExecRunner{}
	}
	return &CUDACRIUCheckpointer{
		cudaBin: cudaBin,
		criuBin: criuBin,
		runner:  runner,
	}
}

// Name returns PluginNameCUDACRIU ("CUDACheckpoint").
func (c *CUDACRIUCheckpointer) Name() string {
	return PluginNameCUDACRIU
}

// Available probes whether both cuda-checkpoint and CRIU executables exist on the host.
func (c *CUDACRIUCheckpointer) Available(_ context.Context) error {
	if _, err := c.runner.LookPath(c.cudaBin); err != nil {
		return fmt.Errorf("cuda-checkpoint binary %q not available: %w", c.cudaBin, err)
	}
	if _, err := c.runner.LookPath(c.criuBin); err != nil {
		return fmt.Errorf("criu binary %q not available: %w", c.criuBin, err)
	}
	return nil
}

// LockAndCheckpoint executes lock -> checkpoint -> criu dump, rolling back with unlock on failure.
func (c *CUDACRIUCheckpointer) LockAndCheckpoint(ctx context.Context, req Request) (Result, error) {
	if err := validateRequest(req); err != nil {
		return Result{}, err
	}
	pidStr := strconv.Itoa(req.PID)

	if err := c.run(ctx, c.cudaBin, "--action", "lock", "--pid", pidStr); err != nil {
		return Result{}, fmt.Errorf("cuda-checkpoint lock pid %d: %w", req.PID, err)
	}

	if err := c.run(ctx, c.cudaBin, "--action", "checkpoint", "--pid", pidStr); err != nil {
		unlockErr := c.unlockRollback(ctx, pidStr)
		return Result{}, errors.Join(
			fmt.Errorf("cuda-checkpoint checkpoint pid %d: %w", req.PID, err),
			unlockErr,
		)
	}

	dumpArgs := []string{"dump", "--tree", pidStr, "--images-dir", req.ImagesDir, "--shell-job", "--leave-stopped"}
	dumpArgs = append(dumpArgs, req.ExtraArgs...)
	if err := c.run(ctx, c.criuBin, dumpArgs...); err != nil {
		unlockErr := c.unlockRollback(ctx, pidStr)
		return Result{}, errors.Join(
			fmt.Errorf("criu dump pid %d: %w", req.PID, err),
			unlockErr,
		)
	}

	return Result{
		Method:       PluginNameCUDACRIU,
		ImagesDir:    req.ImagesDir,
		Locked:       true,
		Checkpointed: true,
		Metadata: map[string]string{
			"pid": pidStr,
		},
	}, nil
}

// RestoreAndUnlock executes criu restore -> cuda-checkpoint restore -> cuda-checkpoint unlock.
func (c *CUDACRIUCheckpointer) RestoreAndUnlock(ctx context.Context, req Request) error {
	if err := validateRequest(req); err != nil {
		return err
	}
	pidStr := strconv.Itoa(req.PID)

	restoreArgs := []string{"restore", "--images-dir", req.ImagesDir, "--shell-job"}
	restoreArgs = append(restoreArgs, req.ExtraArgs...)
	if err := c.run(ctx, c.criuBin, restoreArgs...); err != nil {
		return fmt.Errorf("criu restore %s: %w", req.ImagesDir, err)
	}
	if err := c.run(ctx, c.cudaBin, "--action", "restore", "--pid", pidStr); err != nil {
		return fmt.Errorf("cuda-checkpoint restore pid %d: %w", req.PID, err)
	}
	if err := c.run(ctx, c.cudaBin, "--action", "unlock", "--pid", pidStr); err != nil {
		return fmt.Errorf("cuda-checkpoint unlock pid %d: %w", req.PID, err)
	}
	return nil
}

func (c *CUDACRIUCheckpointer) unlockRollback(ctx context.Context, pidStr string) error {
	rbCtx := context.WithoutCancel(ctx)
	if err := c.run(rbCtx, c.cudaBin, "--action", "unlock", "--pid", pidStr); err != nil {
		return fmt.Errorf("rollback cuda-checkpoint unlock pid %s: %w", pidStr, err)
	}
	return nil
}

func (c *CUDACRIUCheckpointer) run(ctx context.Context, bin string, args ...string) error {
	out, err := c.runner.Run(ctx, bin, args...)
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}

func validateRequest(req Request) error {
	if req.PID <= 0 {
		return fmt.Errorf("invalid PID %d: must be > 0", req.PID)
	}
	if strings.TrimSpace(req.ImagesDir) == "" {
		return errors.New("imagesDir must not be empty")
	}
	return nil
}
