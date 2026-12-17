package main

import (
	"context"
	"fmt"
	"io"

	"github.com/buildkite/oci-accelerator/internal/cache"
	"github.com/buildkite/oci-accelerator/internal/config"
	"github.com/buildkite/oci-accelerator/internal/objectstore"
)

// openObjectStore opens the configured S3 bucket, or returns nil when S3 is
// disabled. Startup fails if the AWS configuration can't load or has no region.
func openObjectStore(ctx context.Context, cfg config.Config) (*objectstore.Store, error) {
	if cfg.ObjectStore.Bucket == "" {
		return nil, nil
	}

	store, err := objectstore.Open(ctx, objectstore.Config{
		Bucket:      cfg.ObjectStore.Bucket,
		Prefix:      cfg.ObjectStore.Prefix,
		Endpoint:    cfg.ObjectStore.Endpoint,
		PathStyle:   cfg.ObjectStore.PathStyle,
		FillTimeout: cfg.Cache.FillTimeout,
	})
	if err != nil {
		return nil, fmt.Errorf("S3 startup failed: %w", err)
	}
	return store, nil
}

// startUploads copies committed cache entries to the bucket. Uploads read each
// entry back through the cache, so an evicted entry is skipped.
func startUploads(objects *objectstore.Store, store *cache.Store) *objectstore.Uploader {
	return objectstore.NewUploader(objects, func(ctx context.Context, meta cache.Metadata) (io.ReadSeekCloser, error) {
		reader, err := store.Get(ctx, meta)
		if err != nil {
			return nil, err
		}
		return reader, nil
	})
}
