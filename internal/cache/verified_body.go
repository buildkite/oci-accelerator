package cache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"io"
)

// ErrBodyVerification reports invalid metadata, or a remote body that holds
// more bytes than its metadata Size or whose SHA-256 digest does not match.
var ErrBodyVerification = errors.New("body verification failed")

// VerifyBody wraps a remote body that should hold exactly meta.Size bytes
// matching meta.Digest. The returned reader never reports successful EOF until
// the length, the digest, and the optional final check all pass. A short body
// fails with io.ErrUnexpectedEOF. final runs only after the length and digest
// match, and its error replaces EOF. Close closes body, and the caller owns
// Close, including after read errors.
func VerifyBody(ctx context.Context, body io.ReadCloser, meta Metadata, final func() error) io.ReadCloser {
	if !validMeta(meta) {
		return &verifiedBody{body: body, ctx: ctx, err: ErrBodyVerification}
	}

	return &verifiedBody{body: body, ctx: ctx, remaining: meta.Size, digest: meta.Digest, final: final, sum: sha256.New()}
}

type verifiedBody struct {
	body      io.ReadCloser
	ctx       context.Context
	remaining int64
	digest    string
	final     func() error
	sum       hash.Hash
	err       error
}

func (b *verifiedBody) Read(p []byte) (int, error) {
	if b.err != nil {
		return 0, b.err
	}
	if err := b.ctx.Err(); err != nil {
		b.err = err
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}

	if int64(len(p)) > b.remaining {
		p = p[:int(b.remaining)]
	}
	n, err := b.body.Read(p)
	_, _ = b.sum.Write(p[:n])
	b.remaining -= int64(n)
	if err == io.EOF && b.remaining != 0 {
		err = io.ErrUnexpectedEOF
	}
	if err == nil && b.remaining == 0 {
		// A body with a real length returns EOF here. The probe also catches
		// extra bytes rather than silently truncating them. ReadFull keeps
		// reading past a (0, nil) result, so the checks below always run before
		// the final bytes are released.
		var extra [1]byte
		var count int
		count, err = io.ReadFull(b.body, extra[:])
		if count != 0 {
			err = ErrBodyVerification
		}
	}

	if err == io.EOF {
		if digestPrefix+hex.EncodeToString(b.sum.Sum(nil)) != b.digest {
			err = ErrBodyVerification
		} else if b.final != nil {
			if finalErr := b.final(); finalErr != nil {
				err = finalErr
			}
		}
	}
	if b.ctx.Err() != nil {
		err = b.ctx.Err()
	}
	b.err = err

	// Do not complete the advertised body on a failed final read. Streaming
	// callers may write n bytes before checking err, hiding the failure.
	if b.remaining == 0 && err != nil && err != io.EOF {
		return 0, err
	}
	return n, err
}

func (b *verifiedBody) Close() error { return b.body.Close() }
