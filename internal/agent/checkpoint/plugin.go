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
	"os/exec"
	"sort"
	"sync"
)

// Request describes a target process and image directory for checkpoint/restore operations.
type Request struct {
	PID           int
	ImagesDir     string
	ContainerID   string
	WorkspaceName string
	Namespace     string
	SnapshotName  string
	ExtraArgs     []string
}

// Result reports the outcome of a LockAndCheckpoint call.
type Result struct {
	Method       string
	ImagesDir    string
	Locked       bool
	Checkpointed bool
	Metadata     map[string]string
}

// ProcessCheckpointer defines a pluggable GPU/process checkpointing backend
// (such as NVIDIA cuda-checkpoint paired with CRIU).
type ProcessCheckpointer interface {
	// Name returns the unique identifier for this checkpointer (e.g. "CUDACheckpoint").
	Name() string
	// Available probes whether required host binaries/capabilities are present.
	Available(ctx context.Context) error
	// LockAndCheckpoint locks GPU state, checkpoints CUDA context, and dumps the process tree.
	LockAndCheckpoint(ctx context.Context, req Request) (Result, error)
	// RestoreAndUnlock restores the dumped process tree, restores CUDA state, and unlocks GPU execution.
	RestoreAndUnlock(ctx context.Context, req Request) error
}

// ExecRunner abstracts command execution and binary lookup for deterministic unit tests.
type ExecRunner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
	LookPath(file string) (string, error)
}

// DefaultExecRunner executes commands using the host OS via os/exec.
type DefaultExecRunner struct{}

// Run executes name with args and returns combined stdout/stderr output.
func (DefaultExecRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

// LookPath resolves an executable on PATH (or verifies an explicit file path).
func (DefaultExecRunner) LookPath(file string) (string, error) {
	return exec.LookPath(file)
}

// Registry stores named ProcessCheckpointer plugins in a concurrency-safe map.
type Registry struct {
	mu      sync.RWMutex
	plugins map[string]ProcessCheckpointer
}

// NewRegistry returns an empty checkpointer Registry.
func NewRegistry() *Registry {
	return &Registry{
		plugins: make(map[string]ProcessCheckpointer),
	}
}

// Register adds or replaces a ProcessCheckpointer keyed by its Name().
func (r *Registry) Register(p ProcessCheckpointer) {
	if p == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.plugins[p.Name()] = p
}

// Get retrieves a registered ProcessCheckpointer by name.
func (r *Registry) Get(name string) (ProcessCheckpointer, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.plugins[name]
	return p, ok
}

// Names returns all registered plugin names in sorted order.
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.plugins))
	for name := range r.plugins {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
