package objectstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/buildkite/oci-accelerator/internal/cache"
)

func TestFetchReadsVerifiedObjectByDigest(t *testing.T) {
	meta := testMeta("layer bytes")
	hexDigest := strings.TrimPrefix(meta.Digest, "sha256:")

	for _, tc := range []struct {
		name, prefix, wantPath string
	}{
		{name: "no prefix", wantPath: "/layers/sha256/" + hexDigest},
		{name: "prefix", prefix: "team/cache", wantPath: "/layers/team/cache/sha256/" + hexDigest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got *http.Request
			store := testStore(t, Config{Prefix: tc.prefix}, func(w http.ResponseWriter, r *http.Request) {
				got = r.Clone(context.Background())
				writeObject(w, "layer bytes")
			})

			body, err := store.Fetch(context.Background(), meta)
			if err != nil {
				t.Fatal(err)
			}
			defer body.Close()
			data, err := io.ReadAll(body)
			if err != nil || string(data) != "layer bytes" {
				t.Fatalf("body = %q, error = %v", data, err)
			}

			if got.Method != http.MethodGet || got.URL.Path != tc.wantPath {
				t.Errorf("request = %s %s, want GET %s", got.Method, got.URL.Path, tc.wantPath)
			}
			if !strings.HasPrefix(got.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
				t.Errorf("request is not SigV4 signed: %q", got.Header.Get("Authorization"))
			}
			if got.Header.Get("X-Amz-Checksum-Mode") != "" {
				t.Error("request asked for checksum validation")
			}
		})
	}
}

func TestFetchRejectsUnusableObjectsBeforeAcceptingThem(t *testing.T) {
	meta := testMeta("layer bytes")

	for _, tc := range []struct {
		name     string
		handler  http.HandlerFunc
		wantMiss bool
	}{
		{name: "missing key", wantMiss: true, handler: func(w http.ResponseWriter, _ *http.Request) {
			writeError(w, http.StatusNotFound, "NoSuchKey")
		}},
		// A wrong bucket name must look like a fault, not a cold bucket.
		{name: "missing bucket", handler: func(w http.ResponseWriter, _ *http.Request) {
			writeError(w, http.StatusNotFound, "NoSuchBucket")
		}},
		// Without s3:ListBucket, S3 answers 403 for missing keys. That must
		// look like a fault, not a cold bucket.
		{name: "forbidden", handler: func(w http.ResponseWriter, _ *http.Request) {
			writeError(w, http.StatusForbidden, "AccessDenied")
		}},
		{name: "wrong length", handler: func(w http.ResponseWriter, _ *http.Request) {
			writeObject(w, "other length")
		}},
		{name: "partial with matching length", handler: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Range", "bytes 1-11/12")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, "layer bytes")
		}},
		{name: "slow headers", handler: func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := testStore(t, Config{}, tc.handler)
			store.headerTimeout = 100 * time.Millisecond

			started := time.Now()
			body, err := store.Fetch(context.Background(), meta)
			if body != nil || err == nil || errors.Is(err, cache.ErrMiss) != tc.wantMiss {
				t.Fatalf("Fetch = %v, %v, want miss %v", body, err, tc.wantMiss)
			}
			if elapsed := time.Since(started); elapsed > 2*time.Second {
				t.Errorf("Fetch took %s", elapsed)
			}
		})
	}
}

func TestFetchReturnsTheCallersCancellation(t *testing.T) {
	store := testStore(t, Config{}, func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	if _, err := store.Fetch(ctx, testMeta("layer bytes")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Fetch error = %v", err)
	}
}

func TestFetchVerifiesAndBoundsTheBody(t *testing.T) {
	meta := testMeta("layer bytes")

	// The header limit must stop once headers arrive, so slow bodies still finish.
	t.Run("slow body", func(t *testing.T) {
		store := testStore(t, Config{}, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", strconv.FormatInt(meta.Size, 10))
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			time.Sleep(300 * time.Millisecond)
			_, _ = io.WriteString(w, "layer bytes")
		})
		store.headerTimeout = 100 * time.Millisecond

		body, err := store.Fetch(context.Background(), meta)
		if err != nil {
			t.Fatal(err)
		}
		defer body.Close()
		if data, err := io.ReadAll(body); err != nil || string(data) != "layer bytes" {
			t.Fatalf("body = %q, error = %v", data, err)
		}
	})

	t.Run("corrupt", func(t *testing.T) {
		store := testStore(t, Config{}, func(w http.ResponseWriter, _ *http.Request) {
			writeObject(w, "LAYER BYTES")
		})

		body, err := store.Fetch(context.Background(), meta)
		if err != nil {
			t.Fatal(err)
		}
		defer body.Close()
		if _, err := io.ReadAll(body); !errors.Is(err, cache.ErrBodyVerification) {
			t.Fatalf("read error = %v", err)
		}
	})

	t.Run("stalled", func(t *testing.T) {
		store := testStore(t, Config{FillTimeout: 200 * time.Millisecond}, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", strconv.FormatInt(meta.Size, 10))
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		})

		body, err := store.Fetch(context.Background(), meta)
		if err != nil {
			t.Fatal(err)
		}
		defer body.Close()

		started := time.Now()
		if _, err := io.ReadAll(body); err == nil {
			t.Fatal("stalled body read succeeded")
		}
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Errorf("fill timeout took %s", elapsed)
		}
	})
}

func TestOpenRequiresARegion(t *testing.T) {
	isolateAWSConfig(t)
	cfg := Config{Bucket: "layers", FillTimeout: time.Minute}

	if _, err := Open(context.Background(), cfg); !errors.Is(err, errNoRegion) {
		t.Fatalf("Open without a region = %v", err)
	}

	t.Setenv("AWS_REGION", "us-west-2")
	if _, err := Open(context.Background(), cfg); err != nil {
		t.Fatalf("Open with AWS_REGION = %v", err)
	}

	// A configuration error must not repeat the SDK's cause, which can name
	// local files.
	t.Setenv("AWS_PROFILE", "missing")
	if _, err := Open(context.Background(), cfg); !errors.Is(err, errAWSConfig) || strings.Contains(err.Error(), os.Getenv("AWS_CONFIG_FILE")) {
		t.Fatalf("Open with a missing profile = %v", err)
	}
}

// Endpoints from the AWS environment would bypass the HTTPS check on the
// OCI_ACCELERATOR_S3_URL endpoint, so only the configured endpoint applies.
func TestOpenUsesOnlyTheConfiguredEndpoint(t *testing.T) {
	isolateAWSConfig(t)
	t.Setenv("AWS_REGION", "us-west-2")
	t.Setenv("AWS_ENDPOINT_URL", "http://insecure.invalid")
	t.Setenv("AWS_ENDPOINT_URL_S3", "http://insecure.invalid")

	for _, endpoint := range []string{"", "https://objects.example"} {
		store, err := Open(context.Background(), Config{Bucket: "layers", Endpoint: endpoint, FillTimeout: time.Minute})
		if err != nil {
			t.Fatal(err)
		}

		opts := store.client.Options()
		got := aws.ToString(opts.BaseEndpoint)
		if got != endpoint {
			t.Errorf("endpoint = %q, want %q", got, endpoint)
		}
		if opts.UsePathStyle != (endpoint != "") {
			t.Errorf("endpoint %q: unexpected path-style addressing = %t", endpoint, opts.UsePathStyle)
		}
	}
}

// A redirect to HTTP would send signed requests and layer bytes in the clear,
// so the client returns it as a failure instead of following it.
func TestOpenDoesNotFollowRedirects(t *testing.T) {
	var insecureRequests atomic.Int32
	insecure := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		insecureRequests.Add(1)
		writeObject(w, "layer bytes")
	}))
	t.Cleanup(insecure.Close)

	requests := map[string]*atomic.Int32{http.MethodGet: {}, http.MethodHead: {}, http.MethodPut: {}}
	endpoint := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests[r.Method].Add(1)
		http.Redirect(w, r, insecure.URL+r.URL.RequestURI(), http.StatusTemporaryRedirect)
	}))
	t.Cleanup(endpoint.Close)

	isolateAWSConfig(t)
	bundle := t.TempDir() + "/ca.pem"
	certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: endpoint.Certificate().Raw})
	if err := os.WriteFile(bundle, certificate, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CA_BUNDLE", bundle)
	t.Setenv("AWS_REGION", "us-west-2")
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")

	store, err := Open(context.Background(), Config{Bucket: "layers", Endpoint: endpoint.URL, FillTimeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}

	meta := testMeta("layer bytes")
	if body, err := store.Fetch(context.Background(), meta); !errors.Is(err, errUnavailable) {
		if body != nil {
			body.Close()
		}
		t.Errorf("Fetch = %v, want errUnavailable", err)
	}
	if _, err := store.exists(context.Background(), meta.Digest); err == nil {
		t.Error("exists followed the redirect")
	}

	// Go never follows a redirect for a PUT with a body that it can't replay,
	// so only an empty body tests the client's own policy.
	if err := store.put(context.Background(), testMeta(""), strings.NewReader("")); err == nil {
		t.Error("put followed the redirect")
	}

	for method, count := range requests {
		if got := count.Load(); got != 1 {
			t.Errorf("HTTPS endpoint received %d %s requests, want 1", got, method)
		}
	}
	if got := insecureRequests.Load(); got != 0 {
		t.Errorf("redirect target received %d requests, want 0", got)
	}
}

// isolateAWSConfig hides the host's AWS settings from the SDK.
func isolateAWSConfig(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("AWS_CONFIG_FILE", dir+"/config")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", dir+"/credentials")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	for _, name := range []string{"AWS_PROFILE", "AWS_DEFAULT_PROFILE", "AWS_REGION", "AWS_DEFAULT_REGION", "AWS_CA_BUNDLE", "AWS_ENDPOINT_URL", "AWS_ENDPOINT_URL_S3"} {
		t.Setenv(name, "")
	}
}

// testStore serves bucket "layers" from handler, with the production client
// options and path-style addressing.
func testStore(t *testing.T, cfg Config, handler http.HandlerFunc) *Store {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)

	cfg.Bucket = "layers"
	cfg.Endpoint = server.URL
	if cfg.FillTimeout == 0 {
		cfg.FillTimeout = time.Minute
	}

	client := s3.New(s3.Options{
		Region:     "us-east-1",
		HTTPClient: server.Client(),
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "test", SecretAccessKey: "test"}, nil
		}),
	}, clientOptions(cfg))
	return newStore(client, cfg)
}

func writeError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, "<?xml version=\"1.0\" encoding=\"UTF-8\"?><Error><Code>"+code+"</Code><Message>test</Message></Error>")
}

func writeObject(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	_, _ = io.WriteString(w, body)
}

func testMeta(body string) cache.Metadata {
	sum := sha256.Sum256([]byte(body))
	key := sha256.Sum256([]byte("key:" + body))
	return cache.Metadata{
		Key:       hex.EncodeToString(key[:]),
		Digest:    "sha256:" + hex.EncodeToString(sum[:]),
		Size:      int64(len(body)),
		MediaType: "application/octet-stream",
	}
}
