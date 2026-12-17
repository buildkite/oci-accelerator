package config

import (
	"strings"
	"testing"

	"github.com/buildkite/go-crew-kit/s3url"
)

func TestObjectStoreConfiguration(t *testing.T) {
	t.Chdir(t.TempDir())
	values := map[string]string{"REGISTRIES": "example.com", "CA_DIR": "ca", "CACHE_DIR": "cache"}
	prefix := strings.Repeat("a", 952)

	for _, tc := range []struct {
		url  string
		want s3url.Location
	}{
		{"", s3url.Location{}},
		{"s3://images/" + prefix, s3url.Location{Bucket: "images", Prefix: prefix}},
		{
			"s3://ci-image-cache/team%20a?endpoint=minio.example:9000",
			s3url.Location{Bucket: "ci-image-cache", Prefix: "team a", Endpoint: "https://minio.example:9000"},
		},
	} {
		values["S3_URL"] = tc.url
		c, err := load("", environmentLookup(values))
		if err != nil {
			t.Fatalf("%q: %v", tc.url, err)
		}
		assertEqual(t, "ObjectStore", c.ObjectStore, tc.want)
	}
}

func TestObjectStoreValidation(t *testing.T) {
	t.Chdir(t.TempDir())

	for _, tc := range []struct {
		name, url, reason string
	}{
		{"credentials", "s3://key:secret@images", "must not contain credentials"},
		{"long prefix", "s3://images/" + strings.Repeat("a", 953), "prefix must be at most 952 bytes"},
		{"encoded parent", "s3://images/team/%2e%2e", "prefix must not contain . or .. path segments"},
		{"ambiguous endpoint", "s3://images?endpoint=10.1", "endpoint must be a host and optional port"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values := map[string]string{"REGISTRIES": "example.com", "CA_DIR": "ca", "CACHE_DIR": "cache", "S3_URL": tc.url}
			_, err := load("", environmentLookup(values))
			assertInvalidSetting(t, err, tc.reason, "S3_URL")

			if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "images") {
				t.Errorf("error repeats the URL: %v", err)
			}
		})
	}
}
