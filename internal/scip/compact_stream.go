package scip

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/klauspost/compress/zstd"
	scippb "github.com/scip-code/scip/bindings/go/scip"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

const (
	maxSCIPMessageBytes = 64 << 20

	scipFieldMetadata        protowire.Number = 1
	scipFieldDocuments       protowire.Number = 2
	scipFieldExternalSymbols protowire.Number = 3
)

var zstdMagic = []byte{0x28, 0xb5, 0x2f, 0xfd}

func parseSCIPStreaming(ctx context.Context, r *boundedReader, visit scippb.IndexVisitor) error {
	var buf []byte
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		tag, err := readProtoVarint(r)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		fieldNum, wireType := protowire.DecodeTag(tag)
		if fieldNum <= 0 {
			return fmt.Errorf("invalid protobuf field number %d", fieldNum)
		}
		if wireType != protowire.BytesType {
			return fmt.Errorf("unexpected wire type %d for field %d", wireType, fieldNum)
		}
		msgLen, err := readProtoVarint(r)
		if err != nil {
			return err
		}
		if msgLen > uint64(max(r.remaining, 0)) {
			r.isExceeded = true
			return ErrDecompressionLimit
		}
		if msgLen > maxSCIPMessageBytes {
			return fmt.Errorf("scip message field %d length %d exceeds %d-byte limit", fieldNum, msgLen, maxSCIPMessageBytes)
		}
		n := int(msgLen)
		if cap(buf) < n {
			buf = make([]byte, n)
		} else {
			buf = buf[:n]
		}
		if n > 0 {
			if _, err := io.ReadFull(r, buf); err != nil {
				return err
			}
		}
		switch fieldNum {
		case scipFieldMetadata:
			if visit.VisitMetadata != nil {
				var m scippb.Metadata
				if err := proto.Unmarshal(buf, &m); err != nil {
					return fmt.Errorf("unmarshal metadata: %w", err)
				}
				if err := visit.VisitMetadata(ctx, &m); err != nil {
					return err
				}
			}
		case scipFieldDocuments:
			if visit.VisitDocument != nil {
				var d scippb.Document
				if err := proto.Unmarshal(buf, &d); err != nil {
					return fmt.Errorf("unmarshal document: %w", err)
				}
				if err := visit.VisitDocument(ctx, &d); err != nil {
					return err
				}
			}
		case scipFieldExternalSymbols:
			if visit.VisitExternalSymbol != nil {
				var si scippb.SymbolInformation
				if err := proto.Unmarshal(buf, &si); err != nil {
					return fmt.Errorf("unmarshal external symbol: %w", err)
				}
				if err := visit.VisitExternalSymbol(ctx, &si); err != nil {
					return err
				}
			}
		}
	}
}

func readProtoVarint(r io.Reader) (uint64, error) {
	var raw [10]byte
	var one [1]byte
	for i := range raw {
		n, err := r.Read(one[:])
		if n == 0 {
			if i == 0 && errors.Is(err, io.EOF) {
				return 0, io.EOF
			}
			if err != nil {
				return 0, err
			}
			return 0, io.ErrUnexpectedEOF
		}
		raw[i] = one[0]
		if one[0] < 0x80 {
			v, m := protowire.ConsumeVarint(raw[:i+1])
			if m < 0 {
				return 0, protowire.ParseError(m)
			}
			return v, nil
		}
	}
	return 0, errors.New("protobuf varint overflow")
}

func maybeDecompressZstd(r io.Reader) (io.Reader, func(), error) {
	br := bufio.NewReader(r)
	head, err := br.Peek(len(zstdMagic))
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, bufio.ErrBufferFull) {
		return nil, func() {}, err
	}
	if len(head) == len(zstdMagic) && bytes.Equal(head, zstdMagic) {
		dec, err := zstd.NewReader(br,
			zstd.WithDecoderConcurrency(1),
			zstd.WithDecoderMaxMemory(maxDecompressedBytes),
		)
		if err != nil {
			return nil, func() {}, err
		}
		return dec, dec.Close, nil
	}
	return br, func() {}, nil
}

type boundedReader struct {
	r          io.Reader
	remaining  int64
	isExceeded bool
}

func (b *boundedReader) Read(p []byte) (int, error) {
	if b.remaining <= 0 {
		var probe [1]byte
		n, err := b.r.Read(probe[:])
		if n > 0 {
			b.isExceeded = true
			return 0, ErrDecompressionLimit
		}
		if err != nil {
			return 0, err
		}
		return 0, io.EOF
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	n, err := b.r.Read(p)
	b.remaining -= int64(n)
	return n, err
}

func resolveContentHash(relPath string, hashes map[string]uint64, srcRoot *os.Root) uint64 {
	if h, ok := hashes[relPath]; ok {
		return h
	}
	if srcRoot == nil {
		return 0
	}
	data, err := srcRoot.ReadFile(relPath)
	if err != nil {
		return 0
	}
	return ContentHash(data)
}

func openArtifact(root *os.Root, p string) (*os.File, error) {
	if root != nil {
		return root.Open(p)
	}
	return os.OpenInRoot(filepath.Dir(p), filepath.Base(p))
}

func loadHashesFiles(root *os.Root, paths []string) (map[string]uint64, error) {
	out := make(map[string]uint64)
	for _, p := range paths {
		if err := loadOneHashesFile(root, p, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func loadOneHashesFile(root *os.Root, p string, out map[string]uint64) error {
	f, err := openArtifact(root, p)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	stream, cleanup, err := maybeDecompressZstd(f)
	if err != nil {
		return err
	}
	defer cleanup()

	limited := &boundedReader{r: stream, remaining: 64 << 20}
	var hf HashesFile
	if err := json.NewDecoder(limited).Decode(&hf); err != nil {
		if limited.isExceeded {
			return fmt.Errorf("hashes file %s exceeds size limit", filepath.Base(p))
		}
		return fmt.Errorf("decode hashes %s: %w", filepath.Base(p), err)
	}
	for filePath, hexHash := range hf.Files {
		h, err := ParseContentHashHex(hexHash)
		if err != nil {
			return fmt.Errorf("hashes %s[%s]: %w", filepath.Base(p), filePath, err)
		}
		out[filePath] = h
	}
	return nil
}
