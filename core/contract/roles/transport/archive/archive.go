// Package archive implements the provider-neutral archive_stream payload.
// The wire format is a streaming tar archive compressed with zstd. It carries
// relative file names only; providers keep their paths and credentials local.
package archive

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/klauspost/compress/zstd"
)

// Digest describes the compressed wire stream, which is what the transfer
// frames carry and verify.
type Digest struct {
	SizeBytes    int64
	DigestSHA256 string
}

type countingWriter struct {
	w io.Writer
	h io.Writer
	n int64
}

func (w *countingWriter) Write(p []byte) (int, error) {
	n, err := w.w.Write(p)
	if n > 0 {
		_, _ = w.h.Write(p[:n])
		w.n += int64(n)
	}
	return n, err
}

type contextWriter struct {
	ctx context.Context
	w   io.Writer
}

func (w contextWriter) Write(p []byte) (int, error) {
	select {
	case <-w.ctx.Done():
		return 0, w.ctx.Err()
	default:
	}
	return w.w.Write(p)
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	select {
	case <-r.ctx.Done():
		return 0, r.ctx.Err()
	default:
	}
	return r.r.Read(p)
}

// CreateTarZstd streams srcDir as a deterministic relative-path tar.zst
// archive. Symlinks and special files are rejected instead of following or
// encoding host-specific objects.
func CreateTarZstd(ctx context.Context, dst io.Writer, srcDir string) (Digest, error) {
	root, err := filepath.Abs(srcDir)
	if err != nil {
		return Digest{}, fmt.Errorf("archive source: %w", err)
	}
	info, err := os.Stat(root)
	if err != nil {
		return Digest{}, fmt.Errorf("archive source: %w", err)
	}
	if !info.IsDir() {
		return Digest{}, errors.New("archive source must be a directory")
	}
	return createTarZstd(ctx, dst, func(visit fs.WalkDirFunc) error {
		return filepath.WalkDir(root, func(full string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			rel, err := filepath.Rel(root, full)
			if err != nil {
				return err
			}
			return visit(filepath.ToSlash(rel), entry, nil)
		})
	}, func(rel string) (fs.File, error) {
		return os.Open(filepath.Join(root, filepath.FromSlash(rel)))
	})
}

// CreateTarZstdFS 打包受调用者约束的文件视图，使用与 CreateTarZstd 相同的归档格式。
func CreateTarZstdFS(ctx context.Context, dst io.Writer, source fs.FS) (Digest, error) {
	return createTarZstd(ctx, dst, func(visit fs.WalkDirFunc) error {
		return fs.WalkDir(source, ".", visit)
	}, source.Open)
}

func createTarZstd(ctx context.Context, dst io.Writer, walk func(fs.WalkDirFunc) error, open func(string) (fs.File, error)) (Digest, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	hash := sha256.New()
	cw := &countingWriter{w: contextWriter{ctx: ctx, w: dst}, h: hash}
	zw, err := zstd.NewWriter(cw)
	if err != nil {
		return Digest{}, fmt.Errorf("zstd writer: %w", err)
	}
	tw := tar.NewWriter(zw)
	walkErr := walk(func(rel string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if rel == "." {
			return nil
		}
		if strings.HasPrefix(rel, "../") || rel == ".." || path.IsAbs(rel) {
			return errors.New("archive source path escaped root")
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("archive source symlink is not supported: %s", rel)
		}
		if !entry.Type().IsRegular() && !entry.IsDir() {
			return fmt.Errorf("archive source special file is not supported: %s", rel)
		}
		fi, err := entry.Info()
		if err != nil {
			return err
		}
		hdr, err := tar.FileInfoHeader(fi, "")
		if err != nil {
			return err
		}
		hdr.Name = rel
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		f, err := open(rel)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(tw, contextReader{ctx: ctx, r: f})
		closeErr := f.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	})
	if walkErr == nil {
		walkErr = tw.Close()
	}
	if closeErr := zw.Close(); walkErr == nil {
		walkErr = closeErr
	}
	if walkErr != nil {
		return Digest{}, walkErr
	}
	return Digest{SizeBytes: cw.n, DigestSHA256: hex.EncodeToString(hash.Sum(nil))}, nil
}

func validateEntryName(name string) (string, error) {
	if name == "" {
		return "", errors.New("archive entry name is empty")
	}
	name = strings.ReplaceAll(name, "\\", "/")
	if path.IsAbs(name) || strings.HasPrefix(name, "//") {
		return "", errors.New("archive entry uses an absolute path")
	}
	clean := path.Clean(name)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", errors.New("archive entry escapes destination")
	}
	return clean, nil
}

func ensureSafeParent(root, rel string) error {
	parent := filepath.Dir(rel)
	if parent == "." {
		return nil
	}
	cur := root
	for _, part := range strings.Split(parent, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if os.IsNotExist(err) {
			if err := os.Mkdir(cur, 0700); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return errors.New("archive destination parent is unsafe")
		}
	}
	return nil
}

// ExtractTarZstd verifies the compressed stream size and SHA-256 while
// extracting into dstDir. Absolute paths, traversal, symlinks, hardlinks and
// special files are rejected. Callers should use a fresh temporary directory.
func ExtractTarZstd(ctx context.Context, src io.Reader, dstDir string, expected Digest) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if src == nil {
		return errors.New("archive source stream is required")
	}
	if err := os.MkdirAll(dstDir, 0700); err != nil {
		return err
	}
	root, err := filepath.Abs(dstDir)
	if err != nil {
		return err
	}
	hash := sha256.New()
	cr := &countingReader{r: contextReader{ctx: ctx, r: src}, h: hash}
	zr, err := zstd.NewReader(cr)
	if err != nil {
		return fmt.Errorf("zstd reader: %w", err)
	}
	tr := tar.NewReader(zr)
	for {
		select {
		case <-ctx.Done():
			zr.Close()
			return ctx.Err()
		default:
		}
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			zr.Close()
			return fmt.Errorf("tar stream: %w", err)
		}
		rel, err := validateEntryName(h.Name)
		if err != nil {
			zr.Close()
			return err
		}
		full := filepath.Join(root, filepath.FromSlash(rel))
		if !withinRoot(root, full) {
			zr.Close()
			return errors.New("archive entry escapes destination")
		}
		if h.Typeflag == tar.TypeDir {
			if err := ensureSafeParent(root, rel); err != nil {
				zr.Close()
				return err
			}
			if err := os.Mkdir(full, 0700); err != nil && !os.IsExist(err) {
				zr.Close()
				return err
			}
			if info, statErr := os.Lstat(full); statErr != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				zr.Close()
				return errors.New("archive directory destination is unsafe")
			}
			continue
		}
		if h.Typeflag != tar.TypeReg {
			zr.Close()
			return errors.New("archive entry type is not allowed")
		}
		if err := ensureSafeParent(root, rel); err != nil {
			zr.Close()
			return err
		}
		f, err := os.OpenFile(full, os.O_WRONLY|os.O_CREATE|os.O_EXCL, os.FileMode(h.Mode)&0777)
		if err != nil {
			zr.Close()
			return err
		}
		_, copyErr := io.Copy(f, contextReader{ctx: ctx, r: tr})
		closeErr := f.Close()
		if copyErr != nil {
			zr.Close()
			return copyErr
		}
		if closeErr != nil {
			zr.Close()
			return closeErr
		}
	}
	zr.Close()
	if expected.SizeBytes >= 0 && cr.n != expected.SizeBytes {
		return fmt.Errorf("archive wire size mismatch: got %d want %d", cr.n, expected.SizeBytes)
	}
	if expected.DigestSHA256 != "" && !strings.EqualFold(hex.EncodeToString(hash.Sum(nil)), expected.DigestSHA256) {
		return errors.New("archive wire digest mismatch")
	}
	return nil
}

type countingReader struct {
	r io.Reader
	h io.Writer
	n int64
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 {
		_, _ = r.h.Write(p[:n])
		r.n += int64(n)
	}
	return n, err
}
func withinRoot(root, full string) bool {
	rel, err := filepath.Rel(root, full)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
