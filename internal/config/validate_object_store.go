package config

import (
	"fmt"
	"net/netip"
	"net/url"
	"strings"
	"unicode/utf8"
)

// maxObjectPrefixBytes keeps "<prefix>/sha256/<64 hex>" within S3's 1024-byte
// object key limit.
const maxObjectPrefixBytes = 1024 - len("/sha256/") - 64

// validateObjectStore checks the S3 settings. Every other S3 setting requires
// a bucket, and a custom endpoint must use verified HTTPS.
func validateObjectStore(raw ObjectStore) error {
	if raw.Bucket == "" {
		for _, setting := range []struct {
			name string
			set  bool
		}{
			{"S3_PREFIX", raw.Prefix != ""},
			{"S3_ENDPOINT", raw.Endpoint != ""},
			{"S3_PATH_STYLE", raw.PathStyle},
		} {
			if setting.set {
				return invalid("must be unset when S3 is disabled", setting.name, "S3_BUCKET")
			}
		}

		return nil
	}

	if !validBucketName(raw.Bucket) {
		return invalid("must be a valid S3 bucket name: 3 to 63 lowercase letters, digits, dots, or hyphens", "S3_BUCKET")
	}
	if reason := objectPrefixProblem(raw.Prefix); reason != "" {
		return invalid(reason, "S3_PREFIX")
	}
	if raw.Endpoint != "" && !validEndpoint(raw.Endpoint) {
		return invalid("must be an https:// URL with a host and no credentials, path, query, or fragment", "S3_ENDPOINT")
	}

	return nil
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
	case len(prefix) > maxObjectPrefixBytes:
		return fmt.Sprintf("must be at most %d bytes", maxObjectPrefixBytes)
	case strings.HasPrefix(prefix, "/") || strings.HasSuffix(prefix, "/"):
		return "must not start or end with a slash"
	case strings.Contains(prefix, "//"):
		return "must not contain empty path segments"
	}
	return ""
}

func validEndpoint(endpoint string) bool {
	u, err := url.Parse(endpoint)
	if err != nil {
		return false
	}

	// An empty port, as in "https://host:", leaves a bare colon in Host.
	return u.Scheme == "https" && u.Hostname() != "" && !strings.HasSuffix(u.Host, ":") && u.User == nil &&
		u.Path == "" && u.RawQuery == "" && !u.ForceQuery && u.Fragment == ""
}
