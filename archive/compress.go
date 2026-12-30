package archive

import (
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/zstd"
)

// Compression is how a backup's unit files, or a dump in one file, are
// compressed. Every compressed stream siphon writes or reads goes through
// it.
type Compression string

// The compressions there are.
const (
	Zstd Compression = "zstd"
	Gzip Compression = "gzip"
	None Compression = "none"
)

// ParseCompression reads a compression's name. The empty string is Zstd.
func ParseCompression(name string) (Compression, error) {
	switch Compression(name) {
	case "", Zstd:
		return Zstd, nil
	case Gzip, None:
		return Compression(name), nil
	}
	return "", fmt.Errorf("unknown compression %q (zstd, gzip, none)", name)
}

// ForFile is the compression a file's name asks for: .zst is Zstd, .gz is
// Gzip, anything else None.
func ForFile(name string) Compression {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".zst":
		return Zstd
	case ".gz":
		return Gzip
	}
	return None
}

// valid reports whether c is a compression this package knows.
func (c Compression) valid() bool { return c == Zstd || c == Gzip || c == None }

// Extension is what a file compressed with c ends in: .zst, .gz or nothing.
func (c Compression) Extension() string {
	switch c {
	case Zstd:
		return ".zst"
	case Gzip:
		return ".gz"
	}
	return ""
}

// Writer compresses what is written to it into w. Closing it ends the
// compressed stream; it does not close w.
func (c Compression) Writer(w io.Writer) (io.WriteCloser, error) {
	switch c {
	case Zstd:
		return zstd.NewWriter(w)
	case Gzip:
		return gzip.NewWriter(w), nil
	case None:
		return nopWriteCloser{w}, nil
	}
	return nil, fmt.Errorf("unknown compression %q", c)
}

// Reader decompresses r. Closing it does not close r.
func (c Compression) Reader(r io.Reader) (io.ReadCloser, error) {
	switch c {
	case Zstd:
		reader, err := zstd.NewReader(r)
		if err != nil {
			return nil, err
		}
		return zstdReader{reader}, nil
	case Gzip:
		return gzip.NewReader(r)
	case None:
		return io.NopCloser(r), nil
	}
	return nil, fmt.Errorf("unknown compression %q", c)
}

type zstdReader struct{ *zstd.Decoder }

func (z zstdReader) Close() error {
	z.Decoder.Close()
	return nil
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }
