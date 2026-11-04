package baker

import (
	"bytes"
	"io"
	"testing"
	"testing/iotest"
)

// chunkedReader returns data in reads of at most chunk bytes, to exercise the
// small/large buffer switching in tunnelCopy.
type chunkedReader struct {
	data  []byte
	chunk int
}

func (c *chunkedReader) Read(p []byte) (int, error) {
	if len(c.data) == 0 {
		return 0, io.EOF
	}
	n := min(len(p), c.chunk, len(c.data))
	copy(p, c.data[:n])
	c.data = c.data[n:]
	return n, nil
}

func TestTunnelCopy(t *testing.T) {
	sizes := []int{0, 1, tunnelSmallBufferSize - 1, tunnelSmallBufferSize, tunnelSmallBufferSize + 1, 32 << 10, 1<<20 + 7}
	chunks := []int{1, 100, tunnelSmallBufferSize, 32 << 10, 1 << 20}

	for _, size := range sizes {
		data := make([]byte, size)
		for i := range data {
			data[i] = byte(i * 31)
		}
		for _, chunk := range chunks {
			var dst bytes.Buffer
			n, err := tunnelCopy(&dst, &chunkedReader{data: data, chunk: chunk})
			if err != nil {
				t.Fatalf("size=%d chunk=%d: %v", size, chunk, err)
			}
			if n != int64(size) || !bytes.Equal(dst.Bytes(), data) {
				t.Fatalf("size=%d chunk=%d: copied %d bytes, content equal=%v", size, chunk, n, bytes.Equal(dst.Bytes(), data))
			}
		}
	}
}

func TestTunnelCopyErrors(t *testing.T) {
	wantErr := io.ErrUnexpectedEOF
	_, err := tunnelCopy(io.Discard, iotest.ErrReader(wantErr))
	if err != wantErr {
		t.Fatalf("read error = %v, want %v", err, wantErr)
	}

	_, err = tunnelCopy(shortWriter{}, bytes.NewReader([]byte("abc")))
	if err != io.ErrShortWrite {
		t.Fatalf("short write error = %v, want %v", err, io.ErrShortWrite)
	}
}

type shortWriter struct{}

func (shortWriter) Write(p []byte) (int, error) { return len(p) - 1, nil }
