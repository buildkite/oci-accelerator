package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunOpensConfiguredObjectStore(t *testing.T) {
	// Hide the host's AWS settings from the SDK.
	dir := t.TempDir()
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "credentials"))
	for _, name := range []string{"AWS_PROFILE", "AWS_DEFAULT_PROFILE", "AWS_REGION", "AWS_DEFAULT_REGION"} {
		t.Setenv(name, "")
	}

	root := t.TempDir()
	path := filepath.Join(root, "proxy.env")
	writeEnv := func(listen string) {
		t.Helper()
		config := "OCI_ACCELERATOR_LISTEN=" + listen + "\nOCI_ACCELERATOR_REGISTRIES=example.com\nOCI_ACCELERATOR_CA_DIR=" + filepath.Join(root, "ca") +
			"\nOCI_ACCELERATOR_CACHE_DIR=" + filepath.Join(root, "cache") + "\nOCI_ACCELERATOR_S3_URL=s3://ci-image-cache\n"
		if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Without a region, startup stops instead of guessing one.
	listener := newTestListener(t)
	writeEnv(listener.Addr().String())
	err := run(context.Background(), []string{"--env-file", path}, &bytes.Buffer{}, &bytes.Buffer{}, listenForTest(listener))
	if err == nil || !strings.HasPrefix(err.Error(), "S3 startup failed: ") || !strings.Contains(err.Error(), "AWS_REGION") {
		t.Fatalf("error = %v, want S3 region failure", err)
	}

	// With a region, startup completes, then shuts down without serving.
	t.Setenv("AWS_REGION", "us-west-2")
	listener = newTestListener(t)
	writeEnv(listener.Addr().String())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := run(ctx, []string{"--env-file", path}, &bytes.Buffer{}, &bytes.Buffer{}, listenForTest(listener)); err != nil {
		t.Fatalf("startup with a region = %v", err)
	}
}
