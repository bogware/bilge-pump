package format

import (
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/klauspost/compress/s2"
	"github.com/klauspost/compress/zstd"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/crypto/keyring"
)

// Codec stage names. A codec string lists stages in the order they are
// applied when sealing, joined by "+": "zstd+age", "gzip", "age", "none".
const (
	StageNone = "none"
	StageZstd = "zstd"
	StageGzip = "gzip"
	StageS2   = "s2"
	StageAge  = "age"
)

// MetadataCodec is the object metadata key recording the codec chain.
const MetadataCodec = "bilge-pump-codec"

type sealer struct {
	alg   string
	level int
	k     *keyring.Keyring
}

// NewSealer returns a Sealer compressing with c.Algorithm and, when k is
// non-nil, encrypting with the keyring's current identity.
func NewSealer(c config.Compression, k *keyring.Keyring) (Sealer, error) {
	alg := c.Algorithm
	if alg == "" {
		alg = StageZstd
	}
	switch alg {
	case StageZstd, StageGzip, StageS2, StageNone:
	default:
		return nil, fmt.Errorf("unsupported compression %q", alg)
	}
	return &sealer{alg: alg, level: c.Level, k: k}, nil
}

// Codec implements Sealer.
func (s *sealer) Codec() string {
	switch {
	case s.k != nil && s.alg == StageNone:
		return StageAge
	case s.k != nil:
		return s.alg + "+" + StageAge
	default:
		return s.alg
	}
}

type multiCloser struct {
	io.Writer
	closers []io.Closer
}

func (m *multiCloser) Close() error {
	var errs []error
	for _, c := range m.closers {
		if err := c.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

// Seal implements Sealer.
func (s *sealer) Seal(w io.Writer) (io.WriteCloser, error) {
	var closers []io.Closer
	inner := w
	if s.k != nil {
		aw, err := s.k.Encrypt(w)
		if err != nil {
			return nil, fmt.Errorf("starting encryption: %w", err)
		}
		inner = aw
		closers = append(closers, aw)
	}
	var cw io.WriteCloser
	switch s.alg {
	case StageZstd:
		opts := []zstd.EOption{zstd.WithEncoderConcurrency(2)}
		if s.level != 0 {
			opts = append(opts, zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(s.level)))
		}
		zw, err := zstd.NewWriter(inner, opts...)
		if err != nil {
			return nil, err
		}
		cw = zw
	case StageGzip:
		lvl := gzip.DefaultCompression
		if s.level != 0 {
			lvl = s.level
		}
		gw, err := gzip.NewWriterLevel(inner, lvl)
		if err != nil {
			return nil, err
		}
		cw = gw
	case StageS2:
		opts := []s2.WriterOption{}
		if s.level >= 2 {
			opts = append(opts, s2.WriterBetterCompression())
		}
		cw = s2.NewWriter(inner, opts...)
	default:
		cw = nopWriteCloser{inner}
	}
	// Close compression first, then encryption.
	return &multiCloser{Writer: cw, closers: append([]io.Closer{cw}, closers...)}, nil
}

type readCloser struct {
	io.Reader
	close func() error
}

func (r readCloser) Close() error {
	if r.close == nil {
		return nil
	}
	return r.close()
}

// ParseCodec splits and validates a codec string.
func ParseCodec(codec string) ([]string, error) {
	if codec == "" {
		return []string{StageNone}, nil
	}
	stages := strings.Split(codec, "+")
	for i, st := range stages {
		switch st {
		case StageNone, StageZstd, StageGzip, StageS2:
			if i != 0 {
				return nil, fmt.Errorf("codec %q: compression must be the first stage", codec)
			}
		case StageAge:
			if i != len(stages)-1 {
				return nil, fmt.Errorf("codec %q: age must be the last stage", codec)
			}
		default:
			return nil, fmt.Errorf("unknown codec stage %q in %q", st, codec)
		}
	}
	return stages, nil
}

// CodecEncrypted reports whether codec is valid and ends with encryption.
func CodecEncrypted(codec string) bool {
	stages, err := ParseCodec(codec)
	return err == nil && stages[len(stages)-1] == StageAge
}

// CodecExt returns the file extension for a codec, e.g. ".zst.age".
func CodecExt(codec string) string {
	stages, err := ParseCodec(codec)
	if err != nil {
		return ""
	}
	var b strings.Builder
	for _, st := range stages {
		switch st {
		case StageZstd:
			b.WriteString(".zst")
		case StageGzip:
			b.WriteString(".gz")
		case StageS2:
			b.WriteString(".s2")
		case StageAge:
			b.WriteString(".age")
		}
	}
	return b.String()
}

// Open implements Sealer. With a keyring it accepts only encrypted codecs.
func (s *sealer) Open(r io.Reader, codec string) (io.ReadCloser, error) {
	return OpenCodec(r, codec, s.k)
}

// ErrNotEncrypted reports a plaintext object on an encrypted destination.
var ErrNotEncrypted = errors.New("object is not encrypted, but the destination is: refusing to read it (the codec may have been tampered with)")

// OpenCodec decodes r according to codec using k for decryption. When k is
// non-nil (an encrypted destination) the codec must end with age: codecs
// are recorded in unauthenticated places (object metadata, snapshot.json
// on unencrypted destinations), and accepting "zstd" or "none" there would
// let anyone with write access to storage substitute plaintext data.
func OpenCodec(r io.Reader, codec string, k *keyring.Keyring) (io.ReadCloser, error) {
	stages, err := ParseCodec(codec)
	if err != nil {
		return nil, err
	}
	if k != nil && stages[len(stages)-1] != StageAge {
		return nil, fmt.Errorf("codec %q: %w", codec, ErrNotEncrypted)
	}
	cur := r
	for i := len(stages) - 1; i >= 0; i-- {
		switch stages[i] {
		case StageAge:
			if k == nil {
				return nil, errors.New("object is encrypted but no keyring is available (configure the destination's encryption wrappers)")
			}
			dr, err := k.Decrypt(cur)
			if err != nil {
				return nil, fmt.Errorf("decrypting: %w", err)
			}
			cur = dr
		case StageZstd:
			zr, err := zstd.NewReader(cur, zstd.WithDecoderConcurrency(1))
			if err != nil {
				return nil, err
			}
			return readCloser{Reader: zr, close: func() error { zr.Close(); return nil }}, nil
		case StageGzip:
			gr, err := gzip.NewReader(cur)
			if err != nil {
				return nil, fmt.Errorf("opening gzip stream: %w", err)
			}
			return readCloser{Reader: gr, close: gr.Close}, nil
		case StageS2:
			return readCloser{Reader: s2.NewReader(cur)}, nil
		case StageNone:
		}
	}
	return readCloser{Reader: cur}, nil
}
