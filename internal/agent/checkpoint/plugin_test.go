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
	"reflect"
	"strings"
	"testing"
)

type recordedCall struct {
	bin  string
	args []string
}

type mockExecRunner struct {
	calls    []recordedCall
	lookPath map[string]error
	runFn    func(call recordedCall) ([]byte, error)
}

func (m *mockExecRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	c := recordedCall{bin: name, args: append([]string(nil), args...)}
	m.calls = append(m.calls, c)
	if m.runFn != nil {
		return m.runFn(c)
	}
	return nil, nil
}

func (m *mockExecRunner) LookPath(file string) (string, error) {
	if m.lookPath != nil {
		if err, ok := m.lookPath[file]; ok {
			if err != nil {
				return "", err
			}
		}
	}
	return "/usr/bin/" + file, nil
}

func TestCUDACRIULockAndCheckpointSequence(t *testing.T) {
	runner := &mockExecRunner{}
	cp := NewCUDACRIUCheckpointer(CUDACRIUOptions{Runner: runner})

	res, err := cp.LockAndCheckpoint(context.Background(), Request{
		PID:       4242,
		ImagesDir: "/var/lib/crema/ckpt/ws-1",
	})
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
	if res.Method != PluginNameCUDACRIU || !res.Locked || !res.Checkpointed {
		t.Fatalf("unexpected result: %+v", res)
	}

	want := []recordedCall{
		{bin: "cuda-checkpoint", args: []string{"--action", "lock", "--pid", "4242"}},
		{bin: "cuda-checkpoint", args: []string{"--action", "checkpoint", "--pid", "4242"}},
		{bin: "criu", args: []string{"dump", "--tree", "4242", "--images-dir", "/var/lib/crema/ckpt/ws-1", "--shell-job", "--leave-stopped"}},
	}
	if !reflect.DeepEqual(runner.calls, want) {
		t.Fatalf("calls mismatch:\ngot:  %+v\nwant: %+v", runner.calls, want)
	}
}

func TestCUDACRIUUnlockRollbackOnCheckpointFailure(t *testing.T) {
	runner := &mockExecRunner{
		runFn: func(c recordedCall) ([]byte, error) {
			if c.bin == "cuda-checkpoint" && len(c.args) >= 2 && c.args[1] == "checkpoint" {
				return []byte("driver busy"), errors.New("exit status 1")
			}
			return nil, nil
		},
	}
	cp := NewCUDACRIUCheckpointer(CUDACRIUOptions{Runner: runner})

	_, err := cp.LockAndCheckpoint(context.Background(), Request{
		PID:       1001,
		ImagesDir: "/tmp/ckpt",
	})
	if err == nil || !strings.Contains(err.Error(), "driver busy") {
		t.Fatalf("expected checkpoint error with output, got %v", err)
	}

	want := []recordedCall{
		{bin: "cuda-checkpoint", args: []string{"--action", "lock", "--pid", "1001"}},
		{bin: "cuda-checkpoint", args: []string{"--action", "checkpoint", "--pid", "1001"}},
		{bin: "cuda-checkpoint", args: []string{"--action", "unlock", "--pid", "1001"}},
	}
	if !reflect.DeepEqual(runner.calls, want) {
		t.Fatalf("rollback calls mismatch:\ngot:  %+v\nwant: %+v", runner.calls, want)
	}
}

func TestCUDACRIUUnlockRollbackOnDumpFailure(t *testing.T) {
	runner := &mockExecRunner{
		runFn: func(c recordedCall) ([]byte, error) {
			if c.bin == "criu" && len(c.args) >= 1 && c.args[0] == "dump" {
				return []byte("criu dump failed"), errors.New("exit status 2")
			}
			return nil, nil
		},
	}
	cp := NewCUDACRIUCheckpointer(CUDACRIUOptions{Runner: runner})

	_, err := cp.LockAndCheckpoint(context.Background(), Request{
		PID:       2002,
		ImagesDir: "/tmp/ckpt2",
	})
	if err == nil || !strings.Contains(err.Error(), "criu dump failed") {
		t.Fatalf("expected criu dump error, got %v", err)
	}

	want := []recordedCall{
		{bin: "cuda-checkpoint", args: []string{"--action", "lock", "--pid", "2002"}},
		{bin: "cuda-checkpoint", args: []string{"--action", "checkpoint", "--pid", "2002"}},
		{bin: "criu", args: []string{"dump", "--tree", "2002", "--images-dir", "/tmp/ckpt2", "--shell-job", "--leave-stopped"}},
		{bin: "cuda-checkpoint", args: []string{"--action", "unlock", "--pid", "2002"}},
	}
	if !reflect.DeepEqual(runner.calls, want) {
		t.Fatalf("rollback calls mismatch:\ngot:  %+v\nwant: %+v", runner.calls, want)
	}
}

func TestCUDACRIURestoreAndUnlockSequence(t *testing.T) {
	runner := &mockExecRunner{}
	cp := NewCUDACRIUCheckpointer(CUDACRIUOptions{Runner: runner})

	if err := cp.RestoreAndUnlock(context.Background(), Request{
		PID:       5555,
		ImagesDir: "/var/lib/crema/ckpt/ws-restore",
	}); err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}

	want := []recordedCall{
		{bin: "criu", args: []string{"restore", "--images-dir", "/var/lib/crema/ckpt/ws-restore", "--shell-job"}},
		{bin: "cuda-checkpoint", args: []string{"--action", "restore", "--pid", "5555"}},
		{bin: "cuda-checkpoint", args: []string{"--action", "unlock", "--pid", "5555"}},
	}
	if !reflect.DeepEqual(runner.calls, want) {
		t.Fatalf("restore calls mismatch:\ngot:  %+v\nwant: %+v", runner.calls, want)
	}
}

func TestCUDACRIUAvailableProbe(t *testing.T) {
	okRunner := &mockExecRunner{}
	if err := NewCUDACRIUCheckpointer(CUDACRIUOptions{Runner: okRunner}).Available(context.Background()); err != nil {
		t.Fatalf("expected available, got %v", err)
	}

	missingCUDA := &mockExecRunner{
		lookPath: map[string]error{"cuda-checkpoint": errors.New("not found")},
	}
	if err := NewCUDACRIUCheckpointer(CUDACRIUOptions{Runner: missingCUDA}).Available(context.Background()); err == nil {
		t.Fatalf("expected error when cuda-checkpoint is missing")
	}

	missingCRIU := &mockExecRunner{
		lookPath: map[string]error{"criu": errors.New("not found")},
	}
	if err := NewCUDACRIUCheckpointer(CUDACRIUOptions{Runner: missingCRIU}).Available(context.Background()); err == nil {
		t.Fatalf("expected error when criu is missing")
	}
}

func TestRegistry(t *testing.T) {
	reg := NewRegistry()
	cp := NewCUDACRIUCheckpointer(CUDACRIUOptions{Runner: &mockExecRunner{}})
	reg.Register(cp)

	got, ok := reg.Get(PluginNameCUDACRIU)
	if !ok || got.Name() != PluginNameCUDACRIU {
		t.Fatalf("expected registered plugin %q", PluginNameCUDACRIU)
	}
	if names := reg.Names(); !reflect.DeepEqual(names, []string{PluginNameCUDACRIU}) {
		t.Fatalf("unexpected names: %v", names)
	}
}
