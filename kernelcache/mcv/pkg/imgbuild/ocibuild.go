/*
Copyright 2026 The KServe Authors.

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

package imgbuild

import (
	"archive/tar"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"
	logging "github.com/sirupsen/logrus"

	"github.com/talt5/localmodelcache/kernelcache/mcv/pkg/cache"
	"github.com/talt5/localmodelcache/kernelcache/mcv/pkg/registryauth"
	cachesnapshot "github.com/talt5/localmodelcache/kernelcache/mcv/pkg/snapshot"
)

type ociBuilder struct {
	// sizeLimit is the most bytes that an image may pack, 0 for no limit.
	sizeLimit int64
}

func (b *ociBuilder) LimitSize(limit int64) {
	b.sizeLimit = limit
}

// sizeLimit counts the bytes that a snapshot copies, and stops it at a limit, before the copy
// fills the disk.
type sizeLimit struct {
	// limit is the most bytes that the snapshot may hold, 0 for no limit.
	limit  int64
	copied int64
}

// take counts a file of size bytes.
func (s *sizeLimit) take(size int64) error {
	if s == nil || s.limit <= 0 {
		return nil
	}
	s.copied += size
	if s.copied > s.limit {
		return fmt.Errorf("%w of %s", ErrTooLarge, formatBytes(s.limit))
	}
	return nil
}

// formatBytes writes a size as a Kubernetes quantity, as kernelcache.captureSizeLimit takes it.
func formatBytes(size int64) string {
	for _, unit := range []struct {
		suffix string
		bytes  int64
	}{{"Ti", 1 << 40}, {"Gi", 1 << 30}, {"Mi", 1 << 20}, {"Ki", 1 << 10}} {
		if size >= unit.bytes && size%unit.bytes == 0 {
			return fmt.Sprintf("%d%s", size/unit.bytes, unit.suffix)
		}
	}
	return fmt.Sprintf("%d bytes", size)
}

func (b *ociBuilder) CreateImage(imageName, cacheDir string) error {
	_, err := b.CreateImageWithResult(imageName, cacheDir)
	return err
}

func (b *ociBuilder) CreateImageWithResult(imageName, cacheDir string) (*CreateResult, error) {
	return b.createImageWithResult(imageName, cacheDir, nil, nil)
}

func (b *ociBuilder) CreateDeltaImageWithResult(imageName, cacheDir, snapshotPath string) (*CreateResult, error) {
	previous, err := cachesnapshot.Read(snapshotPath)
	if err != nil {
		return nil, fmt.Errorf("read delta snapshot %s: %w", snapshotPath, err)
	}
	cacheDir = filepath.Clean(cacheDir)
	previousRoot, found := snapshotRoot(previous, cacheDir)
	if !found {
		return nil, fmt.Errorf("delta snapshot does not contain the requested cache root: %s", cacheDir)
	}
	if previous.Version != cachesnapshot.Version {
		logging.Infof("Snapshot version %d has no file state; creating a full OCI cache image", previous.Version)
		return b.createImageWithResult(imageName, cacheDir, nil, previousRoot.ExcludedDirectories)
	}
	return b.createImageSince(imageName, cacheDir, previous, previousRoot)
}

// CreateChangedImageWithResult creates an image of what changed in the cache folder after a time,
// such as the start of the runtime. A file that changed after it is new; the others were there.
func (b *ociBuilder) CreateChangedImageWithResult(imageName, cacheDir string, since time.Time) (*CreateResult, error) {
	cacheDir = filepath.Clean(cacheDir)
	previous, err := cachesnapshot.CaptureRoots([]cachesnapshot.RootOptions{{
		Source:              cacheDir,
		ExcludedDirectories: cachesnapshot.DefaultExcludedDirectories(),
		ChangedBefore:       since,
	}})
	if err != nil {
		return nil, fmt.Errorf("record the cache folder as it was at %s: %w", since.UTC().Format(time.RFC3339), err)
	}
	return b.createImageSince(imageName, cacheDir, previous, previous.Roots[0])
}

// createImageSince creates an image of what changed in the cache folder since the previous record
// of it, or reports that nothing did.
func (b *ociBuilder) createImageSince(imageName, cacheDir string, previous *cachesnapshot.Document, previousRoot cachesnapshot.Root) (*CreateResult, error) {
	current, err := cachesnapshot.CaptureRoots([]cachesnapshot.RootOptions{{
		Source:              cacheDir,
		ExcludedDirectories: previousRoot.ExcludedDirectories,
	}})
	if err != nil {
		return nil, fmt.Errorf("capture current cache directories: %w", err)
	}
	if len(previousRoot.Directories) == 0 && len(previousRoot.Files) == 0 {
		if !snapshotHasContent(current) {
			return unchangedResult(), nil
		}
		logging.Info("No existing cache directories found; creating initial OCI cache image")
		return b.createImageWithResult(imageName, cacheDir, nil, previousRoot.ExcludedDirectories)
	}
	deltas, err := cachesnapshot.Compare(previous, current)
	if err != nil {
		return nil, fmt.Errorf("compare cache snapshots: %w", err)
	}
	if len(deltas) == 0 {
		return unchangedResult(), nil
	}
	for _, delta := range deltas {
		logging.Infof("Snapshot delta detected: source=%s addedDirectories=%v changedFiles=%v deletedFiles=%v contentDirectories=%v", delta.Source, delta.AddedDirectories, delta.ChangedFiles, delta.DeletedFiles, delta.ContentDirectories)
	}
	if len(deltas) != 1 || deltas[0].Source != filepath.Clean(cacheDir) {
		return nil, errors.New("delta snapshot does not contain the requested cache root")
	}
	delta := deltas[0]
	if delta.RequiresFullImage || len(delta.ContentDirectories) == 0 {
		logging.Info("Snapshot delta cannot be represented as a directory-only OCI layer; creating a full OCI cache image")
		return b.createImageWithResult(imageName, cacheDir, nil, previousRoot.ExcludedDirectories)
	}
	logging.Info("New cache directories found; creating delta OCI cache image")
	return b.createImageWithResult(imageName, cacheDir, delta.ContentDirectories, previousRoot.ExcludedDirectories)
}

func snapshotRoot(document *cachesnapshot.Document, source string) (cachesnapshot.Root, bool) {
	for _, root := range document.Roots {
		if root.Source == source {
			return root, true
		}
	}
	return cachesnapshot.Root{}, false
}

func unchangedResult() *CreateResult {
	return &CreateResult{State: CreateStateUnchanged, CompletedAt: time.Now().UTC()}
}

func snapshotHasContent(document *cachesnapshot.Document) bool {
	for _, root := range document.Roots {
		if len(root.Directories) > 0 || len(root.Files) > 0 {
			return true
		}
	}
	return false
}

func (b *ociBuilder) createImageWithResult(imageName, cacheDir string, includedDirectories, excludedDirectories []string) (*CreateResult, error) {
	ref, err := name.NewTag(imageName, registryauth.ReferenceOptions(true)...)
	if err != nil {
		return nil, fmt.Errorf("invalid OCI destination tag: %w", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	workDir, err := os.MkdirTemp("", "mcv-oci-")
	if err != nil {
		return nil, err
	}
	defer CleanupDirs(workDir)

	snapshot := filepath.Join(workDir, "snapshot")
	unsettled, err := snapshotOCICacheDirectories(ctx, cacheDir, snapshot, includedDirectories, excludedDirectories, &sizeLimit{limit: b.sizeLimit})
	if err != nil {
		return nil, fmt.Errorf("snapshot cache: %w", err)
	}
	prep, err := prepareBuildContextAt(filepath.Join(workDir, "build"), snapshot)
	if err != nil {
		return nil, err
	}
	folders, err := cache.CountKernels(snapshot)
	if err != nil {
		return nil, fmt.Errorf("count the compiled files: %w", err)
	}
	kernels := cache.DescribeKernels(folders)
	logging.Infof("Packing the cache. Compiled files by folder: %s", cmp.Or(kernels, "none"))
	img, err := packageOCIImage(ctx, prep, filepath.Join(workDir, "layer.tar"))
	if err != nil {
		return nil, err
	}
	digest, err := img.Digest()
	if err != nil {
		return nil, err
	}
	remoteOptions, err := registryauth.RemoteOptions(ctx, ref.Context().RegistryStr())
	if err != nil {
		return nil, err
	}
	logging.Infof("Pushing OCI image to %s", ref.Name())
	if err := remote.Write(ref, img, remoteOptions...); err != nil {
		return nil, fmt.Errorf("push OCI image %s: %w", ref.Name(), err)
	}
	imageReference := ref.Context().Digest(digest.String()).Name()
	logging.Infof("OCI image pushed: %s", imageReference)
	var cacheSizeBytes int64
	for _, packed := range prep.Caches {
		cacheSizeBytes += packed.CacheSizeBytes()
	}
	return &CreateResult{
		State:          CreateStateSucceeded,
		ImageReference: imageReference,
		CacheSizeBytes: cacheSizeBytes,
		CompletedAt:    time.Now().UTC(),
		Kernels:        kernels,
		Message:        unsettledMessage(unsettled),
	}, nil
}

// Snapshot before detection so metadata readers only see private, regular files.
func snapshotOCICache(ctx context.Context, source, destination string) ([]string, error) {
	return snapshotOCICacheDirectories(ctx, source, destination, nil, nil, nil)
}

// settleAttempts is how often a file that changed while it was copied is copied again.
const settleAttempts = 6

// settle gives the runtime time to finish the files that it writes to.
var settle = func(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(10 * time.Second):
		return nil
	}
}

// cacheFile is a file to copy: its path below a root that confines it, and below the cache.
type cacheFile struct {
	root     *os.Root
	path     string
	relative string
}

// snapshotOCICacheDirectories copies a cache, and returns the files that it left out because the
// runtime never stopped writing to them. It fails with ErrTooLarge once what it copies exceeds the
// size limit.
func snapshotOCICacheDirectories(ctx context.Context, source, destination string, includedDirectories, excludedDirectories []string, size *sizeLimit) ([]string, error) {
	included, err := normalizeCacheDirectories(includedDirectories, "included")
	if err != nil {
		return nil, err
	}
	excluded, err := normalizeCacheDirectories(excludedDirectories, "excluded")
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(source)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var linkRoot *os.Root
	linkPath := os.Getenv("MCV_CACHE_LINK_ROOT")
	if linkPath != "" {
		if !filepath.IsAbs(linkPath) || filepath.Clean(linkPath) == "/" {
			return nil, errors.New("MCV_CACHE_LINK_ROOT must name an absolute cache directory")
		}
		linkRoot, err = os.OpenRoot(linkPath)
		if err != nil {
			return nil, err
		}
		defer linkRoot.Close()
	}
	var skipped skippedEntries
	defer skipped.logRest()
	var changing []cacheFile
	err = fs.WalkDir(root.FS(), ".", func(relative string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			// The snapshot leaves out the same directories, so the delta stays consistent.
			return cachesnapshot.SkipDirectory(relative, entry, walkErr)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() && excludedDirectory(relative, excluded) {
			return filepath.SkipDir
		}
		if entry.IsDir() && !includedDirectory(relative, included) {
			return filepath.SkipDir
		}
		if !entry.IsDir() && !includedFile(relative, included) {
			return nil
		}
		file := cacheFile{root: root, path: filepath.FromSlash(relative), relative: relative}
		reason := cachesnapshot.LeftOut(filepath.ToSlash(relative), entry)
		if linkRoot != nil && entry.Type()&os.ModeSymlink != 0 && !strings.HasPrefix(entry.Name(), ".wh.") {
			link, err := root.Readlink(file.path)
			if err != nil {
				return err
			}
			target, err := filepath.Rel(linkPath, link)
			if filepath.IsAbs(link) && err == nil && filepath.IsLocal(target) {
				file.root, file.path, reason = linkRoot, target, ""
			}
		}
		if reason != "" {
			skipped.add(relative, reason)
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			return os.MkdirAll(filepath.Join(destination, file.path), 0o700)
		}
		changed, err := copyCacheFile(file, destination, size)
		if changed {
			changing = append(changing, file)
		}
		return err
	})
	if err != nil {
		return nil, err
	}

	for attempt := 0; attempt < settleAttempts && len(changing) > 0; attempt++ {
		logging.Infof("Waiting for the runtime to finish %d cache files, such as %s", len(changing), changing[0].relative)
		if err := settle(ctx); err != nil {
			return nil, err
		}
		var unfinished []cacheFile
		for _, file := range changing {
			// The first copy counted the file.
			changed, err := copyCacheFile(file, destination, nil)
			if err != nil {
				return nil, err
			}
			if changed {
				unfinished = append(unfinished, file)
			}
		}
		changing = unfinished
	}
	unsettled := make([]string, 0, len(changing))
	for _, file := range changing {
		skipped.add(file.relative, "the runtime keeps writing to it")
		unsettled = append(unsettled, file.relative)
	}
	return unsettled, nil
}

// copyCacheFile copies a file below the destination, and counts it in size. It reports a file that
// the runtime wrote to meanwhile, and leaves no copy of it.
func copyCacheFile(file cacheFile, destination string, size *sizeLimit) (changed bool, err error) {
	// Root confines path resolution; flags reject a swapped symlink or FIFO.
	src, err := file.root.OpenFile(file.path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	switch {
	case errors.Is(err, fs.ErrPermission):
		// The snapshot leaves these out as well, so the delta stays consistent.
		logging.Warnf("Skipping cache file the capture cannot read: %s", file.relative)
		return false, nil
	case errors.Is(err, fs.ErrNotExist):
		// The runtime deleted it since its directory was listed.
		return false, nil
	case err != nil:
		return false, err
	}
	defer src.Close()
	before, err := src.Stat()
	if err != nil {
		return false, err
	}
	if !before.Mode().IsRegular() {
		return true, nil
	}
	if err := size.take(before.Size()); err != nil {
		return false, err
	}
	target := filepath.Join(destination, filepath.FromSlash(file.relative))
	dst, err := os.OpenFile(filepath.Clean(target), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return false, err
	}
	copied, copyErr := io.Copy(dst, io.LimitReader(src, before.Size()))
	if err := errors.Join(copyErr, dst.Close(), cache.KeepMetadata(target, before)); err != nil {
		return false, err
	}
	after, err := src.Stat()
	if err != nil {
		return false, err
	}
	if copied != before.Size() || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return true, os.Remove(target)
	}
	return false, nil
}

// skippedEntries logs what the image leaves out. A cache can hold thousands of such entries, so it
// names the first ones and counts the rest.
type skippedEntries struct{ count int }

const maxLoggedSkippedEntries = 20

func (s *skippedEntries) add(relative, reason string) {
	s.count++
	if s.count <= maxLoggedSkippedEntries {
		logging.Warnf("Left out of the cache image: %s: %s", relative, reason)
	}
}

func (s *skippedEntries) logRest() {
	if rest := s.count - maxLoggedSkippedEntries; rest > 0 {
		logging.Warnf("Left out of the cache image: %d more entries", rest)
	}
}

// unsettledMessage names the files that the runtime never stopped writing to, for the result.
func unsettledMessage(unsettled []string) string {
	const named = 3
	switch {
	case len(unsettled) == 0:
		return ""
	case len(unsettled) > named:
		return fmt.Sprintf("the cache image leaves out files that the runtime kept writing to: %s and %d more",
			strings.Join(unsettled[:named], ", "), len(unsettled)-named)
	}
	return "the cache image leaves out files that the runtime kept writing to: " + strings.Join(unsettled, ", ")
}

func normalizeCacheDirectories(directories []string, kind string) ([]string, error) {
	if len(directories) == 0 {
		return nil, nil
	}
	normalized := make([]string, 0, len(directories))
	seen := make(map[string]struct{}, len(directories))
	for _, directory := range directories {
		clean := filepath.ToSlash(filepath.Clean(directory))
		if clean == "." || clean != directory || !filepath.IsLocal(filepath.FromSlash(clean)) {
			return nil, fmt.Errorf("invalid %s cache directory: %s", kind, directory)
		}
		if _, exists := seen[clean]; exists {
			continue
		}
		seen[clean] = struct{}{}
		normalized = append(normalized, clean)
	}
	return normalized, nil
}

func excludedDirectory(relative string, excluded []string) bool {
	if len(excluded) == 0 || relative == "." {
		return false
	}
	relative = filepath.ToSlash(relative)
	for _, directory := range excluded {
		if relative == directory || strings.HasPrefix(relative, directory+"/") {
			return true
		}
	}
	return false
}

func includedDirectory(relative string, included []string) bool {
	if len(included) == 0 || relative == "." {
		return true
	}
	relative = filepath.ToSlash(relative)
	for _, directory := range included {
		if relative == directory || strings.HasPrefix(relative, directory+"/") || strings.HasPrefix(directory, relative+"/") {
			return true
		}
	}
	return false
}

func includedFile(relative string, included []string) bool {
	if len(included) == 0 {
		return true
	}
	relative = filepath.ToSlash(relative)
	for _, directory := range included {
		if strings.HasPrefix(relative, directory+"/") {
			return true
		}
	}
	return false
}

func packageOCIImage(ctx context.Context, prep *buildContext, layerPath string) (v1.Image, error) {
	file, err := os.OpenFile(filepath.Clean(layerPath), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	tw := tar.NewWriter(file)
	writeErr := writeOCITree(ctx, tw, prep.CacheBuildDir, prep.CacheTag, true)
	if writeErr == nil {
		// The manifest is written anew by each attempt to push the cache. Its date would give each
		// attempt another layer, and none would find what the one before it pushed.
		writeErr = writeOCITree(ctx, tw, prep.ManifestBuildDir, prep.ManifestTag, false)
	}
	if err := errors.Join(writeErr, tw.Close(), file.Close()); err != nil {
		return nil, fmt.Errorf("write OCI layer: %w", err)
	}
	layer, err := tarball.LayerFromFile(layerPath, tarball.WithMediaType(types.OCILayer))
	if err != nil {
		return nil, err
	}
	img, err := mutate.AppendLayers(empty.Image, layer)
	if err != nil {
		return nil, err
	}
	cfg, err := img.ConfigFile()
	if err != nil {
		return nil, err
	}
	cfg.OS = "linux"
	cfg.Architecture = runtime.GOARCH
	cfg.Config.Labels = prep.Labels
	img, err = mutate.ConfigFile(img, cfg)
	if err != nil {
		return nil, err
	}
	img = mutate.MediaType(img, types.OCIManifestSchema1)
	return mutate.ConfigMediaType(img, types.OCIConfigJSON), nil
}

// writeOCITree packs a directory below the prefix. With dates, the files keep the time of their last
// change: libraries that build with ninja, such as FlashInfer, compile a kernel again when it is older
// than its sources, or newer than ninja's record of it.
func writeOCITree(ctx context.Context, tw *tar.Writer, directory, prefix string, dates bool) error {
	normalizedPrefix, err := normalizeOCIPrefix(prefix)
	if err != nil {
		return err
	}
	return filepath.WalkDir(directory, func(filename string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported OCI entry: %s", filename)
		}
		relative, err := filepath.Rel(directory, filename)
		if err != nil {
			return err
		}
		// Ownership and access modes belong to the artifact, not the producer UID, but a program stays one.
		header := &tar.Header{Name: path.Join(normalizedPrefix, filepath.ToSlash(relative)), Mode: 0o644, Size: info.Size(), Typeflag: tar.TypeReg}
		if info.IsDir() {
			header.Typeflag, header.Mode, header.Size = tar.TypeDir, 0o755, 0
		} else {
			if cache.IsProgram(info) {
				header.Mode = 0o755
			}
			if dates {
				// Without PAX, the writer rounds the time to a second, half of the times up.
				header.ModTime, header.Format = info.ModTime(), tar.FormatPAX
			}
		}
		if err := tw.WriteHeader(header); err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		file, err := os.Open(filepath.Clean(filename))
		if err != nil {
			return err
		}
		defer file.Close()
		_, err = io.CopyN(tw, file, info.Size())
		return err
	})
}

func normalizeOCIPrefix(prefix string) (string, error) {
	if prefix == "" || strings.ContainsAny(prefix, "\\\x00") {
		return "", fmt.Errorf("invalid OCI directory: %s", prefix)
	}
	normalized := path.Clean(filepath.ToSlash(prefix))
	if normalized == "." || path.IsAbs(normalized) || normalized == ".." || strings.HasPrefix(normalized, "../") || !filepath.IsLocal(normalized) {
		return "", fmt.Errorf("invalid OCI directory: %s", prefix)
	}
	return normalized, nil
}
