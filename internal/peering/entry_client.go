package peering

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/buildkite/oci-accelerator/internal/cache"
)

// ErrEntryMiss identifies only a definitive 404 from the expected node.
var ErrEntryMiss = errors.New("peer entry missing")

var errEntryFetch = errors.New("peer entry fetch failed")

// FetchEntry opens a matching peer entry without forwarding credentials or
// following redirects. Supply a dedicated fleet mTLS transfer client with
// a bounded ctx or client Timeout. The caller must close the returned body and
// read through EOF to verify its exact length and SHA-256 digest before use.
func FetchEntry(ctx context.Context, client *http.Client, destination, expectedNode string, meta cache.Metadata) (io.ReadCloser, error) {
	if client == nil || !validNodeID(expectedNode) || !validEntryMetadata(meta) {
		return nil, errEntryFetch
	}

	destination, err := CanonicalAddress(destination)
	if err != nil {
		return nil, errEntryFetch
	}

	encoded, err := json.Marshal(entryMetadata{Key: meta.Key, Digest: meta.Digest, Size: meta.Size, MediaType: meta.MediaType})
	if err != nil || len(encoded) > maxEntryMetadataBytes {
		return nil, errEntryFetch
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+destination+entryPath, bytes.NewReader(encoded))
	if err != nil {
		return nil, errEntryFetch
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/octet-stream")
	request.Header.Set("Accept-Encoding", "identity")
	request.Close = true

	transfer := *client
	transfer.CheckRedirect = rejectRedirect
	transfer.Jar = nil
	response, err := transfer.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errEntryFetch
	}
	accepted := false
	defer func() {
		if !accepted {
			response.Body.Close()
		}
	}()

	if len(response.Header.Values(entryNodeHeader)) != 1 || response.Header.Get(entryNodeHeader) != expectedNode ||
		response.Uncompressed || len(response.Header.Values("Content-Encoding")) != 0 ||
		len(response.Header.Values("Content-Range")) != 0 || len(response.Header.Values("Trailer")) != 0 || len(response.Trailer) != 0 {
		return nil, errEntryFetch
	}
	if response.StatusCode == http.StatusNotFound {
		return nil, ErrEntryMiss
	}
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "application/octet-stream" ||
		response.ContentLength != meta.Size || len(response.TransferEncoding) != 0 ||
		len(response.Header.Values("Content-Length")) != 1 || response.Header.Get("Content-Length") != strconv.FormatInt(meta.Size, 10) {
		return nil, errEntryFetch
	}

	accepted = true
	// HTTP/2 can add undeclared trailers once the body ends, after the checks above.
	return cache.VerifyBody(ctx, response.Body, meta, func() error {
		if len(response.Trailer) != 0 {
			return errEntryFetch
		}
		return nil
	}), nil
}
