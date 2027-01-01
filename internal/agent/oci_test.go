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

package agent

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/identity"
)

func buildRichTestTar(t *testing.T, entries []tar.Header, bodies map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for i := range entries {
		hdr := entries[i]
		body := bodies[hdr.Name]
		if hdr.Typeflag == 0 {
			hdr.Typeflag = tar.TypeReg
		}
		if hdr.Typeflag == tar.TypeReg {
			hdr.Size = int64(len(body))
		}
		if hdr.Mode == 0 {
			hdr.Mode = 0o644
		}
		if err := tw.WriteHeader(&hdr); err != nil {
			t.Fatalf("write header %s: %v", hdr.Name, err)
		}
		if hdr.Typeflag == tar.TypeReg && len(body) > 0 {
			if _, err := tw.Write([]byte(body)); err != nil {
				t.Fatalf("write body %s: %v", hdr.Name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	return buf.Bytes()
}

func TestBuildDeltaLayerAndPushIncrementalImage(t *testing.T) {
	srv := httptest.NewServer(registry.New())
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}
	regHost := u.Host

	baseTar := buildTestTar(t, []struct {
		name     string
		body     string
		typeflag byte
	}{
		{name: "etc/hello.txt", body: "hello base\n"},
	})
	baseLayer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(baseTar)), nil
	})
	if err != nil {
		t.Fatalf("create base layer: %v", err)
	}
	baseImg, err := mutate.AppendLayers(empty.Image, baseLayer)
	if err != nil {
		t.Fatalf("append base layer: %v", err)
	}
	baseCfg, err := baseImg.ConfigFile()
	if err != nil {
		t.Fatalf("base config: %v", err)
	}
	chainDigests := make([]digest.Digest, 0, len(baseCfg.RootFS.DiffIDs))
	for _, h := range baseCfg.RootFS.DiffIDs {
		chainDigests = append(chainDigests, digest.Digest(h.String()))
	}
	expectedChainID := identity.ChainID(chainDigests).String()

	baseRefStr := regHost + "/base/ubuntu:22.04"
	baseRef, err := name.ParseReference(baseRefStr, name.Insecure)
	if err != nil {
		t.Fatalf("parse base ref: %v", err)
	}
	if err := remote.Write(baseRef, baseImg); err != nil {
		t.Fatalf("write base image: %v", err)
	}

	deltaTar := buildTestTar(t, []struct {
		name     string
		body     string
		typeflag byte
	}{
		{name: "root/.bashrc", body: "alias ll='ls -la'\n"},
		{name: "etc/.wh.hello.txt"},
	})
	deltaLayer, stats, err := BuildDeltaLayer(bytes.NewReader(deltaTar), CompressionZstd)
	if err != nil {
		t.Fatalf("BuildDeltaLayer error: %v", err)
	}
	defer func() { _ = deltaLayer.Cleanup() }()

	if stats.Changed != 1 || stats.Deleted != 1 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	mt, err := deltaLayer.MediaType()
	if err != nil || mt != types.OCILayerZStd {
		t.Fatalf("expected OCILayerZStd, got %v (err=%v)", mt, err)
	}

	// Wrong ChainID must fail loudly.
	targetRepo := regHost + "/workspaces/default/ws"
	if _, err := PushIncrementalImage(context.Background(), PushOptions{
		ParentImageRef:        baseRefStr,
		TargetRepository:      targetRepo,
		TargetTag:             "rev-1-abc",
		PlainHTTP:             true,
		ExpectedParentChainID: "sha256:0000000000000000000000000000000000000000000000000000000000000000",
	}, deltaLayer); err == nil {
		t.Fatalf("expected ChainID mismatch error")
	}

	// Matching ChainID succeeds and writes annotations + history.
	opts := PushOptions{
		ParentImageRef:        baseRefStr,
		TargetRepository:      targetRepo,
		TargetTag:             "rev-1-abc",
		PlainHTTP:             true,
		ExpectedParentChainID: expectedChainID,
		Annotations: map[string]string{
			AnnotationSnapshotUID: "snap-uid-1",
		},
		HistoryComment: "crema rev-1",
	}
	res, err := PushIncrementalImage(context.Background(), opts, deltaLayer)
	if err != nil {
		t.Fatalf("PushIncrementalImage error: %v", err)
	}
	if res.Reused || res.ImageDigest == "" || res.LayerDigest == "" || res.LayerSizeBytes <= 0 {
		t.Fatalf("invalid push result: %+v", res)
	}

	// Idempotent retry with matching snapshot UID reuses published digest.
	res2, err := PushIncrementalImage(context.Background(), opts, deltaLayer)
	if err != nil {
		t.Fatalf("second PushIncrementalImage error: %v", err)
	}
	if !res2.Reused || res2.ImageDigest != res.ImageDigest {
		t.Fatalf("expected idempotent reuse of %s, got %+v", res.ImageDigest, res2)
	}
}

func TestBuildDeltaLayerCorruptTarDoesNotDeadlock(t *testing.T) {
	garbage := bytes.Repeat([]byte("X"), 64*1024)
	done := make(chan error, 1)
	go func() {
		_, _, err := BuildDeltaLayer(bytes.NewReader(garbage), CompressionZstd)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatalf("expected error for corrupt tar input")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("BuildDeltaLayer deadlocked on corrupt tar input")
	}
}

func TestBuildFilteredDeltaLayerStripsMountsAndNvidiaArtifacts(t *testing.T) {
	raw := buildRichTestTar(t, []tar.Header{
		{Name: "etc/resolv.conf"},
		{Name: "product_uuid"},
		{Name: "run/secrets/kubernetes.io/serviceaccount/token"},
		{Name: "data/large.bin"},
		{Name: "usr/lib/x86_64-linux-gnu/libcuda.so.1"},
		{Name: "usr/lib/x86_64-linux-gnu/libcuda.so", Typeflag: tar.TypeSymlink, Linkname: "libcuda.so.1"},
		{Name: "root/keep.txt"},
		{Name: "etc/.wh.motd"},
	}, map[string]string{
		"etc/resolv.conf": "",
		"product_uuid":    "1234",
		"run/secrets/kubernetes.io/serviceaccount/token": "secret",
		"data/large.bin":                        "vol-data",
		"usr/lib/x86_64-linux-gnu/libcuda.so.1": "",
		"root/keep.txt":                         "hello",
		"etc/.wh.motd":                          "",
	})
	layer, stats, err := BuildFilteredDeltaLayer(bytes.NewReader(raw), CompressionZstd, TarFilterOptions{
		MountDestinations:     []string{"/data"},
		StripRuntimeArtifacts: true,
	})
	if err != nil {
		t.Fatalf("BuildFilteredDeltaLayer error: %v", err)
	}
	defer func() { _ = layer.Cleanup() }()
	if stats.Changed != 1 || stats.Deleted != 1 {
		t.Fatalf("expected only keep.txt and .wh.motd, got %+v", stats)
	}
	if layer.FilteredCount() != 6 {
		t.Fatalf("expected 6 filtered entries, got %d", layer.FilteredCount())
	}
}

func TestPushIncrementalImageResolvesRequestedPlatform(t *testing.T) {
	srv := httptest.NewServer(registry.New())
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}
	regHost := u.Host

	makeArchImg := func(arch string) v1.Image {
		cfg := v1.ConfigFile{
			OS:           "linux",
			Architecture: arch,
			RootFS:       v1.RootFS{Type: "layers"},
		}
		img, err := mutate.ConfigFile(empty.Image, &cfg)
		if err != nil {
			t.Fatalf("mutate config %s: %v", arch, err)
		}
		return img
	}

	idx := mutate.AppendManifests(empty.Index,
		mutate.IndexAddendum{
			Add: makeArchImg("amd64"),
			Descriptor: v1.Descriptor{
				Platform: &v1.Platform{OS: "linux", Architecture: "amd64"},
			},
		},
		mutate.IndexAddendum{
			Add: makeArchImg("arm64"),
			Descriptor: v1.Descriptor{
				Platform: &v1.Platform{OS: "linux", Architecture: "arm64"},
			},
		},
	)
	baseRefStr := regHost + "/base/multi:latest"
	baseRef, err := name.ParseReference(baseRefStr, name.Insecure)
	if err != nil {
		t.Fatalf("parse base ref: %v", err)
	}
	if err := remote.WriteIndex(baseRef, idx); err != nil {
		t.Fatalf("write index: %v", err)
	}

	deltaTar := buildTestTar(t, []struct {
		name     string
		body     string
		typeflag byte
	}{
		{name: "root/arch.txt", body: "arm64\n"},
	})
	layer, _, err := BuildDeltaLayer(bytes.NewReader(deltaTar), CompressionZstd)
	if err != nil {
		t.Fatalf("BuildDeltaLayer: %v", err)
	}
	defer func() { _ = layer.Cleanup() }()

	res, err := PushIncrementalImage(context.Background(), PushOptions{
		ParentImageRef:   baseRefStr,
		TargetRepository: regHost + "/workspaces/default/multi",
		TargetTag:        "rev-1",
		PlainHTTP:        true,
		Platform:         &v1.Platform{OS: "linux", Architecture: "arm64"},
	}, layer)
	if err != nil {
		t.Fatalf("PushIncrementalImage arm64: %v", err)
	}
	pushedRef, _ := name.ParseReference(res.ImageRef, name.Insecure)
	pushedImg, err := remote.Image(pushedRef)
	if err != nil {
		t.Fatalf("fetch pushed img: %v", err)
	}
	cfg, err := pushedImg.ConfigFile()
	if err != nil {
		t.Fatalf("pushed cfg: %v", err)
	}
	if cfg.Architecture != "arm64" {
		t.Fatalf("expected arm64 image, got %s", cfg.Architecture)
	}
}

func TestBuildMergedKeychain(t *testing.T) {
	base := []byte(`{"auths":{"nvcr.io":{"username":"$oauthtoken","password":"nv-secret"}}}`)
	target := []byte(`{"auths":{"registry.internal":{"username":"crema","password":"reg-secret"}}}`)
	kc, err := buildMergedKeychain(target, [][]byte{base})
	if err != nil {
		t.Fatalf("buildMergedKeychain error: %v", err)
	}

	nvReg, _ := name.NewRegistry("nvcr.io")
	nvAuth, err := kc.Resolve(nvReg)
	if err != nil {
		t.Fatalf("resolve nvcr.io: %v", err)
	}
	nvCfg, err := nvAuth.Authorization()
	if err != nil || nvCfg.Password != "nv-secret" {
		t.Fatalf("unexpected nvcr auth: %+v (err=%v)", nvCfg, err)
	}

	tgtReg, _ := name.NewRegistry("registry.internal")
	tgtAuth, err := kc.Resolve(tgtReg)
	if err != nil {
		t.Fatalf("resolve registry.internal: %v", err)
	}
	tgtCfg, err := tgtAuth.Authorization()
	if err != nil || tgtCfg.Password != "reg-secret" {
		t.Fatalf("unexpected target auth: %+v (err=%v)", tgtCfg, err)
	}

	anonReg, _ := name.NewRegistry("docker.io")
	anonAuth, err := kc.Resolve(anonReg)
	if err != nil || anonAuth != authn.Anonymous {
		t.Fatalf("expected anonymous for unknown registry, got %v (err=%v)", anonAuth, err)
	}
}

func TestCheckDiskSpace(t *testing.T) {
	dir := t.TempDir()
	if err := CheckDiskSpace(dir, 1); err != nil {
		t.Fatalf("expected 1 byte free to pass, got %v", err)
	}
	if err := CheckDiskSpace(dir, ^uint64(0)); err == nil {
		t.Fatalf("expected impossible free byte requirement to fail")
	}
}

func TestTwoPhaseStagedPublish(t *testing.T) {
	srv := httptest.NewServer(registry.New())
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}
	regHost := u.Host

	baseLayer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(buildTestTar(t, []struct {
			name     string
			body     string
			typeflag byte
		}{{name: "etc/base.txt", body: "base\n"}}))), nil
	})
	if err != nil {
		t.Fatalf("base layer: %v", err)
	}
	baseImg, err := mutate.AppendLayers(empty.Image, baseLayer)
	if err != nil {
		t.Fatalf("base img: %v", err)
	}
	baseRefStr := regHost + "/base/app:1"
	baseRef, _ := name.ParseReference(baseRefStr, name.Insecure)
	if err := remote.Write(baseRef, baseImg); err != nil {
		t.Fatalf("write base: %v", err)
	}

	stagingDir := t.TempDir()
	deltaTar := buildTestTar(t, []struct {
		name     string
		body     string
		typeflag byte
	}{{name: "root/staged.txt", body: "ok\n"}})
	layer, stats, err := BuildFilteredDeltaLayerToDir(
		bytes.NewReader(deltaTar), CompressionZstd, TarFilterOptions{}, stagingDir, "snap-1.layer")
	if err != nil {
		t.Fatalf("BuildFilteredDeltaLayerToDir: %v", err)
	}
	dHash, _ := layer.Digest()
	diffHash, _ := layer.DiffID()
	mt, _ := layer.MediaType()
	sz, _ := layer.Size()
	meta := StagedLayerMeta{
		Digest:               dHash.String(),
		DiffID:               diffHash.String(),
		Size:                 sz,
		MediaType:            string(mt),
		Compression:          CompressionZstd,
		DiffSummary:          stats.String(),
		EffectiveParentImage: baseRefStr,
	}
	layerPath := filepath.Join(stagingDir, "snap-1.layer")
	if err := writeStagedMeta(layerPath+".json", meta); err != nil {
		t.Fatalf("writeStagedMeta: %v", err)
	}

	// Simulate Phase 2 reloading strictly from staging disk artifacts.
	reloadedMeta, err := readStagedMeta(layerPath + ".json")
	if err != nil {
		t.Fatalf("readStagedMeta: %v", err)
	}
	reloaded, err := LoadStagedDeltaLayer(layerPath, reloadedMeta)
	if err != nil {
		t.Fatalf("LoadStagedDeltaLayer: %v", err)
	}
	defer func() { _ = reloaded.Cleanup() }()
	res, err := PushIncrementalImage(context.Background(), PushOptions{
		ParentImageRef:   reloadedMeta.EffectiveParentImage,
		TargetRepository: regHost + "/workspaces/default/staged",
		TargetTag:        "rev-1",
		PlainHTTP:        true,
	}, reloaded)
	if err != nil {
		t.Fatalf("PushIncrementalImage from staged: %v", err)
	}
	if _, err := os.Stat(layerPath); err != nil {
		t.Fatalf("expected staged file present before explicit cleanup: %v", err)
	}
	if res.ImageDigest == "" {
		t.Fatalf("expected non-empty digest")
	}
}
