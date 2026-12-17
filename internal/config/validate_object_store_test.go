package config

import (
	"strings"
	"testing"
)

func TestObjectStoreConfiguration(t *testing.T) {
	t.Chdir(t.TempDir())
	values := map[string]string{
		"REGISTRIES": "example.com", "CA_DIR": "ca", "CACHE_DIR": "cache",
		"S3_BUCKET": "ci-image-cache", "S3_PREFIX": "team/oci", "S3_ENDPOINT": "https://minio.example:9000", "S3_PATH_STYLE": "true",
	}

	c, err := load("", environmentLookup(values))
	if err != nil {
		t.Fatal(err)
	}
	want := ObjectStore{Bucket: "ci-image-cache", Prefix: "team/oci", Endpoint: "https://minio.example:9000", PathStyle: true}
	if c.ObjectStore != want {
		t.Errorf("ObjectStore = %+v, want %+v", c.ObjectStore, want)
	}
}

func TestObjectStoreValidation(t *testing.T) {
	t.Chdir(t.TempDir())

	for _, tc := range []struct {
		name     string
		values   map[string]string
		reason   string
		settings []string
	}{
		{"prefix without bucket", map[string]string{"S3_PREFIX": "team"}, "must be unset when S3 is disabled", []string{"S3_PREFIX", "S3_BUCKET"}},
		{"endpoint without bucket", map[string]string{"S3_ENDPOINT": "https://minio.example"}, "must be unset when S3 is disabled", []string{"S3_ENDPOINT", "S3_BUCKET"}},
		{"path style without bucket", map[string]string{"S3_PATH_STYLE": "true"}, "must be unset when S3 is disabled", []string{"S3_PATH_STYLE", "S3_BUCKET"}},
		{"short bucket", map[string]string{"S3_BUCKET": "ab"}, "must be a valid S3 bucket name", []string{"S3_BUCKET"}},
		{"uppercase bucket", map[string]string{"S3_BUCKET": "Images"}, "must be a valid S3 bucket name", []string{"S3_BUCKET"}},
		{"bucket edge", map[string]string{"S3_BUCKET": "images-"}, "must be a valid S3 bucket name", []string{"S3_BUCKET"}},
		{"bucket slash", map[string]string{"S3_BUCKET": "images/team"}, "must be a valid S3 bucket name", []string{"S3_BUCKET"}},
		{"bucket adjacent dots", map[string]string{"S3_BUCKET": "ci..images"}, "must be a valid S3 bucket name", []string{"S3_BUCKET"}},
		{"bucket dot hyphen", map[string]string{"S3_BUCKET": "ci.-images"}, "must be a valid S3 bucket name", []string{"S3_BUCKET"}},
		{"bucket IP address", map[string]string{"S3_BUCKET": "192.168.1.1"}, "must be a valid S3 bucket name", []string{"S3_BUCKET"}},
		{"leading slash", map[string]string{"S3_BUCKET": "images", "S3_PREFIX": "/team"}, "must not start or end with a slash", []string{"S3_PREFIX"}},
		{"trailing slash", map[string]string{"S3_BUCKET": "images", "S3_PREFIX": "team/"}, "must not start or end with a slash", []string{"S3_PREFIX"}},
		{"empty segment", map[string]string{"S3_BUCKET": "images", "S3_PREFIX": "team//oci"}, "must not contain empty path segments", []string{"S3_PREFIX"}},
		{"long prefix", map[string]string{"S3_BUCKET": "images", "S3_PREFIX": strings.Repeat("a", 953)}, "must be at most 952 bytes", []string{"S3_PREFIX"}},
		{"http endpoint", map[string]string{"S3_BUCKET": "images", "S3_ENDPOINT": "http://minio.example"}, "must be an https:// URL", []string{"S3_ENDPOINT"}},
		{"endpoint credentials", map[string]string{"S3_BUCKET": "images", "S3_ENDPOINT": "https://key:secret@minio.example"}, "must be an https:// URL", []string{"S3_ENDPOINT"}},
		{"endpoint path", map[string]string{"S3_BUCKET": "images", "S3_ENDPOINT": "https://minio.example/images"}, "must be an https:// URL", []string{"S3_ENDPOINT"}},
		{"endpoint trailing slash", map[string]string{"S3_BUCKET": "images", "S3_ENDPOINT": "https://minio.example/"}, "must be an https:// URL", []string{"S3_ENDPOINT"}},
		{"endpoint empty port", map[string]string{"S3_BUCKET": "images", "S3_ENDPOINT": "https://minio.example:"}, "must be an https:// URL", []string{"S3_ENDPOINT"}},
		{"endpoint without host", map[string]string{"S3_BUCKET": "images", "S3_ENDPOINT": "https://:443"}, "must be an https:// URL", []string{"S3_ENDPOINT"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values := map[string]string{"REGISTRIES": "example.com", "CA_DIR": "ca", "CACHE_DIR": "cache"}
			for name, value := range tc.values {
				values[name] = value
			}

			_, err := load("", environmentLookup(values))
			assertInvalidSetting(t, err, tc.reason, tc.settings...)
		})
	}

	// Dotted bucket names, IPv6 endpoints, and ports are accepted.
	for _, accepted := range []map[string]string{
		{"S3_BUCKET": "ci.images"},
		{"S3_BUCKET": "images", "S3_ENDPOINT": "https://[2001:db8::1]:9000"},
	} {
		values := map[string]string{"REGISTRIES": "example.com", "CA_DIR": "ca", "CACHE_DIR": "cache"}
		for name, value := range accepted {
			values[name] = value
		}
		if _, err := load("", environmentLookup(values)); err != nil {
			t.Fatalf("%v = %v", accepted, err)
		}
	}

	// The longest prefix that fits S3's key limit is accepted.
	values := map[string]string{"REGISTRIES": "example.com", "CA_DIR": "ca", "CACHE_DIR": "cache", "S3_BUCKET": "images", "S3_PREFIX": strings.Repeat("a", 952)}
	if _, err := load("", environmentLookup(values)); err != nil {
		t.Fatalf("952-byte prefix = %v", err)
	}
}
