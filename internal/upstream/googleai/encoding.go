package googleai

import (
	"bufio"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"fmt"
	"io"
	"strings"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

type decodedBody struct {
	io.Reader
	closers []io.Closer
}

func (b *decodedBody) Close() error {
	var first error
	for _, closer := range b.closers {
		if err := closer.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// DecodeBody mirrors Bun fetch's automatic response decompression for the
// encodings it advertises, while retaining ownership of the upstream body.
func DecodeBody(body io.ReadCloser, contentEncoding string) (io.ReadCloser, error) {
	reader := io.Reader(body)
	closers := []io.Closer{body}
	encodings := strings.Split(strings.ToLower(strings.TrimSpace(contentEncoding)), ",")
	for i := len(encodings) - 1; i >= 0; i-- {
		encoding := strings.TrimSpace(encodings[i])
		var decoder io.Reader
		var closer io.Closer
		switch encoding {
		case "", "identity":
			continue
		case "gzip", "x-gzip":
			z, err := gzip.NewReader(reader)
			if err != nil {
				return nil, fmt.Errorf("invalid gzip response from Google: %w", err)
			}
			decoder, closer = z, z
		case "deflate":
			buffered := bufio.NewReader(reader)
			header, err := buffered.Peek(2)
			if err != nil {
				return nil, fmt.Errorf("invalid deflate response from Google: %w", err)
			}
			if header[0]&0x0f == 8 && ((int(header[0])<<8)|int(header[1]))%31 == 0 {
				z, err := zlib.NewReader(buffered)
				if err != nil {
					return nil, fmt.Errorf("invalid deflate response from Google: %w", err)
				}
				decoder, closer = z, z
			} else {
				z := flate.NewReader(buffered)
				decoder, closer = z, z
			}
		case "br":
			decoder = brotli.NewReader(reader)
		case "zstd":
			z, err := zstd.NewReader(reader)
			if err != nil {
				return nil, fmt.Errorf("invalid zstd response from Google: %w", err)
			}
			decoder, closer = z, z.IOReadCloser()
		default:
			return nil, fmt.Errorf("unsupported Google response encoding %q", encoding)
		}
		reader = decoder
		if closer != nil {
			closers = append([]io.Closer{closer}, closers...)
		}
	}
	return &decodedBody{Reader: reader, closers: closers}, nil
}
