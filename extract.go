package testpostgres

import (
	"archive/tar"
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ulikunitz/xz"
)

const (
	maxArchiveEntries = 100_000
	maxExpandedBytes  = int64(512 << 20)
	maxEntryBytes     = int64(128 << 20)
)

// ExtractArchive verifies and extracts a Zonky JAR/TXZ bundle into a new
// directory. Extraction is staged and atomically published, so failures never
// leave a usable partial tree at destination.
func ExtractArchive(ctx context.Context, archivePath, destination string) error {
	if archivePath == "" || destination == "" {
		return errors.New("archive and destination are required")
	}
	archivePath, err := filepath.Abs(archivePath)
	if err != nil {
		return fmt.Errorf("resolving archive: %w", err)
	}
	destination, err = filepath.Abs(destination)
	if err != nil {
		return fmt.Errorf("resolving destination: %w", err)
	}
	if _, err := os.Stat(destination); err == nil {
		return fmt.Errorf("destination already exists: %s", destination)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("checking destination: %w", err)
	}
	parent := filepath.Dir(destination)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return fmt.Errorf("creating extraction parent: %w", err)
	}
	staging, err := os.MkdirTemp(parent, ".testpostgres-extract-*")
	if err != nil {
		return fmt.Errorf("creating extraction staging root: %w", err)
	}
	if err := os.Chmod(staging, 0o700); err != nil {
		_ = os.RemoveAll(staging)
		return fmt.Errorf("protecting extraction staging root: %w", err)
	}
	defer func() { _ = os.RemoveAll(staging) }()

	lower := strings.ToLower(archivePath)
	switch {
	case strings.HasSuffix(lower, ".jar"), strings.HasSuffix(lower, ".zip"):
		if err := extractJAR(ctx, archivePath, staging); err != nil {
			return err
		}
	case strings.HasSuffix(lower, ".txz"), strings.HasSuffix(lower, ".xz"):
		if err := extractTXZ(ctx, archivePath, staging); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unsupported PostgreSQL archive type: %s", archivePath)
	}
	if err := os.Rename(staging, destination); err != nil {
		return fmt.Errorf("publishing extracted PostgreSQL bundle: %w", err)
	}
	return nil
}

type extractionState struct {
	seen      map[string]entryKind
	entries   int
	expanded  int64
	startedAt time.Time
}

type entryKind uint8

const (
	entryDirectory entryKind = iota + 1
	entryFile
)

func newExtractionState() *extractionState {
	return &extractionState{seen: make(map[string]entryKind), startedAt: time.Now()}
}

func (s *extractionState) add(name string, kind entryKind, size int64) error {
	if s.entries >= maxArchiveEntries {
		return errors.New("archive contains too many entries")
	}
	clean, err := confinedName(name)
	if err != nil {
		return err
	}
	if previous, ok := s.seen[clean]; ok {
		return fmt.Errorf("duplicate archive path %q (%d then %d)", clean, previous, kind)
	}
	for parent := filepath.Dir(clean); parent != "."; parent = filepath.Dir(parent) {
		if s.seen[parent] == entryFile {
			return fmt.Errorf("archive path %q is below a file", clean)
		}
	}
	if kind == entryFile {
		for existing := range s.seen {
			if strings.HasPrefix(existing, clean+"/") {
				return fmt.Errorf("archive file %q conflicts with directory", clean)
			}
		}
		if size < 0 || size > maxEntryBytes {
			return fmt.Errorf("archive entry %q exceeds the per-file limit", clean)
		}
	}
	s.entries++
	s.seen[clean] = kind
	return nil
}

func confinedName(name string) (string, error) {
	if name == "" || strings.ContainsRune(name, '\x00') || strings.HasPrefix(name, "/") || strings.HasPrefix(name, "\\") {
		return "", fmt.Errorf("unsafe absolute archive path %q", name)
	}
	name = strings.ReplaceAll(name, "\\", "/")
	parts := strings.Split(name, "/")
	for _, part := range parts {
		if part == ".." || part == "" {
			if part == ".." {
				return "", fmt.Errorf("archive path escapes extraction root: %q", name)
			}
		}
	}
	clean := filepath.Clean(filepath.FromSlash(name))
	if clean == "." || clean == ".." || filepath.IsAbs(clean) || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("archive path escapes extraction root: %q", name)
	}
	return clean, nil
}

func (s *extractionState) addBytes(size int64) error {
	if size < 0 || size > maxExpandedBytes-s.expanded {
		return errors.New("archive expanded size exceeds configured limit")
	}
	s.expanded += size
	return nil
}

func extractJAR(ctx context.Context, path, destination string) error {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return fmt.Errorf("opening PostgreSQL JAR: %w", err)
	}
	defer func() { _ = zr.Close() }()
	state := newExtractionState()
	for _, entry := range zr.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		clean, err := confinedName(entry.Name)
		if err != nil {
			return err
		}
		mode := entry.Mode()
		if mode&os.ModeSymlink != 0 || mode&os.ModeNamedPipe != 0 || mode&os.ModeDevice != 0 || mode&os.ModeSocket != 0 {
			return fmt.Errorf("unsupported special JAR entry %q", entry.Name)
		}
		isDir := entry.FileInfo().IsDir() || strings.HasSuffix(entry.Name, "/")
		kind := entryFile
		if isDir {
			kind = entryDirectory
		}
		size := int64(entry.UncompressedSize64)
		if entry.UncompressedSize64 > uint64(maxEntryBytes) {
			size = maxEntryBytes + 1
		}
		if err := state.add(clean, kind, size); err != nil {
			return err
		}
		out := filepath.Join(destination, clean)
		if isDir {
			if err := os.MkdirAll(out, 0o700); err != nil {
				return fmt.Errorf("creating JAR directory %q: %w", clean, err)
			}
			continue
		}
		if strings.HasSuffix(strings.ToLower(clean), ".txz") {
			// The binary bundle is a JAR containing one TXZ. Stream that member
			// to a private temporary file, then validate the tar tree below.
			f, openErr := entry.Open()
			if openErr != nil {
				return fmt.Errorf("opening JAR member %q: %w", clean, openErr)
			}
			tmp, createErr := os.CreateTemp(destination, ".testpostgres-bundle-*.txz")
			if createErr != nil {
				_ = f.Close()
				return createErr
			}
			tmpPath := tmp.Name()
			copied, copyErr := copyContext(ctx, tmp, io.LimitReader(f, maxEntryBytes+1))
			if copyErr == nil && copied > maxEntryBytes {
				copyErr = fmt.Errorf("JAR member %q exceeds the per-file limit", clean)
			}
			if copyErr == nil && copied != int64(entry.UncompressedSize64) {
				copyErr = fmt.Errorf("JAR member %q is truncated", clean)
			}
			closeErr := f.Close()
			if err := tmp.Close(); err != nil && copyErr == nil {
				copyErr = err
			}
			if copyErr == nil && closeErr != nil {
				copyErr = closeErr
			}
			if copyErr != nil {
				_ = os.Remove(tmpPath)
				return fmt.Errorf("saving JAR member %q: %w", clean, copyErr)
			}
			if err := extractTXZWithState(ctx, tmpPath, destination, state); err != nil {
				_ = os.Remove(tmpPath)
				return err
			}
			if err := os.Remove(tmpPath); err != nil {
				return fmt.Errorf("removing temporary JAR member: %w", err)
			}
			continue
		}
		if err := writeZipEntry(ctx, entry, out, state); err != nil {
			return err
		}
	}
	return nil
}

func writeZipEntry(ctx context.Context, entry *zip.File, destination string, state *extractionState) error {
	if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
		return err
	}
	in, err := entry.Open()
	if err != nil {
		return fmt.Errorf("opening JAR entry %q: %w", entry.Name, err)
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
	if err != nil {
		return fmt.Errorf("creating JAR entry %q: %w", entry.Name, err)
	}
	copied, copyErr := copyContext(ctx, out, io.LimitReader(in, maxEntryBytes+1))
	if copyErr == nil && copied > maxEntryBytes {
		copyErr = fmt.Errorf("JAR entry %q exceeds the per-file limit", entry.Name)
	}
	if copyErr == nil && copied != int64(entry.UncompressedSize64) {
		copyErr = fmt.Errorf("JAR entry %q is truncated", entry.Name)
	}
	if copyErr == nil {
		copyErr = state.addBytes(copied)
	}
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(destination)
		return copyErr
	}
	if closeErr != nil {
		_ = os.Remove(destination)
		return closeErr
	}
	return nil
}

func extractTXZ(ctx context.Context, path, destination string) error {
	return extractTXZWithState(ctx, path, destination, newExtractionState())
}

// extractTXZWithState shares extraction accounting with a containing JAR so
// nested members cannot bypass the entry-count or expanded-byte limits.
func extractTXZWithState(ctx context.Context, path, destination string, state *extractionState) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("opening TXZ: %w", err)
	}
	defer func() { _ = f.Close() }()
	xzr, err := xz.NewReader(f)
	if err != nil {
		return fmt.Errorf("opening TXZ decompressor: %w", err)
	}
	tr := tar.NewReader(xzr)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("reading TXZ entry: %w", err)
		}
		clean, err := confinedName(header.Name)
		if err != nil {
			return err
		}
		kind := entryFile
		switch header.Typeflag {
		case tar.TypeDir:
			kind = entryDirectory
		case tar.TypeReg, tar.TypeRegA:
		case tar.TypeSymlink, tar.TypeLink:
			// Links are required by the pinned PostgreSQL bundle's shared
			// libraries. They are allowed only when their resolved target remains
			// inside this extraction root; every other special entry is rejected.
			if _, err := confinedLinkTarget(clean, header.Linkname); err != nil {
				return fmt.Errorf("unsafe TXZ link %q: %w", header.Name, err)
			}
		default:
			return fmt.Errorf("unsupported TXZ entry type %q", header.Name)
		}
		entrySize := header.Size
		if header.Typeflag == tar.TypeSymlink || header.Typeflag == tar.TypeLink {
			entrySize = 0
		}
		if err := state.add(clean, kind, entrySize); err != nil {
			return err
		}
		out := filepath.Join(destination, clean)
		if kind == entryDirectory {
			if err := os.MkdirAll(out, 0o700); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(out), 0o700); err != nil {
			return err
		}
		if header.Typeflag == tar.TypeSymlink {
			target, err := confinedLinkTarget(clean, header.Linkname)
			if err != nil {
				return fmt.Errorf("validating TXZ symlink %q: %w", header.Name, err)
			}
			relativeTarget, err := filepath.Rel(filepath.Dir(clean), target)
			if err != nil {
				return fmt.Errorf("normalizing TXZ symlink %q: %w", header.Name, err)
			}
			if err := os.Symlink(relativeTarget, out); err != nil {
				return fmt.Errorf("creating TXZ symlink %q: %w", clean, err)
			}
			continue
		}
		if header.Typeflag == tar.TypeLink {
			target, err := confinedLinkTarget(clean, header.Linkname)
			if err != nil {
				return fmt.Errorf("validating TXZ hard link %q: %w", header.Name, err)
			}
			source := filepath.Join(destination, target)
			info, err := os.Lstat(source)
			if err != nil || !info.Mode().IsRegular() {
				return fmt.Errorf("TXZ hard link %q has no prior regular target %q", clean, header.Linkname)
			}
			if err := os.Link(source, out); err != nil {
				return fmt.Errorf("creating TXZ hard link %q: %w", clean, err)
			}
			continue
		}
		file, err := os.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, safeMode(header.Mode))
		if err != nil {
			return fmt.Errorf("creating TXZ entry %q: %w", clean, err)
		}
		copied, copyErr := copyContext(ctx, file, io.LimitReader(tr, header.Size+1))
		if copyErr == nil && copied > header.Size {
			copyErr = fmt.Errorf("TXZ entry %q exceeds its declared size", clean)
		}
		if copyErr == nil && copied != header.Size {
			copyErr = fmt.Errorf("TXZ entry %q is truncated", clean)
		}
		if copyErr == nil {
			copyErr = state.addBytes(copied)
		}
		closeErr := file.Close()
		if copyErr != nil || closeErr != nil {
			_ = os.Remove(out)
			if copyErr != nil {
				return copyErr
			}
			return closeErr
		}
	}
}

// confinedLinkTarget resolves a tar link name relative to linkPath and rejects
// targets outside the extraction root. It returns a normalized relative path
// suitable only for joining to that private root.
func confinedLinkTarget(linkPath, linkName string) (string, error) {
	if linkName == "" || strings.ContainsRune(linkName, '\x00') {
		return "", errors.New("empty or NUL-containing link target")
	}
	linkName = strings.ReplaceAll(linkName, "\\", "/")
	if strings.HasPrefix(linkName, "/") {
		return "", fmt.Errorf("absolute link target %q", linkName)
	}
	resolved := filepath.Clean(filepath.Join(filepath.Dir(linkPath), filepath.FromSlash(linkName)))
	if resolved == "." || resolved == ".." || filepath.IsAbs(resolved) || strings.HasPrefix(resolved, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("link target escapes extraction root: %q", linkName)
	}
	return resolved, nil
}

func safeMode(mode int64) os.FileMode {
	if mode&0o111 != 0 {
		return 0o700
	}
	return 0o600
}

func copyContext(ctx context.Context, dst io.Writer, src io.Reader) (int64, error) {
	buf := make([]byte, 32*1024)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		n, readErr := src.Read(buf)
		if n > 0 {
			written, writeErr := dst.Write(buf[:n])
			total += int64(written)
			if writeErr != nil {
				return total, writeErr
			}
			if written != n {
				return total, io.ErrShortWrite
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return total, nil
			}
			return total, readErr
		}
	}
}
