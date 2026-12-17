package cache

import (
	"context"
	"errors"
	"io"
	"testing"
)

func TestVerifyBodyReleasesOnlyVerifiedBodies(t *testing.T) {
	errFinal := errors.New("final check failed")
	meta := testMeta("verified", "body")

	for _, tc := range []struct {
		name    string
		meta    Metadata
		reads   []scriptedRead
		final   func() error
		wantErr error
	}{
		{name: "valid", meta: meta, reads: []scriptedRead{{data: "bo"}, {data: "dy", err: io.EOF}}},
		{name: "empty", meta: testMeta("empty", ""), reads: []scriptedRead{{err: io.EOF}}},
		{name: "corrupt", meta: meta, reads: []scriptedRead{{data: "Body", err: io.EOF}}, wantErr: ErrBodyVerification},
		{name: "truncated", meta: meta, reads: []scriptedRead{{data: "bod", err: io.EOF}}, wantErr: io.ErrUnexpectedEOF},
		{name: "extra", meta: meta, reads: []scriptedRead{{data: "body"}, {data: "!"}}, wantErr: ErrBodyVerification},
		// An empty read must not release a corrupt body before its final check.
		{name: "empty read before EOF", meta: meta, reads: []scriptedRead{{data: "Body"}, {}, {err: io.EOF}}, wantErr: ErrBodyVerification},
		{name: "final check", meta: meta, reads: []scriptedRead{{data: "body", err: io.EOF}}, final: func() error { return errFinal }, wantErr: errFinal},
		{name: "invalid metadata", meta: Metadata{Key: meta.Key, Digest: meta.Digest, Size: -1}, reads: []scriptedRead{{data: "body", err: io.EOF}}, wantErr: ErrBodyVerification},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := &scriptedBody{reads: tc.reads}
			body := VerifyBody(context.Background(), source, tc.meta, tc.final)
			got, err := readAllChunks(body)

			if tc.wantErr == nil {
				if err != nil || string(got) != joinReads(tc.reads) {
					t.Fatalf("body = %q, error = %v", got, err)
				}
			} else {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("error = %v, want %v", err, tc.wantErr)
				}
				// A streaming caller must never receive the whole advertised body.
				if tc.meta.Size > 0 && int64(len(got)) >= tc.meta.Size {
					t.Fatalf("released %q before failing", got)
				}
			}

			if err := body.Close(); err != nil || !source.closed {
				t.Fatal("source not closed")
			}
		})
	}
}

func TestVerifyBodyStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	source := &scriptedBody{reads: []scriptedRead{{data: "bo"}, {data: "dy", err: io.EOF}}}
	body := VerifyBody(ctx, source, testMeta("canceled", "body"), nil)

	buf := make([]byte, 2)
	if n, err := body.Read(buf); n != 2 || err != nil {
		t.Fatalf("first read = %d, %v", n, err)
	}
	cancel()
	if n, err := body.Read(buf); n != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("read after cancel = %d, %v", n, err)
	}
}

func joinReads(reads []scriptedRead) string {
	var joined string
	for _, read := range reads {
		joined += read.data
	}
	return joined
}

// readAllChunks reads like a streaming proxy, keeping bytes returned with an error.
func readAllChunks(r io.Reader) ([]byte, error) {
	var got []byte
	buf := make([]byte, 64)
	for {
		n, err := r.Read(buf)
		got = append(got, buf[:n]...)
		if err == io.EOF {
			return got, nil
		}
		if err != nil {
			return got, err
		}
	}
}

type scriptedRead struct {
	data string
	err  error
}

// scriptedBody returns each scripted read in turn, then EOF.
type scriptedBody struct {
	reads  []scriptedRead
	closed bool
}

func (b *scriptedBody) Read(p []byte) (int, error) {
	if len(b.reads) == 0 {
		return 0, io.EOF
	}

	next := b.reads[0]
	b.reads = b.reads[1:]
	return copy(p, next.data), next.err
}

func (b *scriptedBody) Close() error {
	b.closed = true
	return nil
}
