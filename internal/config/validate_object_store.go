package config

import (
	"fmt"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxObjectPrefixBytes keeps "<prefix>/sha256/<64 hex>" within S3's 1024-byte
// object key limit.
const maxObjectPrefixBytes = 1024 - len("/sha256/") - 64

const objectStoreURLForm = "must be an s3://bucket[/prefix][?endpoint=host[:port]] URL"

// parseObjectStore reads OCI_ACCELERATOR_S3_URL, such as
// "s3://bucket/prefix?endpoint=minio.example:9000". An empty value disables S3.
// The endpoint is a host and optional port that is always reached over
// verified HTTPS with path-style addressing. Errors never repeat the value.
func parseObjectStore(raw string) (ObjectStore, error) {
	if raw == "" {
		return ObjectStore{}, nil
	}

	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "s3" || u.Opaque != "" {
		return ObjectStore{}, invalid(objectStoreURLForm, "S3_URL")
	}
	if u.User != nil || u.Fragment != "" {
		return ObjectStore{}, invalid("must not contain credentials or a fragment", "S3_URL")
	}

	if !validBucketName(u.Host) {
		return ObjectStore{}, invalid("bucket must be a valid S3 bucket name: 3 to 63 lowercase letters, digits, dots, or hyphens", "S3_URL")
	}

	if u.Path == "/" {
		return ObjectStore{}, invalid("prefix must not start or end with a slash", "S3_URL")
	}
	prefix := strings.TrimPrefix(u.Path, "/")
	if reason := objectPrefixProblem(prefix); reason != "" {
		return ObjectStore{}, invalid("prefix "+reason, "S3_URL")
	}

	endpoint, err := objectStoreEndpoint(u.RawQuery)
	if err != nil {
		return ObjectStore{}, err
	}

	return ObjectStore{Bucket: u.Host, Prefix: prefix, Endpoint: endpoint, PathStyle: endpoint != ""}, nil
}

// objectStoreEndpoint returns the HTTPS endpoint from the URL's only allowed
// query parameter, or "" for AWS.
func objectStoreEndpoint(rawQuery string) (string, error) {
	query, err := url.ParseQuery(rawQuery)
	if err != nil {
		return "", invalid(objectStoreURLForm, "S3_URL")
	}
	for name, values := range query {
		if name != "endpoint" || len(values) != 1 {
			return "", invalid("endpoint must be the only query parameter, given once", "S3_URL")
		}
	}

	values, set := query["endpoint"]
	if !set {
		return "", nil
	}
	if !validEndpointHost(values[0]) {
		return "", invalid("endpoint must be a host and optional port from 1 to 65535, without a scheme, path, or credentials", "S3_URL")
	}
	return "https://" + values[0], nil
}

// validEndpointHost accepts a host with an optional port, such as
// "minio.example:9000" or "[2001:db8::1]:9000".
func validEndpointHost(host string) bool {
	u, err := url.Parse("https://" + host)
	if err != nil || u.Host != host || u.Hostname() == "" {
		return false
	}

	// An empty port, as in "host:", leaves a bare colon in Host. An IPv6
	// address needs brackets, or its last group reads as a port.
	if strings.HasSuffix(host, ":") || strings.Contains(u.Hostname(), ":") && !strings.HasPrefix(host, "[") {
		return false
	}
	if port := u.Port(); port != "" {
		number, err := strconv.ParseUint(port, 10, 16)
		return err == nil && number != 0
	}
	return true
}

// validBucketName applies S3's general purpose bucket naming rules that the
// SDK doesn't check before every request fails.
func validBucketName(name string) bool {
	if len(name) < 3 || len(name) > 63 || strings.Contains(name, "..") || strings.Contains(name, ".-") || strings.Contains(name, "-.") {
		return false
	}
	if _, err := netip.ParseAddr(name); err == nil {
		return false
	}

	for i, r := range name {
		alphanumeric := r >= 'a' && r <= 'z' || r >= '0' && r <= '9'
		edge := i == 0 || i == len(name)-1
		if !alphanumeric && (edge || r != '.' && r != '-') {
			return false
		}
	}
	return true
}

func objectPrefixProblem(prefix string) string {
	if prefix == "" {
		return ""
	}

	switch {
	case !utf8.ValidString(prefix):
		return "must be valid UTF-8"
	case strings.ContainsFunc(prefix, unicode.IsControl):
		return "must not contain control characters"
	case len(prefix) > maxObjectPrefixBytes:
		return fmt.Sprintf("must be at most %d bytes", maxObjectPrefixBytes)
	case strings.HasPrefix(prefix, "/") || strings.HasSuffix(prefix, "/"):
		return "must not start or end with a slash"
	case strings.Contains(prefix, "//"):
		return "must not contain empty path segments"
	}
	return ""
}
