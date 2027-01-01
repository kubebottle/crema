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
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/klauspost/compress/zstd"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/identity"
)

const (
	CompressionZstd = "zstd"
	CompressionGzip = "gzip"

	// AnnotationSnapshotUID enables idempotent retries by tagging published manifests.
	AnnotationSnapshotUID  = "crema.kubebottle.io/snapshot-uid"
	AnnotationWorkspaceUID = "crema.kubebottle.io/workspace-uid"
	AnnotationRevision     = "crema.kubebottle.io/revision"
	AnnotationParentDigest = "crema.kubebottle.io/parent-digest"
)

// TarFilterOptions controls runtime-injected file stripping when building delta layers.
type TarFilterOptions struct {
	// MountDestinations lists container OCI mount target paths (e.g. /etc/resolv.conf, /data).
	// Entries matching a mount path or underneath it are excluded from the delta layer.
	MountDestinations []string
	// StripRuntimeArtifacts removes kind/host runtime placeholders (product_uuid) and
	// 0-byte NVIDIA driver library placeholders injected by legacy/CDI hooks.
	StripRuntimeArtifacts bool
}

// DeltaLayer implements v1.Layer backed by a compressed temporary file on disk.
type DeltaLayer struct {
	path        string
	digest      v1.Hash
	diffID      v1.Hash
	size        int64
	mediaType   types.MediaType
	compression string
	filtered    int
}

func (l *DeltaLayer) Digest() (v1.Hash, error) { return l.digest, nil }
func (l *DeltaLayer) DiffID() (v1.Hash, error) { return l.diffID, nil }
func (l *DeltaLayer) Size() (int64, error)     { return l.size, nil }
func (l *DeltaLayer) MediaType() (types.MediaType, error) {
	return l.mediaType, nil
}
func (l *DeltaLayer) FilteredCount() int { return l.filtered }

func (l *DeltaLayer) Compressed() (io.ReadCloser, error) {
	return os.Open(l.path)
}

func (l *DeltaLayer) Uncompressed() (io.ReadCloser, error) {
	f, err := os.Open(l.path)
	if err != nil {
		return nil, err
	}
	switch l.compression {
	case CompressionGzip:
		gr, err := gzip.NewReader(f)
		if err != nil {
			_ = f.Close()
			return nil, err
		}
		return &compositeReadCloser{Reader: gr, closers: []io.Closer{gr, f}}, nil
	default:
		zr, err := zstd.NewReader(f)
		if err != nil {
			_ = f.Close()
			return nil, err
		}
		return &compositeReadCloser{Reader: zr, closers: []io.Closer{zr.IOReadCloser(), f}}, nil
	}
}

// Cleanup removes the backing temporary file.
func (l *DeltaLayer) Cleanup() error {
	if l == nil || l.path == "" {
		return nil
	}
	return os.Remove(l.path)
}

type compositeReadCloser struct {
	io.Reader
	closers []io.Closer
}

func (c *compositeReadCloser) Close() error {
	var firstErr error
	for _, cl := range c.closers {
		if err := cl.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

type countingWriter struct {
	n int64
}

func (w *countingWriter) Write(p []byte) (int, error) {
	w.n += int64(len(p))
	return len(p), nil
}

// BuildDeltaLayer compresses an uncompressed tar stream without filtering.
func BuildDeltaLayer(r io.Reader, compression string) (*DeltaLayer, DiffStats, error) {
	return BuildFilteredDeltaLayer(r, compression, TarFilterOptions{})
}

// StagedLayerMeta holds the sidecar metadata persisted next to a captured delta layer
// so Phase 2 (PublishStaged) can push cleanly even after the agent restarts or the Pod is deleted.
type StagedLayerMeta struct {
	Digest                string `json:"digest"`
	DiffID                string `json:"diffID"`
	Size                  int64  `json:"size"`
	MediaType             string `json:"mediaType"`
	Compression           string `json:"compression"`
	DiffSummary           string `json:"diffSummary"`
	FilteredCount         int    `json:"filteredCount"`
	EffectiveParentImage  string `json:"effectiveParentImage"`
	ExpectedParentChainID string `json:"expectedParentChainID"`
	ObservedBaseChainID   string `json:"observedBaseChainID"`
	Rebased               bool   `json:"rebased"`
}

// LoadStagedDeltaLayer restores a DeltaLayer handle from a previously staged file.
func LoadStagedDeltaLayer(layerPath string, meta StagedLayerMeta) (*DeltaLayer, error) {
	digestHash, err := v1.NewHash(meta.Digest)
	if err != nil {
		return nil, fmt.Errorf("parse staged layer digest %q: %w", meta.Digest, err)
	}
	diffHash, err := v1.NewHash(meta.DiffID)
	if err != nil {
		return nil, fmt.Errorf("parse staged layer diffID %q: %w", meta.DiffID, err)
	}
	return &DeltaLayer{
		path:        layerPath,
		digest:      digestHash,
		diffID:      diffHash,
		size:        meta.Size,
		mediaType:   types.MediaType(meta.MediaType),
		compression: meta.Compression,
		filtered:    meta.FilteredCount,
	}, nil
}

// BuildFilteredDeltaLayer reads an uncompressed tar from r, strips runtime-injected
// mounts and driver placeholder artifacts according to filter, extracts DiffStats,
// and compresses the filtered tar into a temp file backed v1.Layer.
func BuildFilteredDeltaLayer(r io.Reader, compression string, filter TarFilterOptions) (*DeltaLayer, DiffStats, error) {
	return BuildFilteredDeltaLayerToDir(r, compression, filter, "", "")
}

// BuildFilteredDeltaLayerToDir behaves like BuildFilteredDeltaLayer while writing
// the compressed layer to dir (and fixed fileName when non-empty) for durable staging.
func BuildFilteredDeltaLayerToDir(
	r io.Reader,
	compression string,
	filter TarFilterOptions,
	dir, fileName string,
) (*DeltaLayer, DiffStats, error) {
	if compression == "" {
		compression = CompressionZstd
	}
	if compression != CompressionZstd && compression != CompressionGzip {
		return nil, DiffStats{}, fmt.Errorf("unsupported compression %q", compression)
	}

	var (
		tmpFile *os.File
		err     error
	)
	if dir != "" && fileName != "" {
		if err = os.MkdirAll(dir, 0o755); err != nil {
			return nil, DiffStats{}, fmt.Errorf("create staging dir %s: %w", dir, err)
		}
		tmpFile, err = os.Create(filepath.Join(dir, fileName))
	} else {
		tmpFile, err = os.CreateTemp(dir, "crema-delta-*.layer")
	}
	if err != nil {
		return nil, DiffStats{}, fmt.Errorf("create temp layer file: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanupOnErr := true
	defer func() {
		_ = tmpFile.Close()
		if cleanupOnErr {
			_ = os.Remove(tmpPath)
		}
	}()

	uncompressedHash := sha256.New()
	compressedHash := sha256.New()
	compressedCounter := &countingWriter{}
	compressedSink := io.MultiWriter(tmpFile, compressedHash, compressedCounter)

	compWriter, mediaType, err := newCompressionWriter(compression, compressedSink)
	if err != nil {
		return nil, DiffStats{}, err
	}

	pr, pw := io.Pipe()
	type summaryRes struct {
		stats DiffStats
		err   error
	}
	summaryCh := make(chan summaryRes, 1)
	go func() {
		stats, sumErr := SummarizeTar(pr)
		if sumErr != nil {
			_ = pr.CloseWithError(sumErr)
		} else {
			_, _ = io.Copy(io.Discard, pr)
			_ = pr.Close()
		}
		summaryCh <- summaryRes{stats: stats, err: sumErr}
	}()

	mw := io.MultiWriter(uncompressedHash, compWriter, pw)
	filteredCount, filterErr := copyFilteredTar(r, mw, filter)
	closeCompErr := compWriter.Close()
	if filterErr != nil {
		_ = pw.CloseWithError(filterErr)
	} else {
		_ = pw.Close()
	}

	sumRes := <-summaryCh
	if filterErr != nil {
		return nil, DiffStats{}, fmt.Errorf("stream delta tar: %w", filterErr)
	}
	if closeCompErr != nil {
		return nil, DiffStats{}, fmt.Errorf("finalize compressed layer: %w", closeCompErr)
	}
	if sumRes.err != nil {
		return nil, DiffStats{}, fmt.Errorf("summarize delta tar: %w", sumRes.err)
	}

	layer := &DeltaLayer{
		path: tmpPath,
		digest: v1.Hash{
			Algorithm: "sha256",
			Hex:       hex.EncodeToString(compressedHash.Sum(nil)),
		},
		diffID: v1.Hash{
			Algorithm: "sha256",
			Hex:       hex.EncodeToString(uncompressedHash.Sum(nil)),
		},
		size:        compressedCounter.n,
		mediaType:   mediaType,
		compression: compression,
		filtered:    filteredCount,
	}
	cleanupOnErr = false
	return layer, sumRes.stats, nil
}

func newCompressionWriter(compression string, dst io.Writer) (io.WriteCloser, types.MediaType, error) {
	if compression == CompressionGzip {
		return gzip.NewWriter(dst), types.OCILayer, nil
	}
	zw, err := zstd.NewWriter(dst, zstd.WithEncoderConcurrency(4))
	if err != nil {
		return nil, "", fmt.Errorf("create zstd writer: %w", err)
	}
	return zw, types.OCILayerZStd, nil
}

func normalizeTarPath(name string) string {
	cleaned := path.Clean("/" + strings.TrimPrefix(name, "./"))
	return strings.TrimPrefix(cleaned, "/")
}

func shouldFilterEntry(hdr *tar.Header, normMounts []string, stripRuntime bool) bool {
	if hdr == nil {
		return false
	}
	rel := normalizeTarPath(hdr.Name)
	if rel == "" {
		return false
	}
	base := path.Base(rel)
	// Always preserve overlayfs whiteout markers so deletions survive snapshot/restore.
	if strings.HasPrefix(base, ".wh.") {
		return false
	}
	for _, m := range normMounts {
		if rel == m || strings.HasPrefix(rel, m+"/") {
			return true
		}
	}
	if !stripRuntime {
		return false
	}
	if rel == "product_uuid" || rel == "run/secrets/kubernetes.io/serviceaccount" ||
		strings.HasPrefix(rel, "run/secrets/kubernetes.io/serviceaccount/") ||
		rel == "etc/resolv.conf" || rel == "etc/hosts" || rel == "etc/hostname" {
		return true
	}
	return isNvidiaDriverArtifact(base, hdr)
}

func isNvidiaDriverArtifact(base string, hdr *tar.Header) bool {
	prefixes := []string{"libcuda.so", "libnvidia-", "libcudadebugger.so", "libnvcuvid.so", "libnvoptix.so"}
	matched := false
	for _, p := range prefixes {
		if strings.HasPrefix(base, p) {
			matched = true
			break
		}
	}
	if !matched {
		return false
	}
	if hdr.Typeflag == tar.TypeReg && hdr.Size == 0 {
		return true
	}
	if hdr.Typeflag == tar.TypeSymlink {
		for _, p := range prefixes {
			if strings.HasPrefix(path.Base(hdr.Linkname), p) {
				return true
			}
		}
	}
	return false
}

func copyFilteredTar(r io.Reader, w io.Writer, filter TarFilterOptions) (int, error) {
	if len(filter.MountDestinations) == 0 && !filter.StripRuntimeArtifacts {
		_, err := io.Copy(w, r)
		return 0, err
	}

	normMounts := make([]string, 0, len(filter.MountDestinations))
	for _, m := range filter.MountDestinations {
		nm := normalizeTarPath(m)
		if nm != "" {
			normMounts = append(normMounts, nm)
		}
	}

	tr := tar.NewReader(r)
	tw := tar.NewWriter(w)
	filtered := 0
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return filtered, err
		}
		if shouldFilterEntry(hdr, normMounts, filter.StripRuntimeArtifacts) {
			filtered++
			continue
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return filtered, err
		}
		if hdr.Size > 0 {
			if _, err := io.Copy(tw, tr); err != nil {
				return filtered, err
			}
		}
	}
	if err := tw.Close(); err != nil {
		return filtered, err
	}
	return filtered, nil
}

// PushOptions configures parent image resolution, verification, and target OCI push.
type PushOptions struct {
	ParentImageRef        string
	LocalParentImage      v1.Image
	TargetRepository      string
	TargetTag             string
	PlainHTTP             bool
	InsecureSkipTLSVerify bool
	DockerConfigJSON      []byte
	BaseDockerConfigJSONs [][]byte
	Platform              *v1.Platform
	ExpectedParentChainID string
	Annotations           map[string]string
	HistoryComment        string
}

// PushResult contains the immutable reference and layer metadata after push.
type PushResult struct {
	ImageRef       string
	ImageDigest    string
	LayerDigest    string
	LayerSizeBytes int64
	Reused         bool
}

// PushIncrementalImage fetches the parent OCI image for the node platform,
// validates its ChainID when ExpectedParentChainID is set, appends layer with
// OCI history and annotations, and pushes to the target repository idempotently.
func PushIncrementalImage(ctx context.Context, opts PushOptions, layer *DeltaLayer) (PushResult, error) {
	if opts.TargetTag == "" {
		opts.TargetTag = "latest"
	}
	platform := v1.Platform{OS: runtime.GOOS, Architecture: runtime.GOARCH}
	if opts.Platform != nil {
		platform = *opts.Platform
	}

	targetNameOpts := []name.Option{}
	if opts.PlainHTTP {
		targetNameOpts = append(targetNameOpts, name.Insecure)
	}
	targetRef, err := name.NewTag(opts.TargetRepository+":"+opts.TargetTag, targetNameOpts...)
	if err != nil {
		return PushResult{}, fmt.Errorf("parse target ref: %w", err)
	}
	targetRegistry := targetRef.Context().RegistryStr()

	parentNameOpts := []name.Option{}
	if opts.PlainHTTP && strings.HasPrefix(opts.ParentImageRef, targetRegistry+"/") {
		parentNameOpts = append(parentNameOpts, name.Insecure)
	}
	parentRef, err := name.ParseReference(opts.ParentImageRef, parentNameOpts...)
	if err != nil {
		return PushResult{}, fmt.Errorf("parse parent ref %q: %w", opts.ParentImageRef, err)
	}

	keychain, err := buildMergedKeychain(opts.DockerConfigJSON, opts.BaseDockerConfigJSONs)
	if err != nil {
		return PushResult{}, fmt.Errorf("parse registry credentials: %w", err)
	}

	tr := buildTransport(targetRegistry, opts.PlainHTTP, opts.InsecureSkipTLSVerify)
	remoteOpts := []remote.Option{
		remote.WithContext(ctx),
		remote.WithAuthFromKeychain(keychain),
		remote.WithTransport(tr),
		remote.WithPlatform(platform),
	}

	// Idempotency: if the target tag already carries the matching snapshot UID annotation, reuse it.
	if snapUID := opts.Annotations[AnnotationSnapshotUID]; snapUID != "" {
		if existing, ok := checkExistingSnapshot(targetRef, remoteOpts, snapUID, layer); ok {
			return existing, nil
		}
	}

	parentImg := opts.LocalParentImage
	if parentImg == nil {
		parentImg, err = remote.Image(parentRef, remoteOpts...)
		if err != nil {
			return PushResult{}, fmt.Errorf("fetch parent image %q: %w", parentRef.Name(), err)
		}
	}

	parentDigest, err := parentImg.Digest()
	if err != nil {
		return PushResult{}, fmt.Errorf("compute parent digest: %w", err)
	}
	if opts.ExpectedParentChainID != "" {
		if err := verifyParentChainID(parentImg, opts.ExpectedParentChainID); err != nil {
			return PushResult{}, err
		}
	}

	createdBy := opts.HistoryComment
	if createdBy == "" {
		createdBy = "crema snapshot"
	}
	newImg, err := mutate.Append(parentImg, mutate.Addendum{
		Layer: layer,
		History: v1.History{
			Created:   v1.Time{Time: time.Now().UTC()},
			CreatedBy: createdBy,
		},
	})
	if err != nil {
		return PushResult{}, fmt.Errorf("append delta layer: %w", err)
	}
	newImg = mutate.MediaType(newImg, types.OCIManifestSchema1)
	newImg = mutate.ConfigMediaType(newImg, types.OCIConfigJSON)

	annotations := make(map[string]string, len(opts.Annotations)+1)
	for k, v := range opts.Annotations {
		annotations[k] = v
	}
	annotations[AnnotationParentDigest] = parentDigest.String()
	newImg = mutate.Annotations(newImg, annotations).(v1.Image)

	if err := remote.Write(targetRef, newImg, remoteOpts...); err != nil {
		return PushResult{}, fmt.Errorf("push image %q: %w", targetRef.Name(), err)
	}

	imgDigest, err := newImg.Digest()
	if err != nil {
		return PushResult{}, fmt.Errorf("compute manifest digest: %w", err)
	}
	layerDigest, err := layer.Digest()
	if err != nil {
		return PushResult{}, fmt.Errorf("get layer digest: %w", err)
	}
	layerSize, err := layer.Size()
	if err != nil {
		return PushResult{}, fmt.Errorf("get layer size: %w", err)
	}

	return PushResult{
		ImageRef:       fmt.Sprintf("%s@%s", targetRef.Context().Name(), imgDigest.String()),
		ImageDigest:    imgDigest.String(),
		LayerDigest:    layerDigest.String(),
		LayerSizeBytes: layerSize,
	}, nil
}

func checkExistingSnapshot(ref name.Tag, remoteOpts []remote.Option, snapUID string, layer *DeltaLayer) (PushResult, bool) {
	img, err := remote.Image(ref, remoteOpts...)
	if err != nil {
		return PushResult{}, false
	}
	mf, err := img.Manifest()
	if err != nil || mf.Annotations[AnnotationSnapshotUID] != snapUID {
		return PushResult{}, false
	}
	imgDigest, err := img.Digest()
	if err != nil {
		return PushResult{}, false
	}
	layerDigest, _ := layer.Digest()
	layerSize, _ := layer.Size()
	return PushResult{
		ImageRef:       fmt.Sprintf("%s@%s", ref.Context().Name(), imgDigest.String()),
		ImageDigest:    imgDigest.String(),
		LayerDigest:    layerDigest.String(),
		LayerSizeBytes: layerSize,
		Reused:         true,
	}, true
}

func verifyParentChainID(parentImg v1.Image, expected string) error {
	cfg, err := parentImg.ConfigFile()
	if err != nil {
		return fmt.Errorf("read parent image config: %w", err)
	}
	digests := make([]digest.Digest, 0, len(cfg.RootFS.DiffIDs))
	for _, h := range cfg.RootFS.DiffIDs {
		digests = append(digests, digest.Digest(h.String()))
	}
	got := identity.ChainID(digests).String()
	if got != expected {
		return fmt.Errorf("parent image chainID mismatch: expected %q (from container snapshot), got %q", expected, got)
	}
	return nil
}

type hostAwareTransport struct {
	base           http.RoundTripper
	plainHTTPHosts map[string]bool
}

func (t *hostAwareTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.plainHTTPHosts[req.URL.Host] && req.URL.Scheme == "https" {
		cloned := req.Clone(req.Context())
		cloned.URL.Scheme = "http"
		return t.base.RoundTrip(cloned)
	}
	return t.base.RoundTrip(req)
}

func buildTransport(targetRegistry string, plainHTTP, insecureSkipTLS bool) http.RoundTripper {
	base := http.DefaultTransport.(*http.Transport).Clone()
	if insecureSkipTLS {
		base.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // user-configured registry option
	}
	if !plainHTTP {
		return base
	}
	return &hostAwareTransport{
		base:           base,
		plainHTTPHosts: map[string]bool{targetRegistry: true},
	}
}

type dockerConfig struct {
	Auths map[string]dockerAuthEntry `json:"auths"`
}

type dockerAuthEntry struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Auth     string `json:"auth"`
}

type staticKeychain struct {
	auths map[string]authn.AuthConfig
}

func (k *staticKeychain) Resolve(res authn.Resource) (authn.Authenticator, error) {
	reg := res.RegistryStr()
	if cfg, ok := k.auths[reg]; ok {
		return authn.FromConfig(cfg), nil
	}
	for host, cfg := range k.auths {
		trimmed := strings.TrimPrefix(strings.TrimPrefix(host, "https://"), "http://")
		trimmed = strings.TrimSuffix(trimmed, "/")
		if trimmed == reg {
			return authn.FromConfig(cfg), nil
		}
	}
	return authn.Anonymous, nil
}

func buildMergedKeychain(targetRaw []byte, baseRaws [][]byte) (authn.Keychain, error) {
	auths := make(map[string]authn.AuthConfig)
	addRaw := func(raw []byte) error {
		if len(raw) == 0 {
			return nil
		}
		var cfg dockerConfig
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return err
		}
		for k, v := range cfg.Auths {
			ac := authn.AuthConfig{
				Username: v.Username,
				Password: v.Password,
			}
			if v.Auth != "" && ac.Username == "" && ac.Password == "" {
				decoded, err := base64.StdEncoding.DecodeString(v.Auth)
				if err == nil {
					parts := strings.SplitN(string(decoded), ":", 2)
					if len(parts) == 2 {
						ac.Username = parts[0]
						ac.Password = parts[1]
					}
				}
			}
			auths[k] = ac
		}
		return nil
	}
	for _, b := range baseRaws {
		if err := addRaw(b); err != nil {
			return nil, err
		}
	}
	if err := addRaw(targetRaw); err != nil {
		return nil, err
	}
	if len(auths) == 0 {
		return authn.DefaultKeychain, nil
	}
	return &staticKeychain{auths: auths}, nil
}
