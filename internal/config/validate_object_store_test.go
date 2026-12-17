package config

import (
	"strings"
	"testing"
)

func TestObjectStoreConfiguration(t *testing.T) {
	t.Chdir(t.TempDir())

	for _, tc := range []struct {
		url  string
		want ObjectStore
	}{
		{"", ObjectStore{}},
		{"s3://ci.images", ObjectStore{Bucket: "ci.images"}},
		{"s3://ci-image-cache/team/oci", ObjectStore{Bucket: "ci-image-cache", Prefix: "team/oci"}},
		{"s3://images/team%20a/oci%3F", ObjectStore{Bucket: "images", Prefix: "team a/oci?"}},
		{
			"s3://ci-image-cache/team?endpoint=minio.example:9000",
			ObjectStore{Bucket: "ci-image-cache", Prefix: "team", Endpoint: "https://minio.example:9000"},
		},
		{
			"s3://images?endpoint=minio.example:65535",
			ObjectStore{Bucket: "images", Endpoint: "https://minio.example:65535"},
		},
		{
			"s3://images?endpoint=[2001:0DB8::1]:443",
			ObjectStore{Bucket: "images", Endpoint: "https://[2001:0DB8::1]:443"},
		},
		{"s3://images/" + strings.Repeat("a", 952), ObjectStore{Bucket: "images", Prefix: strings.Repeat("a", 952)}},
	} {
		values := map[string]string{"REGISTRIES": "example.com", "CA_DIR": "ca", "CACHE_DIR": "cache", "S3_URL": tc.url}
		c, err := load("", environmentLookup(values))
		if err != nil {
			t.Fatalf("%q: %v", tc.url, err)
		}
		if c.ObjectStore != tc.want {
			t.Errorf("%q: ObjectStore = %+v, want %+v", tc.url, c.ObjectStore, tc.want)
		}
	}
}

func TestObjectStoreValidation(t *testing.T) {
	t.Chdir(t.TempDir())

	for _, tc := range []struct {
		name, url, reason string
	}{
		{"https scheme", "https://images", "must be an s3://"},
		{"bad escape", "s3://key:secret%zz@images", "must be an s3://"},
		{"semicolon in query", "s3://images?endpoint=minio.example;secret=x", "must be an s3://"},
		{"no slashes", "s3:images", "must be an s3://"},
		{"credentials", "s3://key:secret@images", "must not contain credentials"},
		{"fragment", "s3://images#secret", "must not contain credentials or a fragment"},
		{"no bucket", "s3://", "bucket must be a valid S3 bucket name"},
		{"no bucket with prefix", "s3:///team", "bucket must be a valid S3 bucket name"},
		{"uppercase bucket", "s3://Images", "bucket must be a valid S3 bucket name"},
		{"bucket edge", "s3://images-", "bucket must be a valid S3 bucket name"},
		{"bucket adjacent dots", "s3://ci..images", "bucket must be a valid S3 bucket name"},
		{"bucket dot hyphen", "s3://ci.-images", "bucket must be a valid S3 bucket name"},
		{"bucket IP address", "s3://192.168.1.1", "bucket must be a valid S3 bucket name"},
		{"bucket port", "s3://images:9000", "bucket must be a valid S3 bucket name"},
		{"bare trailing slash", "s3://images/", "prefix must not start or end with a slash"},
		{"prefix trailing slash", "s3://images/team/", "prefix must not start or end with a slash"},
		{"prefix leading slash", "s3://images//team", "prefix must not start or end with a slash"},
		{"empty segment", "s3://images/team//oci", "prefix must not contain empty path segments"},
		{"encoded slash", "s3://images/team%2F", "prefix must not start or end with a slash"},
		{"long prefix", "s3://images/" + strings.Repeat("a", 953), "prefix must be at most 952 bytes"},
		{"control character", "s3://images/team%00a", "prefix must not contain control characters"},
		{"invalid UTF-8", "s3://images/team%FF", "prefix must be valid UTF-8"},
		{"unknown parameter", "s3://images?region=us-east-1", "endpoint must be the only query parameter"},
		{"repeated endpoint", "s3://images?endpoint=a.example&endpoint=b.example", "endpoint must be the only query parameter"},
		{"endpoint scheme", "s3://images?endpoint=https://minio.example", "endpoint must be a host and optional port"},
		{"endpoint path", "s3://images?endpoint=minio.example/images", "endpoint must be a host and optional port"},
		{"endpoint credentials", "s3://images?endpoint=key:secret@minio.example", "endpoint must be a host and optional port"},
		{"empty DNS label", "s3://images?endpoint=bad..host", "endpoint must be a host and optional port"},
		{"endpoint empty port", "s3://images?endpoint=minio.example:", "endpoint must be a host and optional port"},
		{"empty endpoint", "s3://images?endpoint=", "endpoint must be a host and optional port"},
		{"endpoint without host", "s3://images?endpoint=:9000", "endpoint must be a host and optional port"},
		{"endpoint port too large", "s3://images?endpoint=minio.example:65536", "endpoint must be a host and optional port"},
		{"unbracketed IPv6 endpoint", "s3://images?endpoint=2001:db8::1", "endpoint must be a host and optional port"},
		{"endpoint port zero", "s3://images?endpoint=minio.example:0", "endpoint must be a host and optional port"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values := map[string]string{"REGISTRIES": "example.com", "CA_DIR": "ca", "CACHE_DIR": "cache", "S3_URL": tc.url}
			_, err := load("", environmentLookup(values))
			assertInvalidSetting(t, err, tc.reason, "S3_URL")

			// The URL can carry credentials, so errors never repeat it.
			if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "minio") {
				t.Errorf("error repeats the URL: %v", err)
			}
		})
	}
}
