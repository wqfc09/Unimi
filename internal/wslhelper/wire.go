package wslhelper

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"io/fs"

	"github.com/wqfc09/unimi/core/contract/roles/transport/archive"
)

const wireMagic = "UNIMIWS1"
const footerSize = len(wireMagic) + 8 + sha256.Size

func writeWire(ctx context.Context, destination io.Writer, source fs.FS) error {
	result, err := archive.CreateTarZstdFS(ctx, destination, source)
	if err != nil {
		return err
	}
	var footer [footerSize]byte
	copy(footer[:], wireMagic)
	binary.BigEndian.PutUint64(footer[len(wireMagic):], uint64(result.SizeBytes))
	if _, err := hex.Decode(footer[len(wireMagic)+8:], []byte(result.DigestSHA256)); err != nil {
		return err
	}
	_, err = destination.Write(footer[:])
	return err
}

// wireReader 保留固定长度的流尾。只有完整压缩档案并通过尾部校验，才会返回 EOF。
type wireReader struct {
	reader *bufio.Reader
	digest hash.Hash
	size   int64
	done   bool
}

func (r *wireReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.done {
		return 0, io.EOF
	}
	if _, err := r.reader.Peek(footerSize + 1); err != nil {
		if !errors.Is(err, io.EOF) {
			return 0, err
		}
		var footer [footerSize]byte
		if _, err := io.ReadFull(r.reader, footer[:]); err != nil || string(footer[:len(wireMagic)]) != wireMagic ||
			binary.BigEndian.Uint64(footer[len(wireMagic):]) != uint64(r.size) ||
			!bytes.Equal(footer[len(wireMagic)+8:], r.digest.Sum(nil)) {
			return 0, errors.New("WSL 导入流缺少有效的完成校验")
		}
		r.done = true
		return 0, io.EOF
	}
	n, err := r.reader.Read(p[:min(len(p), r.reader.Buffered()-footerSize)])
	_, _ = r.digest.Write(p[:n])
	r.size += int64(n)
	return n, err
}

func extractWire(ctx context.Context, source io.Reader, staging string) error {
	r := &wireReader{reader: bufio.NewReaderSize(source, 64*1024), digest: sha256.New()}
	if err := archive.ExtractTarZstd(ctx, r, staging, archive.Digest{SizeBytes: -1}); err != nil {
		return err
	}
	if _, err := io.Copy(io.Discard, r); err != nil {
		return err
	}
	return ctx.Err()
}
