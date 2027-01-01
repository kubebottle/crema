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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/partial"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// LoadLocalParentImage constructs a v1.Image backed directly by containerd's local
// ContentStore so commits avoid pulling multi-GB base layers from upstream registries.
// Returns an error if the image or any of its config/layer blobs are missing locally.
func LoadLocalParentImage(
	ctx context.Context,
	cli *containerd.Client,
	imageName string,
	platform v1.Platform,
) (v1.Image, error) {
	if cli == nil || imageName == "" {
		return nil, fmt.Errorf("image name and containerd client are required")
	}

	imgRec, err := cli.ImageService().Get(ctx, imageName)
	if err != nil {
		return nil, fmt.Errorf("lookup local image %q: %w", imageName, err)
	}
	cs := cli.ContentStore()
	manifestDesc, err := resolveLocalManifestDesc(ctx, cs, imgRec.Target, platform)
	if err != nil {
		return nil, err
	}

	rawManifest, err := content.ReadBlob(ctx, cs, manifestDesc)
	if err != nil {
		return nil, fmt.Errorf("read local manifest blob %s: %w", manifestDesc.Digest, err)
	}
	parsedManifest, err := v1.ParseManifest(bytes.NewReader(rawManifest))
	if err != nil {
		return nil, fmt.Errorf("parse local manifest %s: %w", manifestDesc.Digest, err)
	}

	cfgDesc := ocispec.Descriptor{
		MediaType: string(parsedManifest.Config.MediaType),
		Digest:    digest.Digest(parsedManifest.Config.Digest.String()),
		Size:      parsedManifest.Config.Size,
	}
	rawConfig, err := content.ReadBlob(ctx, cs, cfgDesc)
	if err != nil {
		return nil, fmt.Errorf("read local config blob %s: %w", cfgDesc.Digest, err)
	}

	layers := make([]v1.Layer, 0, len(parsedManifest.Layers))
	for _, ld := range parsedManifest.Layers {
		ociDesc := ocispec.Descriptor{
			MediaType: string(ld.MediaType),
			Digest:    digest.Digest(ld.Digest.String()),
			Size:      ld.Size,
		}
		if _, err := cs.Info(ctx, ociDesc.Digest); err != nil {
			return nil, fmt.Errorf("local layer blob %s missing: %w", ociDesc.Digest, err)
		}
		layers = append(layers, &localContentLayer{
			ctx:  ctx,
			cs:   cs,
			desc: ld,
			oci:  ociDesc,
		})
	}

	return &localContentImage{
		rawManifest: rawManifest,
		manifest:    parsedManifest,
		rawConfig:   rawConfig,
		layers:      layers,
	}, nil
}

func resolveLocalManifestDesc(
	ctx context.Context,
	cs content.Store,
	target ocispec.Descriptor,
	platform v1.Platform,
) (ocispec.Descriptor, error) {
	if !images.IsIndexType(target.MediaType) {
		return target, nil
	}
	rawIdx, err := content.ReadBlob(ctx, cs, target)
	if err != nil {
		return ocispec.Descriptor{}, fmt.Errorf("read local index %s: %w", target.Digest, err)
	}
	var idx ocispec.Index
	if err := json.Unmarshal(rawIdx, &idx); err != nil {
		return ocispec.Descriptor{}, fmt.Errorf("unmarshal local index %s: %w", target.Digest, err)
	}
	for _, m := range idx.Manifests {
		if m.Platform == nil {
			continue
		}
		if m.Platform.OS == platform.OS && m.Platform.Architecture == platform.Architecture {
			if platform.Variant == "" || m.Platform.Variant == "" || m.Platform.Variant == platform.Variant {
				return m, nil
			}
		}
	}
	return ocispec.Descriptor{}, fmt.Errorf("no local manifest matching %s/%s in index %s",
		platform.OS, platform.Architecture, target.Digest)
}

type localContentImage struct {
	rawManifest []byte
	manifest    *v1.Manifest
	rawConfig   []byte
	layers      []v1.Layer
}

func (i *localContentImage) Layers() ([]v1.Layer, error)         { return i.layers, nil }
func (i *localContentImage) MediaType() (types.MediaType, error) { return i.manifest.MediaType, nil }
func (i *localContentImage) Size() (int64, error)                { return int64(len(i.rawManifest)), nil }
func (i *localContentImage) ConfigName() (v1.Hash, error)        { return i.manifest.Config.Digest, nil }
func (i *localContentImage) ConfigFile() (*v1.ConfigFile, error) { return partial.ConfigFile(i) }
func (i *localContentImage) RawConfigFile() ([]byte, error)      { return i.rawConfig, nil }
func (i *localContentImage) Digest() (v1.Hash, error)            { return partial.Digest(i) }
func (i *localContentImage) Manifest() (*v1.Manifest, error)     { return i.manifest, nil }
func (i *localContentImage) RawManifest() ([]byte, error)        { return i.rawManifest, nil }
func (i *localContentImage) LayerByDigest(h v1.Hash) (v1.Layer, error) {
	for _, l := range i.layers {
		d, err := l.Digest()
		if err == nil && d == h {
			return l, nil
		}
	}
	return nil, fmt.Errorf("layer %s not found in local image", h)
}

func (i *localContentImage) LayerByDiffID(h v1.Hash) (v1.Layer, error) {
	cfg, err := i.ConfigFile()
	if err != nil {
		return nil, err
	}
	for idx, diffID := range cfg.RootFS.DiffIDs {
		if diffID == h && idx < len(i.layers) {
			return i.layers[idx], nil
		}
	}
	return nil, fmt.Errorf("diffID %s not found in local image", h)
}

type localContentLayer struct {
	ctx  context.Context
	cs   content.Store
	desc v1.Descriptor
	oci  ocispec.Descriptor
}

func (l *localContentLayer) Digest() (v1.Hash, error)            { return l.desc.Digest, nil }
func (l *localContentLayer) Size() (int64, error)                { return l.desc.Size, nil }
func (l *localContentLayer) MediaType() (types.MediaType, error) { return l.desc.MediaType, nil }
func (l *localContentLayer) DiffID() (v1.Hash, error) {
	return v1.Hash{}, fmt.Errorf("DiffID not computed directly for local content layer %s", l.desc.Digest)
}

func (l *localContentLayer) Compressed() (io.ReadCloser, error) {
	ra, err := l.cs.ReaderAt(l.ctx, l.oci)
	if err != nil {
		return nil, err
	}
	return &readerAtReadCloser{Reader: content.NewReader(ra), closer: ra}, nil
}

func (l *localContentLayer) Uncompressed() (io.ReadCloser, error) {
	return nil, fmt.Errorf("Uncompressed not supported directly for local content layer %s", l.desc.Digest)
}

type readerAtReadCloser struct {
	io.Reader
	closer io.Closer
}

func (r *readerAtReadCloser) Close() error { return r.closer.Close() }
